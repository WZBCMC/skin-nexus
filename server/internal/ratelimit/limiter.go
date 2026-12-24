// Package ratelimit provides the auth-endpoint protection layer (P1
// ygg_rate_limit, chosen design 2026-10-23: sliding-window per IP +
// consecutive-failure lockout per identifier — the Laravel/Cloudflare-style
// mainstream, in-memory with bounded sweep; single-instance deployment model,
// no external dependency).
//
// Two independent key spaces (callers prefix keys):
//
//	ip:1.2.3.4 — request sliding window (Allow): catches resource abuse;
//	id:bob     — consecutive-failure lockout (Fail/Succeed/Locked): catches
//	             targeted password guessing even from rotating IPs.
//
// Failures do NOT lock IPs (shared NAT would punish everyone); window hits
// do NOT lock identifiers. Thresholds come from the settings panel at boot.
package ratelimit

import (
	"sync"
	"time"
)

type failRec struct {
	count       int
	windowStart int64
	lockedUntil int64
}

// Limiter is a sliding-window + failure-lockout rate limiter. Timestamps
// are milliseconds (UnixMilli) — Seconds() truncation silently zeroed
// sub-second windows in tests.
type Limiter struct {
	Windows
	fails    map[string]failRec
	done     chan struct{}
	maxReqs  int
	window   time.Duration
	failMax  int
	failWin  time.Duration
	stop     chan struct{}
	stopOnce sync.Once
}

// New builds a limiter and starts its sweeper. Non-positive maxReqs or
// failMax disables that layer (zero = off). Non-positive window/failWin are
// clamped (review B P2: a zero window panicked the sweeper ticker, and a
// zero failWin silently killed the lockout layer).
func New(maxReqs int, window time.Duration, failMax int, failWin time.Duration) *Limiter {
	if window <= 0 {
		window = time.Minute
	}
	if failWin <= 0 {
		failWin = 15 * time.Minute
	}
	l := &Limiter{
		done:    make(chan struct{}),
		fails:   make(map[string]failRec),
		maxReqs: maxReqs,
		window:  window,
		failMax: failMax,
		failWin: failWin,
		stop:    make(chan struct{}),
	}
	go l.sweepLoop()
	return l
}

// Allow reports whether a request may proceed for key (sliding window of
// maxReqs per window) and records the hit when allowed.
func (l *Limiter) Allow(key string) bool {
	return l.Take(key, l.maxReqs, l.window)
}

// Fail records one failed credential attempt for key (identifier space).
// failMax failures inside failWin lock the key until the window elapses.
func (l *Limiter) Fail(key string) {
	key = Key(key)
	if l.failMax <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	win := l.failWin.Milliseconds()
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.fails[key]
	if !ok && len(l.fails) >= MaxKeys {
		return
	}
	if now > f.windowStart+win {
		f = failRec{windowStart: now}
	}
	f.count++
	if f.count >= l.failMax {
		f.lockedUntil = now + win
	}
	l.fails[key] = f
}

// Locked reports whether key is currently in failure lockout.
func (l *Limiter) Locked(key string) bool {
	key = Key(key)
	now := time.Now().UnixMilli()
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.fails[key]
	return ok && now < f.lockedUntil || !ok && len(l.fails) >= MaxKeys
}

// Succeed clears failure state for key after a valid credential check.
func (l *Limiter) Succeed(key string) {
	key = Key(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}

// RetryAfter returns the remaining lockout seconds (0 = not locked) —
// feeds the 429 Retry-After header.
func (l *Limiter) RetryAfter(key string) time.Duration {
	key = Key(key)
	now := time.Now().UnixMilli()
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.fails[key]
	if !ok && len(l.fails) >= MaxKeys {
		return min(l.failWin, 30*time.Second)
	}
	if !ok || now >= f.lockedUntil {
		return 0
	}
	return time.Duration(f.lockedUntil-now) * time.Millisecond
}

// sweepLoop drops stale request timestamps and expired failure records so
// memory stays bounded by active keys.
func (l *Limiter) sweepLoop() {
	defer close(l.done)
	t := time.NewTicker(min(l.window, l.failWin, 30*time.Second))
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case now := <-t.C:
			l.sweep(now.UnixMilli())
		}
	}
}

func (l *Limiter) sweep(now int64) {
	l.Windows.Sweep(now)
	win := l.failWin.Milliseconds()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, f := range l.fails {
		if f.lockedUntil <= now && now > f.windowStart+win {
			delete(l.fails, k)
		}
	}
}

// Stop halts the sweeper; idempotent (review B P2: double close panicked).
func (l *Limiter) Stop() {
	l.stopOnce.Do(func() { close(l.stop) })
	<-l.done
}
