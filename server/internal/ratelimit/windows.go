package ratelimit

import (
	"crypto/sha256"
	"sync"
	"time"
)

// The key and backing array budgets are independent. A stream of single
// hits and one hot key with an extreme configured limit must both fit.
// Never evict an active bucket to admit a new key: that resets its quota.
const (
	MaxKeys     = 1 << 16
	maxHitSlots = 2 << 20 // 16 MiB of int64 backing arrays per Windows
)

type bucket struct {
	hits   []int64
	window int64
}
type Windows struct {
	mu       sync.Mutex
	requests map[string]bucket
	slots    int
}

// Key bounds retained identifiers. A leading NUL separates hashed keys
// from the ordinary short IP and account keys.
func Key(key string) string {
	if len(key) <= 128 && (len(key) == 0 || key[0] != 0) {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "\x00" + string(sum[:])
}

// Take accepts changing per-route limits. Hashing bounds retained key size
// even when the identifier came from a large request body.
func (w *Windows) Take(key string, limit int, window time.Duration) bool {
	if limit <= 0 || window <= 0 {
		return true
	}
	id := Key(key)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.requests == nil {
		w.requests = make(map[string]bucket)
	}
	b, ok := w.requests[id]
	if !ok && len(w.requests) >= MaxKeys {
		return false
	}
	// Take the timestamp inside the lock so concurrent arrivals stay ordered.
	now := time.Now().UnixMilli()
	b.window = window.Milliseconds()
	oldLen := len(b.hits)
	b.expire(now)
	if len(b.hits) >= limit {
		if oldLen != len(b.hits) {
			w.requests[id] = b
		}
		return false
	}
	if len(b.hits) == cap(b.hits) {
		n := min(limit, max(1, 2*len(b.hits)))
		if w.slots+n-cap(b.hits) > maxHitSlots {
			return false
		}
		w.slots += n - cap(b.hits)
		hits := make([]int64, len(b.hits), n)
		copy(hits, b.hits)
		b.hits = hits
	}
	b.hits = append(b.hits, now)
	w.requests[id] = b
	return true
}

func (b *bucket) expire(now int64) {
	cut := now - b.window
	n := 0
	for n < len(b.hits) && b.hits[n] <= cut {
		n++
	}
	if n > 0 {
		b.hits = b.hits[:copy(b.hits, b.hits[n:])]
	}
}

func (w *Windows) Sweep(now int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, b := range w.requests {
		b.expire(now)
		if len(b.hits) == 0 {
			w.slots -= cap(b.hits)
			delete(w.requests, id)
		} else {
			w.requests[id] = b
		}
	}
}
