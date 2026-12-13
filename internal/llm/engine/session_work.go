package engine

import (
	"context"
	"errors"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

// ErrSessionWorkSettling means an explicit interruption is still draining
// actual executions. A cancelled tool result alone does not clear this fence.
var ErrSessionWorkSettling = errors.New("interrupted session work is still settling")

// workSettlement is guarded by Engine.callbackMu. A channel is installed
// to notify waiters when work finishes. For sessions, it also fences admission.
type workSettlement struct {
	active int
	done   chan struct{}
}

func (w *workSettlement) settlement() <-chan struct{} {
	if w.done == nil {
		w.done = make(chan struct{})
	}
	return w.done
}

func (w *workSettlement) settle() {
	if w.done != nil {
		close(w.done)
		w.done = nil
	}
}

// InterruptSessionWork synchronously fences dispatch and signals detached
// scripts for this exact session (including the empty, unscoped session ID).
// The caller must separately stop the source run and gate replacement/admission
// until the run has stopped and the returned wait function succeeds. The wait
// may be called repeatedly or by multiple callers; timing out does not unfence
// execution. Actual settlement clears the engine fence even if no one waits.
func (e *Engine) InterruptSessionWork(sessionID string) func(context.Context) error {
	var settled <-chan struct{}
	if e != nil {
		s := e.codeModeSessions
		if s != nil {
			// Serialize the fence and cancellation snapshot with cell admission.
			s.mu.Lock()
			defer s.mu.Unlock()
		}
		e.callbackMu.Lock()
		if e.sessionWork[sessionID] != nil || e.unscopedBridgeTools > 0 {
			settled = e.sessionWorkLocked(sessionID).settlement()
		}
		e.callbackMu.Unlock()
		if s != nil {
			s.interruptCellsLocked(sessionID)
		}
	}
	return func(ctx context.Context) error { return WaitForSettlement(ctx, settled) }
}

// WaitForSettlement prefers observed completion over a simultaneous timeout.
func WaitForSettlement(ctx context.Context, done <-chan struct{}) error {
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			select {
			case <-done:
			default:
				return ctx.Err()
			}
		}
	}
	return nil
}

// SessionWorkSettling is an admission guard, not a run or transition status.
// Ordinary cancellation does not set it, and it clears on actual settlement.
func (e *Engine) SessionWorkSettling(sessionID string) bool {
	if e == nil {
		return false
	}
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return e.sessionWorkFencedLocked(sessionID)
}

func (e *Engine) sessionWorkFencedLocked(sessionID string) bool {
	work := e.sessionWork[sessionID]
	return work != nil && work.done != nil
}

func (e *Engine) tryStartSessionWork(sessionID string) bool {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	if e.sessionWorkFencedLocked(sessionID) {
		return false
	}
	e.sessionWorkLocked(sessionID).active++
	return true
}

func (e *Engine) sessionWorkLocked(sessionID string) *workSettlement {
	work := e.sessionWork[sessionID]
	if work == nil {
		if e.sessionWork == nil {
			e.sessionWork = make(map[string]*workSettlement)
		}
		work = &workSettlement{}
		e.sessionWork[sessionID] = work
	}
	return work
}

func (e *Engine) finishSessionWork(sessionID string) {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	e.sessionWork[sessionID].active--
	e.settleSessionWorkLocked(sessionID)
}

func (e *Engine) settleSessionWorkLocked(sessionID string) {
	work := e.sessionWork[sessionID]
	if work.active == 0 && (work.done == nil || e.unscopedBridgeTools == 0) {
		delete(e.sessionWork, sessionID)
		work.settle()
	}
}

// beginToolWork charges the lease to both the tool-only global view (for
// checkpoints and legacy rush callers) and the conversation's stop fence.
// Native bridges without session metadata conservatively join any stop on
// their engine; do not guess ownership from the most recent session.
func (e *Engine) beginToolWork(ctx context.Context, bridged bool) (func(), error) {
	id := core.SessionIDFromContext(ctx)
	unscoped := bridged && id == ""
	for {
		e.callbackMu.Lock()
		err := ctx.Err()
		frozen := e.steeringTransitionDone
		if err == nil && e.toolWorkFencedLocked(id, unscoped) {
			err = ErrSessionWorkSettling
		}
		if err != nil {
			e.callbackMu.Unlock()
			return nil, err
		}
		if frozen != nil {
			e.callbackMu.Unlock()
			if err := WaitForSettlement(ctx, frozen); err != nil {
				return nil, err
			}
			continue
		}
		e.toolWork.active++
		e.toolWork.settlement()
		if unscoped {
			e.unscopedBridgeTools++
		} else {
			e.sessionWorkLocked(id).active++
		}
		e.callbackMu.Unlock()
		return func() { e.finishToolWork(id, unscoped) }, nil
	}
}

func (e *Engine) toolWorkFencedLocked(id string, unscoped bool) bool {
	if !unscoped {
		return e.sessionWorkFencedLocked(id)
	}
	for _, work := range e.sessionWork {
		if work.done != nil {
			return true
		}
	}
	return false
}

func (e *Engine) finishToolWork(id string, unscoped bool) {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	e.toolWork.active--
	if e.toolWork.active == 0 {
		e.toolWork.settle()
	}
	if !unscoped {
		e.sessionWork[id].active--
		e.settleSessionWorkLocked(id)
		return
	}
	e.unscopedBridgeTools--
	if e.unscopedBridgeTools == 0 {
		for id := range e.sessionWork {
			e.settleSessionWorkLocked(id)
		}
	}
}

// Retain a source's dispatch lifetime from admission, even before its first
// model call. Otherwise a Stop with no active tools could open a gap for that
// source to dispatch while its caller is still delivering cancellation.
func newSessionWorkStream(ctx context.Context, done func(), run func(context.Context, corestream.Sender) error) core.Stream {
	var start sync.Once
	return corestream.NewWithCancelHook(ctx, func() {
		// Also covers stream ownership rejection, where run is never called.
		start.Do(done)
	}, func(ctx context.Context, send corestream.Sender) error {
		started := false
		start.Do(func() { started = true })
		if !started {
			return ctx.Err()
		}
		defer done()
		return run(ctx, send)
	})
}
