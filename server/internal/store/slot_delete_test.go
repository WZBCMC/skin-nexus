package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestHashLockOneAcquisitionDeadline(t *testing.T) {
	// Block three seconds on another local writer, then exhaust connection slots.
	// The virtual clock checks both boundaries without a five-second wall wait.
	synctest.Test(t, func(t *testing.T) {
		s := &Mysql{hashSlots: make(chan struct{}, 1)}
		s.hashSlots <- struct{}{}
		held := make(chan struct{})
		s.hashLocks.Store("shared", held)
		time.AfterFunc(3*time.Second, func() { s.hashLocks.Delete("shared"); close(held) })
		for _, key := range []string{"shared", "held"} {
			if key == "held" {
				s.hashLocks.Store(key, make(chan struct{}))
			}
			start := time.Now()
			err := s.WithHashLock(t.Context(), key, func(context.Context) error {
				return errors.New("unexpected admission")
			})
			if !errors.Is(err, ErrBusy) || time.Since(start) != 5*time.Second {
				t.Fatalf("%s: %v after %v", key, err, time.Since(start))
			}
		}
		if _, ok := s.hashLocks.Load("shared"); ok {
			t.Fatal("leaked local lock after slot timeout")
		}
	})
}

func TestSlotAndDeleteInterleaving(t *testing.T) {
	checkSlotAndDelete(t, openSQLiteStore(t))
}

func checkSlotAndDelete(t *testing.T, s *Mysql) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	uid, err := s.CreateUser(ctx, "wear@example.org", "wearer", "x", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateUser(ctx, "other@example.org", "other", "x", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	pid, _, err := s.CreatePlayer(ctx, uid, "Wearer")
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	checkStamp := func(want time.Time) {
		t.Helper()
		var got time.Time
		if err := s.db.QueryRowContext(ctx, "SELECT updated_at FROM players WHERE id=?", pid).Scan(&got); err != nil || !got.Equal(want) {
			t.Fatalf("updated_at=%v want %v: %v", got, want, err)
		}
	}
	for i := range 4 {
		tid, err := s.AddTexture(ctx, other, "skin", hashOf(fmt.Sprint(i)), "default", TextureMeta{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddClosetEntry(ctx, uid, tid, ""); err != nil {
			t.Fatal(err)
		}
		wear := func() error { return s.SetPlayerSlotFromCloset(ctx, pid, uid, "skin", tid) }
		if i >= 2 {
			wear = func() error { return s.SetPlayerSlot(ctx, pid, 0, "skin", tid) }
		}
		remove := func() error { _, err := s.DeleteTexture(ctx, tid, other, other, true, "test"); return err }
		first, second := wear, remove
		deleteFirst := i%2 == 0
		if deleteFirst {
			first, second = remove, wear
		}
		// Both writers consult the store clock after locking the texture. Hold
		// that point while starting the other operation in a second goroutine.
		acquired, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		s.now = func() time.Time {
			once.Do(func() { close(acquired); <-release })
			return stamp
		}
		a, b := make(chan error, 1), make(chan error, 1)
		go func() { a <- first() }()
		select {
		case <-acquired:
		case err := <-a:
			t.Fatal("first did not lock", err)
		case <-ctx.Done():
			close(release)
			t.Fatal(ctx.Err())
		}
		go func() { b <- second() }()
		// Wait for the competing transaction to actually reserve a connection.
		for s.DB().Stats().InUse < 2 {
			select {
			case err := <-b:
				close(release)
				t.Fatal("second operation finished while first held locks", err)
			case <-ctx.Done():
				close(release)
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
		close(release)
		if err := <-a; err != nil {
			t.Fatal(err)
		}
		if err := <-b; deleteFirst && !errors.Is(err, ErrSlotTextureMissing) || !deleteFirst && err != nil {
			t.Fatalf("order %d: %v", i, err)
		}
		if p, err := s.PlayerByID(ctx, pid); err != nil || p.SkinTID != 0 {
			t.Fatalf("dangling slot: %+v %v", p, err)
		}
		var dangling int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM players WHERE tid_skin IS NOT NULL OR tid_cape IS NOT NULL").Scan(&dangling); err != nil || dangling != 0 {
			t.Fatal("raw dangling reference", dangling, err)
		}
		if !deleteFirst {
			checkStamp(stamp)
		}
		stamp = stamp.Add(time.Minute)
	}
	s.now = func() time.Time { return stamp }
	tid, err := s.AddTexturePrivate(ctx, uid, "skin", hashOf("ab"), "default", TextureMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlayerSlotFromCloset(ctx, pid, uid, "skin", tid); !errors.Is(err, ErrForbidden) {
		t.Fatal("own upload removed from closet", err)
	}
	if _, err := s.AddClosetEntry(ctx, uid, tid, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlayerSlotFromCloset(ctx, pid, uid, "skin", tid); err != nil {
		t.Fatal(err)
	}
	checkStamp(stamp)
	if err := s.SetPlayerSlot(ctx, pid, 0, "cape", tid); !errors.Is(err, ErrSlotTypeMismatch) {
		t.Fatal("wrong type", err)
	}
	if err := s.RemoveClosetEntryByTID(ctx, uid, tid); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlayerSlotFromCloset(ctx, pid, uid, "skin", tid); !errors.Is(err, ErrForbidden) {
		t.Fatal("missing closet entry", err)
	}
	stamp = stamp.Add(time.Minute)
	if err := s.SetPlayerSlotFromCloset(ctx, pid, uid, "skin", 0); err != nil {
		t.Fatal(err)
	}
	checkStamp(stamp)
	shared, err := s.AddTexture(ctx, other, "cape", hashOf("bc"), "", TextureMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddClosetEntry(ctx, uid, shared, ""); err != nil {
		t.Fatal(err)
	}
	hidden := false
	if err := s.UpdateTextureMeta(ctx, shared, other, TextureMetaPatch{Public: &hidden}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlayerSlotFromCloset(ctx, pid, uid, "cape", shared); !errors.Is(err, ErrForbidden) {
		t.Fatal("visibility change ignored", err)
	}
	if err := s.SetPlayerSlot(ctx, pid, 0, "cape", shared); err != nil {
		t.Fatal("admin curation failed", err)
	}
}
