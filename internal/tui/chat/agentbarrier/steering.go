package agentbarrier

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

// Steering owns one frozen handoff until replacement or failure settlement.
type Steering struct {
	ID                              string
	ctx                             context.Context
	eng                             *engine.Engine
	owner                           engine.SteeringTransition
	store                           session.Store
	durable                         session.RushStore
	source                          session.RushOperation
	entries                         []engine.QueuedSteering
	cancelSource                    func()
	sourceDone                      <-chan struct{}
	release                         func(*Steering)
	unsent                          *Unsent
	released                        chan struct{}
	admitted                        chan struct{}
	started, cancelled, interrupted atomic.Bool
	cleanup, interrupt              sync.Once
	wait                            func(context.Context) error
	op                              *session.RushOperation // published by closing admitted
}

func Freeze(ctx context.Context, eng *engine.Engine, store session.Store, source session.RushOperation, cancelSource func(), sourceDone <-chan struct{}, unsent *Unsent, release func(*Steering)) (*Steering, error) {
	durable, _ := session.AsRushStore(store)
	if store != nil && durable == nil {
		return nil, errors.New("durable_store_unavailable")
	}
	owner := engine.SteeringTransition{OperationID: source.RequestID, Fence: source.Fence}
	entries, err := eng.FreezeSteering(owner)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return &Steering{ID: owner.OperationID, ctx: ctx, eng: eng, owner: owner, store: store, durable: durable, source: source, entries: entries,
		cancelSource: cancelSource, sourceDone: sourceDone, release: release, unsent: unsent, released: make(chan struct{}), admitted: make(chan struct{})}, nil
}

func (s *Steering) Cancelled() bool           { return s.cancelled.Load() }
func (s *Steering) Released() <-chan struct{} { return s.released }
func (s *Steering) Commit()                   { s.eng.ReleaseSteeringFreeze(s.owner, true) }

func (s *Steering) Cancel() {
	s.cancelled.Store(true)
	if s.started.CompareAndSwap(false, true) {
		close(s.admitted) // a command that has not started cannot acquire a ledger reservation
	}
	s.fail(context.Canceled)
}

func (s *Steering) signal() {
	s.interrupt.Do(func() {
		s.wait = runpkg.InterruptConversation(s.eng, s.source.SessionID, s.sourceDone)
		s.interrupted.Store(true)
		s.cancelSource()
	})
}

func (s *Steering) Run(buildRows func([]engine.QueuedSteering) []*session.Message) (rows []*session.Message, err error) {
	if !s.started.CompareAndSwap(false, true) {
		return nil, context.Canceled
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	s.op, err = s.admit(ctx)
	close(s.admitted)
	defer func() {
		if err != nil {
			s.fail(err)
		}
	}()
	if err != nil {
		return nil, err
	}
	if s.Cancelled() {
		return nil, context.Canceled
	}
	s.signal()
	_ = runpkg.SuppressConversationWakes(ctx, s.store, s.source.SessionID)
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	if err := runpkg.SuppressConversationWakes(ctx, s.store, s.source.SessionID); err != nil {
		return nil, err
	}
	if s.Cancelled() {
		return nil, context.Canceled
	}
	rows = buildRows(s.entries)
	if s.op != nil {
		op, err := s.durable.AdvanceRush(ctx, s.op, session.RushStarting, "")
		if err != nil {
			return nil, err
		}
		if s.Cancelled() {
			return nil, context.Canceled
		}
		if _, err := s.durable.CommitRushInitialInput(ctx, op, rows); err != nil {
			return nil, err
		}
		s.Commit()
	}
	return rows, nil
}

func (s *Steering) admit(ctx context.Context) (*session.RushOperation, error) {
	if s.durable == nil {
		return nil, nil
	}
	store, ok := session.AsPendingSteeringStore(s.store)
	if !ok {
		return nil, errors.New("durable_store_unavailable")
	}
	pending := make([]session.PendingSteering, 0, len(s.entries))
	for _, entry := range s.entries {
		row := runpkg.PendingSteeringRow(s.source.SessionID, entry)
		if err := store.SavePendingSteering(ctx, row); err != nil {
			return nil, err
		}
		pending = append(pending, row)
	}
	if err := runpkg.PauseGoal(ctx, s.store, s.source.SessionID); err != nil {
		return nil, err
	}
	if s.Cancelled() {
		return nil, context.Canceled
	}
	op, err := s.durable.AdmitRush(ctx, s.source, pending)
	if err == nil && op.Status == session.RushNoop {
		return nil, errors.New("nothing to steer")
	}
	return op, err
}

func (s *Steering) fail(cause error) {
	s.cleanup.Do(func() { go s.settleFailure(cause) })
}

func (s *Steering) settleFailure(cause error) {
	if engine.WaitForSettlement(s.ctx, s.admitted) != nil {
		return
	}
	// Admission either transferred ownership to the durable ledger or did
	// not interrupt the source. Only the latter may roll the freeze back.
	if s.op == nil && !s.Cancelled() && !s.interrupted.Load() {
		s.eng.ReleaseSteeringFreeze(s.owner, false)
	} else {
		s.signal()
		status := session.RushBlocked
		if s.Cancelled() {
			status = session.RushCancelled
		}
		if !runpkg.ParkRush(s.ctx, s.durable, s.op, status, cause.Error()) || s.wait(s.ctx) != nil {
			return
		}
		if !runpkg.RetrySettlement(s.ctx, func(ctx context.Context) error {
			return runpkg.SuppressConversationWakes(ctx, s.store, s.source.SessionID)
		}) {
			return
		}
		if s.eng.ParkSteeringFreeze(s.owner) && s.store == nil {
			s.unsent.Keep(s.source.SessionID, s.entries)
		}
	}
	s.release(s)
	close(s.released)
}
