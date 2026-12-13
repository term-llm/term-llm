package serve

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type rushContextKey struct{}
type rushInitialInputKey struct{}

func rushFromContext(ctx context.Context) *session.RushOperation {
	op, _ := ctx.Value(rushContextKey{}).(*session.RushOperation)
	return op
}

type serveSteeringTransition struct {
	op            *session.RushOperation
	replacementID string
	source        *responseRun
	runtime       *serveRuntime
	owner         engine.SteeringTransition
	finish        sync.Once
}

func (m *responseRunManager) steeringTransition(sessionID string) *serveSteeringTransition {
	if m == nil {
		return nil
	}
	v, ok := m.steeringTransitions.Load(sessionID)
	if !ok {
		return nil
	}
	return v.(*serveSteeringTransition)
}

func (s *serveServer) handleSteeringRush(w http.ResponseWriter, r *http.Request, sessionID, suffix string) {
	store, ok := session.AsRushStore(s.store)
	if !ok {
		writeOpenAIError(w, 422, "rush_unavailable", "durable_store_unavailable")
		return
	}
	if suffix != "" {
		id := strings.TrimSuffix(suffix, "/cancel")
		op, err := store.GetRush(r.Context(), sessionID, id)
		if err != nil {
			writeOpenAIError(w, 404, "not_found_error", "rush operation not found")
			return
		}
		if r.Method == http.MethodPost && suffix != id {
			result, err := s.stopConversation(r.Context(), sessionID, stopTarget{op.SourceResponseID, op.SourceEpoch, id})
			if err != nil {
				writeStopError(w, err)
				return
			}
			writeJSON(w, 200, result["rush"])
			return
		}
		if r.Method == http.MethodGet && suffix == id {
			writeJSON(w, 200, op)
			return
		}

		writeOpenAIError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	if r.Method != http.MethodPost {
		writeOpenAIError(w, 405, "invalid_request_error", "method not allowed")
		return
	}
	var req struct {
		ExpectedResponseID string `json:"expected_response_id"`
		ExpectedRunEpoch   int64  `json:"expected_run_epoch"`
		RequestID          string `json:"request_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil || strings.TrimSpace(req.RequestID) == "" || strings.TrimSpace(req.ExpectedResponseID) == "" || req.ExpectedRunEpoch <= 0 {
		writeOpenAIError(w, 400, "invalid_request_error", "request_id, expected_response_id and positive expected_run_epoch are required")
		return
	}
	// The same per-session lock orders duplicate requests, Stop, and run
	// release. Only the bounded admission transaction, never settlement, waits here.
	mgr := s.ensureResponseRuns()
	boundary := mgr.sessionBoundary(sessionID)
	boundary.Lock()
	defer boundary.Unlock()
	if existing, err := store.GetRush(r.Context(), sessionID, req.RequestID); err == nil {
		if existing.SourceResponseID != req.ExpectedResponseID || existing.SourceEpoch != req.ExpectedRunEpoch {
			writeOpenAIError(w, 409, "rush_conflict", "request ID already used for another source")
			return
		}
		writeJSON(w, 200, existing)
		return
	} else if !errors.Is(err, session.ErrNotFound) {
		writeOpenAIError(w, 500, "server_error", "failed to read rush operation")
		return
	}

	if s.sessionMgr == nil {
		writeOpenAIError(w, 404, "not_found_error", "session not found")
		return
	}
	rt, ok := s.sessionMgr.Get(sessionID)
	if !ok || rt.engine == nil {
		writeOpenAIError(w, 409, "response_owner_conflict", "no active run")
		return
	}
	source, _ := mgr.get(req.ExpectedResponseID)
	if mgr.activeRunID(sessionID) != req.ExpectedResponseID || source == nil || source.runEpoch != req.ExpectedRunEpoch || mgr.steeringTransition(sessionID) != nil {
		writeOpenAIError(w, 409, "response_owner_conflict", "active response changed or transitioning")
		return
	}
	if source.settled == nil || !source.rushStateful {
		writeOpenAIError(w, 422, "rush_unavailable", "run_not_consuming")
		return
	}
	owner := engine.SteeringTransition{OperationID: req.RequestID, Fence: req.ExpectedRunEpoch}
	rt.steeringMutationMu.Lock()
	entries, err := rt.engine.FreezeSteering(owner)
	rt.steeringMutationMu.Unlock()
	if err != nil {
		writeOpenAIError(w, 422, "rush_unavailable", err.Error())
		return
	}
	replacement := "resp_" + randomSuffix()
	pending := make([]session.PendingSteering, 0, len(entries))
	for _, entry := range entries {
		pending = append(pending, runpkg.PendingSteeringRow(sessionID, entry))
	}
	admissionCtx, admissionCancel := context.WithTimeout(session.ContextWithNotificationOrigin(context.WithoutCancel(r.Context()), s.notifications.Origin(s, r, isFirstPartyUIResponseRequest(r))), 4*time.Second)
	defer admissionCancel()
	op, err := store.AdmitRush(admissionCtx, session.RushOperation{SessionID: sessionID, RequestID: req.RequestID, SourceResponseID: source.id, SourceEpoch: source.runEpoch, Fence: owner.Fence, ReplacementResponseID: replacement}, pending)
	if err != nil {
		rt.engine.ReleaseSteeringFreeze(owner, false)
		writeOpenAIError(w, 500, "server_error", "failed to persist rush; current run was not interrupted")
		return
	}
	if op.Status == session.RushNoop {
		rt.engine.ReleaseSteeringFreeze(owner, false)
		writeJSON(w, 200, op)
		return
	}
	// Admission belongs to the server, never to the HTTP connection.
	transition := &serveSteeringTransition{source: source, runtime: rt, owner: owner, replacementID: replacement, op: op}
	cancelRun, _ := source.requestCancel()
	if err := s.beginInterruption(admissionCtx, sessionID, transition, cancelRun); err != nil {
		writeOpenAIError(w, 500, "server_error", err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, op)
}

func (s *serveServer) startSteeredRun(ctx context.Context, store session.RushStore, t *serveSteeringTransition, op *session.RushOperation) error {
	sid := op.SessionID
	op, err := store.AdvanceRush(ctx, op, session.RushStarting, "")
	if err != nil {
		return err
	}
	// Frozen entries cannot have been drained by the source. Retain each row and
	// client ID as an ordered batch, not a text concatenation or fake user notice.
	messages := []core.Message{{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: engine.SteeringInterruptionNotice}}}}
	for _, entry := range op.Entries {
		messages = append(messages, entry.Steering.Message)
	}
	req := t.source.rushRequest
	_, err = s.startResponseRun(t.runtime, true, false, messages, req, sid, startResponseRunOptions{uiSession: true, previousResponseID: t.source.id, rush: op,
		onInitialInput: func() { s.releaseInterruption(sid, t, true) },
		onDone:         func() { s.releaseInterruption(sid, t, false) },
	})
	return err
}

func (s *serveServer) releaseInterruption(sid string, t *serveSteeringTransition, committed bool) {
	t.finish.Do(func() {
		if t.op != nil && !committed {
			ctx, cancel := s.contextWithShutdown(context.Background())
			defer cancel()
			store, _ := session.AsRushStore(s.store)
			if !runpkg.ParkRush(ctx, store, t.op, session.RushBlocked, "interruption did not settle safely") {
				return
			}
		}
		if t.runtime != nil {
			t.runtime.admittedActivity.Add(-1)
		}
		if t.op != nil {
			if committed {
				t.runtime.engine.ReleaseSteeringFreeze(t.owner, true)
			} else {
				t.runtime.engine.ParkSteeringFreeze(t.owner)
			}
		}
		s.responseRuns.steeringTransitions.CompareAndDelete(sid, t)
		s.publishEvent(serveEventInput{Type: serveEventSessionRuntimeChanged, SessionID: sid, Reason: "interruption_settled"})
	})
}
