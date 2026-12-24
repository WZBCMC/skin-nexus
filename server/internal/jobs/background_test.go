package jobs

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackgroundBoundsAndDrain(t *testing.T) {
	g := NewBackground(2, 1)
	release := make(chan struct{})
	var ran atomic.Int32
	for i := range 4 {
		if got := g.TryGo(func(ctx context.Context) {
			<-release
			if ctx.Err() != nil {
				t.Error("cancelled during normal drain")
			}
			ran.Add(1)
		}); got != (i < 3) {
			t.Fatal("admission", i, got)
		}
	}
	close(release)
	g.Shutdown(t.Context())
	if ran.Load() != 3 || g.TryGo(nil) {
		t.Fatal("shutdown", ran.Load())
	}
}

func TestBackgroundCancelsOnDeadline(t *testing.T) {
	g := NewBackground(1, 1)
	done := make(chan struct{})
	g.TryGo(func(ctx context.Context) { <-ctx.Done(); close(done) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stopped := make(chan struct{})
	go func() { g.Shutdown(ctx); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("worker blocked shutdown")
	}
	select {
	case <-done:
	default:
		t.Fatal("returned before cleanup")
	}
}

func TestBackgroundRaceShutdown(t *testing.T) {
	g := NewBackground(3, 10)
	var wg sync.WaitGroup
	var accepted, executed atomic.Int32
	for range 64 {
		wg.Go(func() {
			if g.TryGo(func(context.Context) { executed.Add(1) }) {
				accepted.Add(1)
			}
		})
	}
	g.Shutdown(t.Context())
	wg.Wait()
	if accepted.Load() != executed.Load() {
		t.Fatal(accepted.Load(), executed.Load())
	}
}
