package serve

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type responseSessionBoundary struct {
	sync.Mutex
	lastReleased string // unlike an allocated epoch, this actually held the active slot
}

func (m *responseRunManager) sessionBoundary(sessionID string) *responseSessionBoundary {
	boundary, _ := m.boundaries.LoadOrStore(sessionID, &responseSessionBoundary{})
	return boundary.(*responseSessionBoundary)
}

type stopTarget struct {
	ResponseID string `json:"expected_response_id"`
	Epoch      int64  `json:"expected_run_epoch"`
	RushID     string `json:"rush_id"`
}

func (s *serveServer) handleSessionStop(w http.ResponseWriter, r *http.Request, sid string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeOpenAIError(w, 405, "invalid_request_error", "POST required")
		return
	}
	var target stopTarget
	if requireJSONContentType(r) != nil || decodeJSONBody(r, &target) != nil || (target != (stopTarget{}) && (target.ResponseID == "" || target.Epoch <= 0)) {
		writeOpenAIError(w, 400, "invalid_request_error", "provide the source response and run epoch or an empty idle stop")
		return
	}
	s.handleStop(w, r, sid, target)
}

func (s *serveServer) handleStop(w http.ResponseWriter, r *http.Request, sid string, target stopTarget) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	result, err := s.stopConversation(ctx, sid, target)
	if err != nil {
		writeStopError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeStopError(w http.ResponseWriter, err error) {
	if errors.Is(err, session.ErrSteeringConflict) || errors.Is(err, errServeSessionBusy) {
		writeOpenAIError(w, 409, "response_owner_conflict", err.Error())
		return
	}
	log.Printf("[serve] stop: %v", err)
	writeOpenAIError(w, 500, "server_error", "could not confirm conversation stop")
}

// Stop names a source generation, not just a speculative operation. If the
// rush hasn't arrived yet, taking the session boundary first invalidates its
// source. If it won the race, cancel the same handoff or its exact successor.
func (s *serveServer) stopConversation(ctx context.Context, sid string, target stopTarget) (map[string]any, error) {
	mgr := s.ensureResponseRuns()
	lock := mgr.sessionBoundary(sid)
	lock.Lock()
	defer lock.Unlock()
	reply := map[string]any{"id": target.ResponseID, "object": "response.cancel", "status": "cancelling", "replayed": false}
	t := mgr.steeringTransition(sid)
	if t != nil {
		if t.source != nil && target.ResponseID != t.source.id && target.ResponseID != t.replacementID {
			return nil, errServeSessionBusy
		}
		if t.op == nil {
			return reply, nil
		}
		if target.RushID != "" && target.RushID != t.op.RequestID {
			return nil, session.ErrSteeringConflict
		}
		target.RushID = t.op.RequestID
	}
	if target.RushID != "" {
		op, err := s.stopRush(ctx, sid, target)
		if err != nil {
			return nil, err
		}
		if op != nil {
			reply["rush"] = op
			switch op.Status {
			case session.RushStarted:
				// A committed replacement can be visible just before its
				// callback. Retire the old freeze before installing Stop.
				if t != nil {
					s.releaseInterruption(sid, t, true)
				}
				target.ResponseID, target.Epoch = op.ReplacementResponseID, 0
			case session.RushNoop:
			default:
				return reply, nil
			}
		}
	}
	run, _ := mgr.get(target.ResponseID)
	if target.ResponseID != "" && (run == nil || run.sessionID != sid || (target.Epoch != 0 && target.Epoch != run.runEpoch)) {
		return nil, session.ErrSteeringConflict
	}
	active := mgr.activeRunID(sid)
	if active != "" && active != target.ResponseID {
		// An automatic child wake can win the race with an idle Stop. A
		// different user's turn must never be cancelled by that stale request.
		wake, _ := mgr.get(active)
		if wake == nil || !wake.recoverableNotification || (target.ResponseID != "" && target.ResponseID != lock.lastReleased) {
			return nil, errServeSessionBusy
		}
		run = wake
	}
	var cancel context.CancelFunc
	if run != nil {
		// A foreground model can finish while Stop is in flight. Only
		// the latest generation can still own conversation-wide Stop.
		if active == "" && lock.lastReleased != "" && lock.lastReleased != run.id {
			return nil, session.ErrSteeringConflict
		}

		if !s.notifications.RetireTurn(s, ctx, run.id) {
			return nil, errors.New("failed to cancel notification turn")
		}
		var accepted bool
		cancel, accepted = run.requestCancel()
		if !accepted {
			reply["status"], reply["replayed"] = run.snapshot()["status"], true
		} else {
			s.ensureChildRuns().lookup(sid).recordUserCancellation()
		}
	}
	var rt *serveRuntime
	if s.sessionMgr != nil {
		rt, _ = s.sessionMgr.Get(sid)
	}
	stop := &serveSteeringTransition{runtime: rt, source: run}
	return reply, s.beginInterruption(ctx, sid, stop, cancel)
}

// Starting the replacement and stopping it compete at the initial-input CAS.
// A stale revision can only move forward through waiting and starting.
func (s *serveServer) stopRush(ctx context.Context, sid string, target stopTarget) (*session.RushOperation, error) {
	store, ok := session.AsRushStore(s.store)
	if !ok {
		return nil, errServeSessionBusy
	}
	op, err := store.GetRush(ctx, sid, target.RushID)
	if errors.Is(err, session.ErrNotFound) {
		return nil, nil
	} // Stop arrived before the POST.
	if err != nil {
		return nil, err
	}
	if target.ResponseID == op.ReplacementResponseID {
		run, _ := s.responseRuns.get(target.ResponseID)
		if run == nil || run.runEpoch != target.Epoch {
			return nil, session.ErrSteeringConflict
		}
	} else if op.SourceResponseID != target.ResponseID || target.Epoch != op.SourceEpoch {
		return nil, session.ErrSteeringConflict
	}
	for op.Status.Active() {
		next, err := store.AdvanceRush(ctx, op, session.RushCancelled, "stopped by user")
		if !errors.Is(err, session.ErrSteeringConflict) {
			return next, err
		}
		op, err = store.GetRush(ctx, op.SessionID, op.RequestID)
		if err != nil {
			return nil, err
		}
	}
	return op, nil
}

// This is the only owner of the gap between old and new turns. Stop is a
// handoff with no successor. The timeout revokes replacement permission, not
// the reservation: real tool completion releases it even with no UI polling.
func (s *serveServer) beginInterruption(ctx context.Context, sid string, t *serveSteeringTransition, cancelRun context.CancelFunc) error {
	mgr := s.responseRuns
	mgr.steeringTransitions.Store(sid, t)
	var eng *engine.Engine
	if t.runtime != nil {
		t.runtime.admittedActivity.Add(1)
		eng = t.runtime.engine
		t.runtime.sideQuestion.CancelActive()
	}
	var done <-chan struct{}
	if t.source != nil {
		done = t.source.settled
	}
	settle := runpkg.InterruptConversation(eng, sid, done)
	// Persist suppression and remove queued input from delivery before ACK.
	err := s.persistInterruption(ctx, sid, t)
	if startErr := mgr.start(func() {
		if cancelRun != nil {
			cancelRun()
		}
		s.settleInterruption(sid, t, settle, err)
	}); startErr != nil {
		if cancelRun != nil {
			cancelRun()
		}
		// start fails only on shutdown. Do not drop a reservation for
		// unsettled work; restart reconciliation parks any unfinished rush.
		return startErr
	}
	return err
}

func (s *serveServer) persistInterruption(ctx context.Context, sid string, t *serveSteeringTransition) error {
	err := errors.Join(runpkg.SuppressConversationWakes(ctx, s.store, sid), runpkg.PauseGoal(ctx, s.store, sid))
	if t.op != nil {
		return err
	}
	if t.runtime != nil {
		t.runtime.clearSteeringQueue()
	}
	if store, ok := session.AsUnsentSteeringStore(s.store); ok {
		err = errors.Join(err, store.ParkPendingSteering(ctx, sid))
	}
	return err
}

func (s *serveServer) settleInterruption(sid string, t *serveSteeringTransition, settle func(context.Context) error, err error) {
	ctx, closeCtx := s.contextWithShutdown(context.Background())
	defer closeCtx()
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store, _ := session.AsRushStore(s.store)
	op := t.op
	if op != nil && err == nil {
		op, err = store.AdvanceRush(bounded, op, session.RushWaiting, "")
	}
	if settle(bounded) != nil {
		if !runpkg.ParkRush(ctx, store, t.op, session.RushBlocked, "settlement_unknown") {
			return
		}
		if settle(ctx) != nil {
			return
		}
		op = nil
	}
	if !runpkg.RetrySettlement(ctx, func(ctx context.Context) error {
		return s.persistInterruption(ctx, sid, t)
	}) {
		return
	}
	if op != nil && err == nil {
		t.source.mu.Lock()
		failed := t.source.durableHandoffErr != ""
		t.source.mu.Unlock()
		if !failed && s.startSteeredRun(ctx, store, t, op) == nil {
			return
		}
	}
	if err != nil && !errors.Is(err, session.ErrSteeringConflict) {
		log.Printf("[serve] interrupt %s: %v", sid, err)
	}
	s.releaseInterruption(sid, t, false)
}
