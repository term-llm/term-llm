package agentbarrier

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

// A session's latest Stop is also a generation token for asynchronous wakes.
// Keep it after settlement so a prepared wake cannot outlive its authority.
type Stop struct {
	SessionID string
	Done      chan struct{}
	Err       error // published by closing Done
}

func (s *Stop) Settled() bool {
	if s == nil {
		return true
	}
	select {
	case <-s.Done:
		return s.Err == nil
	default:
		return false
	}
}

func (s *Stop) Settle(ctx context.Context, store session.Store, unsent *Unsent, eng *engine.Engine, wait func(context.Context) error, handoff <-chan struct{}) {
	defer close(s.Done)
	id := s.SessionID
	durable, _ := session.AsUnsentSteeringStore(store)
	persist := func(ctx context.Context) error {
		if err := runpkg.SuppressConversationWakes(ctx, store, id); err != nil {
			return err
		}
		if durable != nil {
			return durable.ParkPendingSteering(ctx, id)
		}
		return nil
	}
	// Record the durable intent promptly, then repeat after late children and
	// any in-flight Rush admission settle.
	persistCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	_ = persist(persistCtx)
	cancel()
	if s.Err = wait(ctx); s.Err != nil {
		return
	}
	if s.Err = engine.WaitForSettlement(ctx, handoff); s.Err != nil {
		return
	}
	if eng != nil {
		entries := eng.DrainSteering()
		if durable == nil {
			unsent.Keep(id, entries)
		}
	}
	persistCtx, cancel = context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	s.Err = persist(persistCtx)
}

type StopNotice struct {
	Stop    *Stop
	Waiting bool
}

func (s *Stop) NoticeCmd(ctx context.Context, limit time.Duration) tea.Cmd {
	return func() tea.Msg {
		var timeout <-chan time.Time
		if limit > 0 {
			timer := time.NewTimer(limit)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case <-s.Done:
			return StopNotice{Stop: s}
		case <-timeout:
			return StopNotice{Stop: s, Waiting: true}
		case <-ctx.Done():
			return nil
		}
	}
}
