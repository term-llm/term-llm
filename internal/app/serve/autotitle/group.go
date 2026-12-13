// Package autotitle bounds background title work across Web clients.
package autotitle

import (
	"context"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/restart"
)

const (
	MaxAttempts = 2
	concurrency = 2
	timeout     = 35 * time.Second
)

type attempt struct {
	basis, count int
	refreshID    string
}

// Group shares slots and shutdown between automatic first titles and explicit
// refresh requests. A refresh doesn't spend the first-title retry budget.
type Group struct {
	mu       sync.Mutex
	workers  sync.WaitGroup
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
	initial  map[string]bool
	attempts map[string]attempt
	slots    chan struct{}
}

func (g *Group) Start() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancel != nil {
		g.cancel()
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.stopping = false
}

func (g *Group) Stop() {
	g.mu.Lock()
	g.stopping = true
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	g.Wait()
}

func (g *Group) Wait() { g.workers.Wait() }

func (g *Group) begin(parent context.Context, id, responseID string) (context.Context, func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	last := g.attempts[id]
	if g.stopping || (responseID == "" && (g.initial[id] || last.count >= MaxAttempts)) ||
		(responseID != "" && responseID == last.refreshID) {
		return nil, nil
	}
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	if g.initial == nil {
		g.initial = make(map[string]bool)
		g.attempts = make(map[string]attempt)
		g.slots = make(chan struct{}, concurrency)
	}
	// Only first-title probes share a policy. Two extensions may disagree
	// about whether the same completed response is eligible for refresh.
	if responseID == "" {
		g.initial[id] = true
	}
	g.workers.Add(1)
	ctx, cancel := context.WithTimeout(parent, timeout)
	stop := context.AfterFunc(g.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		if responseID == "" {
			g.mu.Lock()
			delete(g.initial, id)
			g.mu.Unlock()
		}
		g.workers.Done()
	}
}

// Schedule runs the initial attempt off the response's critical path.
func (g *Group) Schedule(id string, run func(context.Context)) {
	root, release, err := restart.Default.Root(context.Background())
	if err != nil {
		return
	}
	defer release()
	ctx, done := g.begin(root, id, "")
	if done == nil {
		return
	}
	if err := restart.Default.Go(ctx, func(ctx context.Context) {
		defer done()
		run(ctx)
	}); err != nil {
		done()
	}
}

// Acquire reserves a model turn after eligibility checks, never for an idle
// watch or duplicate completion. The caller owns the release until generation ends.
func (g *Group) Acquire(ctx context.Context, id string, basis int, responseID string) func() {
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	release := func() { <-g.slots }
	// Don't charge cancelled waiters. Eligibility and the last winner may
	// have changed while this request was queued behind other sessions.
	g.mu.Lock()
	defer g.mu.Unlock()
	last := g.attempts[id]
	if g.stopping || ctx.Err() != nil || (responseID != "" && last.refreshID == responseID) ||
		(responseID == "" && (last.count >= MaxAttempts || (last.count > 0 && basis <= last.basis))) {
		release()
		return nil
	}
	if responseID == "" {
		last.count++
		last.basis = basis
	} else {
		last.refreshID = responseID
	}
	g.attempts[id] = last
	return release
}
