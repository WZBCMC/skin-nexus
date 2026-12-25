package jobs

import (
	"context"
	"sync"
)

// Background is a bounded, in-memory queue for work which must outlive a
// request. Durable plugin jobs use Store instead. Workers retire on idle.
type Background struct {
	ctx           context.Context
	cancel        context.CancelFunc
	mu            sync.Mutex
	wg            sync.WaitGroup
	active, limit int
	pending       chan func(context.Context)
	stopped       bool
}

func NewBackground(workers, backlog int) *Background {
	ctx, cancel := context.WithCancel(context.Background())
	return &Background{
		ctx:     ctx,
		cancel:  cancel,
		limit:   max(1, workers),
		pending: make(chan func(context.Context), max(0, backlog)),
	}
}

// Embedded clients without a server lifecycle still share a finite budget.
var embedded = NewBackground(8, 64)

// TryGo never blocks on queue capacity. The caller must account for rejection.
func (g *Background) TryGo(task func(context.Context)) bool {
	if g == nil {
		g = embedded
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return false
	}
	if g.active < g.limit {
		g.active++
		g.wg.Go(func() { g.run(task) })
		return true
	}
	select {
	case g.pending <- task:
		return true
	default:
		return false
	}
}

// TryGoPrepared reserves capacity before doing a synchronous write. The
// worker may start immediately, but it cannot deliver until prepare commits.
// No queue lock is held over I/O. A failed preparation releases the worker
// without sending anything. Shutdown also cancels a pending preparation.
func (g *Background) TryGoPrepared(ctx context.Context, prepare func(context.Context) error, task func(context.Context)) (bool, error) {
	if g == nil {
		g = embedded
	}
	ready := make(chan struct{})
	var committed bool
	if !g.TryGo(func(worker context.Context) {
		<-ready
		if committed {
			task(worker)
		}
	}) {
		return false, nil
	}
	defer close(ready)
	write, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	if err := prepare(write); err != nil {
		return true, err
	}
	committed = true
	return true, nil
}

func (g *Background) run(task func(context.Context)) {
	for {
		task(g.ctx)
		// Test for idle under the admission lock, so an enqueue cannot race the
		// last worker's exit and leave accepted work with no consumer.
		g.mu.Lock()
		select {
		case task = <-g.pending:
			g.mu.Unlock()
		default:
			g.active--
			g.mu.Unlock()
			return
		}
	}
}

// DrainAfter keeps admission open until all producers have joined. Arm the
// cancellation deadline first, even if a producer itself needs cancellation
// to release a database connection shared with a queue worker.
func (g *Background) DrainAfter(ctx context.Context, producers func() error) error {
	stop := context.AfterFunc(ctx, g.cancel)
	defer stop()
	err := producers()
	g.Shutdown(ctx)
	return err
}

// Shutdown closes admission, allows draining until the shared deadline,
// then signals cancellation and waits for cleanup before the database closes.
func (g *Background) Shutdown(ctx context.Context) {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	stop := context.AfterFunc(ctx, g.cancel)
	g.wg.Wait()
	stop()
	g.cancel()
}
