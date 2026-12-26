package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	durableResponseMessagePrefix = "resp_msg_"
	branchPathNoteWorkTimeout    = 2 * time.Minute
)

type branchPathNoteFlight struct {
	signature string
	done      chan struct{}
	note      *session.BranchPathNote
	status    int
	message   string
}

func detachedBranchWorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), branchPathNoteWorkTimeout)
}

type latestVisibleMessageIDStore interface {
	GetLatestVisibleMessageID(ctx context.Context, sessionID string) (int64, error)
}

func durableResponseIDForMessageID(id int64) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("%s%d", durableResponseMessagePrefix, id)
}

func parseDurableResponseMessageID(responseID string) (int64, bool) {
	trimmed := strings.TrimSpace(responseID)
	if !strings.HasPrefix(trimmed, durableResponseMessagePrefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(trimmed, durableResponseMessagePrefix), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// parseBranchDurableResponseMessageID additionally accepts resp_msg_0 as the
// branch-only representation of an empty copied transcript. Ordinary response
// continuation must keep rejecting zero because it has no durable message row.
func parseBranchDurableResponseMessageID(responseID string) (int64, bool) {
	if strings.TrimSpace(responseID) == durableResponseMessagePrefix+"0" {
		return 0, true
	}
	return parseDurableResponseMessageID(responseID)
}

func isVisibleContinuationRole(role core.Role) bool {
	return role == core.RoleUser || role == core.RoleAssistant
}

func latestVisibleMessage(messages []session.Message) (session.Message, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if isVisibleContinuationRole(messages[i].Role) && !messages[i].CompactionTail {
			return messages[i], true
		}
	}
	return session.Message{}, false
}

func latestVisibleMessageID(ctx context.Context, store session.Store, sessionID string) (int64, error) {
	if store == nil || sessionID == "" {
		return 0, nil
	}
	if getter, ok := store.(latestVisibleMessageIDStore); ok {
		return getter.GetLatestVisibleMessageID(ctx, sessionID)
	}
	msgs, err := store.GetMessages(ctx, sessionID, 0, 0)
	if err != nil {
		return 0, err
	}
	msg, ok := latestVisibleMessage(msgs)
	if !ok {
		return 0, nil
	}
	return msg.ID, nil
}

type durablePreviousResponseResolution struct {
	sessionID string
	latestID  string
}

func (s *serveServer) lockBranchSourceRuntime(sessionID string) (func(), bool) {
	if s == nil {
		return func() {}, false
	}
	if s.responseRuns != nil && s.responseRuns.activeRunID(sessionID) != "" {
		return nil, true
	}
	if s.sessionMgr == nil {
		return func() {}, false
	}
	runtime, ok := s.sessionMgr.Get(sessionID)
	if !ok || runtime == nil {
		return func() {}, false
	}
	if runtime.hasActiveActivity() || !runtime.mu.TryLock() {
		return nil, true
	}
	if runtime.hasActiveActivity() {
		runtime.mu.Unlock()
		return nil, true
	}
	return runtime.mu.Unlock, false
}

func branchContextRequestValues(requested *responsesBranchContextRequest) (string, string, int, string) {
	if requested == nil {
		return "", "", 0, ""
	}
	mode := strings.ToLower(strings.TrimSpace(requested.Mode))
	if mode == "" || mode == "none" || mode == "clean" {
		return mode, "", 0, ""
	}
	if mode != "notes" && mode != "focused" {
		return "", "", http.StatusBadRequest, "branch_context.mode must be clean, notes, or focused"
	}
	focus := strings.TrimSpace(requested.Focus)
	if len([]rune(focus)) > 2000 {
		return "", "", http.StatusBadRequest, "branch context focus is too long"
	}
	if mode == "focused" && focus == "" {
		return "", "", http.StatusBadRequest, "focused branch context requires focus instructions"
	}
	return mode, focus, 0, ""
}

func (s *serveServer) generateBranchPathNote(ctx context.Context, sourceID string, source []core.Message, mode string, config engine.PathNotesConfig) (*session.BranchPathNote, int, string) {
	return appruntime.GenerateBranchPathNote(ctx, s.store, sourceID, source, mode, config, s.pathNotesProvider, func(model string, usage core.Usage) {
		if rt := s.peekStatsRuntime(sourceID); rt != nil {
			rt.recordHelperStats("path_note", model, usage)
		}
	})
}

func (s *serveServer) pathNotesProvider(sess *session.Session) (core.Provider, error) {
	name := cmp.Or(strings.TrimSpace(sess.ProviderKey), strings.TrimSpace(sess.Provider))
	if s.pathNotesProviderFactory != nil {
		return s.pathNotesProviderFactory(name, sess.Model)
	}
	if s.cfgRef != nil {
		return llm.NewProviderByName(s.cfgRef, name, sess.Model)
	}
	if s.sessionMgr != nil {
		if rt, ok := s.sessionMgr.Get(sess.ID); ok && rt != nil {
			return rt.provider, nil
		}
	}
	return nil, nil
}

func (s *serveServer) prepareBranchPathNote(ctx context.Context, sourceSessionID string, anchorMessageID int64, requested *responsesBranchContextRequest) (*session.BranchPathNote, int, string) {
	mode, focus, status, message := branchContextRequestValues(requested)
	if status != 0 || mode == "" || mode == "none" || mode == "clean" {
		return nil, status, message
	}
	messages, err := s.store.GetMessages(ctx, sourceSessionID, 0, 0)
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to load branch context"
	}
	source, err := session.MessagesAfterBranchAnchor(messages, anchorMessageID)
	if err != nil {
		return nil, http.StatusBadRequest, "branch source or anchor was not found"
	}
	return s.generateBranchPathNote(ctx, sourceSessionID, source, mode, engine.PathNotesConfig{Focus: focus})
}

func (s *serveServer) prepareBranchPathNoteOnce(ctx context.Context, sourceSessionID string, anchorMessageID int64, idempotencyKey string, requested *responsesBranchContextRequest) (*session.BranchPathNote, int, string, context.Context, func()) {
	mode, focus, status, message := branchContextRequestValues(requested)
	if status != 0 {
		return nil, status, message, ctx, func() {}
	}
	if mode == "" || mode == "none" || mode == "clean" {
		return nil, 0, "", ctx, func() {}
	}

	key := strings.TrimSpace(sourceSessionID) + "\x00" + strings.TrimSpace(idempotencyKey)
	signature := fmt.Sprintf("%d\x00%s\x00%s", anchorMessageID, mode, focus)
	candidate := &branchPathNoteFlight{signature: signature, done: make(chan struct{})}
	actual, loaded := s.branchPathNoteFlights.LoadOrStore(key, candidate)
	flight := actual.(*branchPathNoteFlight)
	if loaded {
		if flight.signature != signature {
			return nil, http.StatusConflict, "idempotency key was already used for different branch context", ctx, func() {}
		}
		select {
		case <-flight.done:
			return flight.note, flight.status, flight.message, ctx, func() {}
		case <-ctx.Done():
			return nil, http.StatusRequestTimeout, "branch context generation was cancelled", ctx, func() {}
		}
	}

	workCtx, cancel := detachedBranchWorkContext(ctx)
	release := func() {
		s.branchPathNoteFlights.CompareAndDelete(key, flight)
		cancel()
	}
	flight.note, flight.status, flight.message = s.prepareBranchPathNote(workCtx, sourceSessionID, anchorMessageID, requested)
	close(flight.done)
	return flight.note, flight.status, flight.message, workCtx, release
}

func (s *serveServer) resolveDurableBranch(ctx context.Context, previousResponseID, headerSessionID string, inputMessages []core.Message, allowIdentifiedUserBatch bool, expectedRev *int64, idempotencyKey string, branchContext *responsesBranchContextRequest) (durablePreviousResponseResolution, int, string) {
	msgID, ok := parseBranchDurableResponseMessageID(previousResponseID)
	if !ok {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, "branch requires a durable previous_response_id"
	}
	if s.store == nil {
		return durablePreviousResponseResolution{}, http.StatusConflict, "conversation branching is unavailable"
	}
	if err := wire.ValidateDurableContinuationInput(inputMessages, allowIdentifiedUserBatch); err != nil {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, err.Error()
	}

	sourceSessionID := strings.TrimSpace(headerSessionID)
	if msgID > 0 {
		msg, err := getMessageByID(ctx, s.store, msgID)
		if err != nil || msg.ID == 0 {
			return durablePreviousResponseResolution{}, http.StatusBadRequest, fmt.Sprintf("previous_response_id %q not found", previousResponseID)
		}
		if !isVisibleContinuationRole(msg.Role) {
			return durablePreviousResponseResolution{}, http.StatusBadRequest, "previous_response_id must refer to a user or assistant message"
		}
		if sourceSessionID != "" && sourceSessionID != msg.SessionID {
			return durablePreviousResponseResolution{}, http.StatusConflict, fmt.Sprintf("session_id %q conflicts with previous_response_id session %q", sourceSessionID, msg.SessionID)
		}
		sourceSessionID = msg.SessionID
	} else if sourceSessionID == "" {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, "empty-transcript branch requires session_id"
	}

	idempotencyKey = strings.TrimSpace(idempotencyKey)
	contextMode := ""
	if branchContext != nil {
		contextMode = strings.ToLower(strings.TrimSpace(branchContext.Mode))
	}
	if contextMode != "" && contextMode != "none" && contextMode != "clean" {
		if expectedRev == nil {
			return durablePreviousResponseResolution{}, http.StatusBadRequest, "branch context requires expected_rev"
		}
		if idempotencyKey == "" {
			return durablePreviousResponseResolution{}, http.StatusBadRequest, "branch context requires an idempotency key"
		}
	}
	if replayStore, ok := s.store.(session.ConversationBranchReplayStore); ok && idempotencyKey != "" {
		if replay, found, err := replayStore.GetBranchByIdempotencyKey(ctx, sourceSessionID, idempotencyKey); errors.Is(err, session.ErrBranchingUnsupported) {
			return durablePreviousResponseResolution{}, http.StatusConflict, "conversation branching is unavailable"
		} else if err != nil {
			return durablePreviousResponseResolution{}, http.StatusInternalServerError, "failed to resolve conversation branch"
		} else if found && replay.Session != nil {
			if replay.ForkAfterMessageID != msgID {
				return durablePreviousResponseResolution{}, http.StatusConflict, "idempotency key was already used for a different branch point"
			}
			latestID := durableResponseIDForMessageID(replay.AnchorMessageID)
			if replay.AnchorMessageID == 0 {
				latestID = durableResponseMessagePrefix + "0"
			}
			return durablePreviousResponseResolution{sessionID: replay.Session.ID, latestID: latestID}, 0, ""
		}
	}

	var expectedState *session.TranscriptMutationState
	if expectedRev == nil {
		mutationStore, ok := s.store.(session.TranscriptUndoRedoStore)
		if !ok {
			return durablePreviousResponseResolution{}, http.StatusConflict, "revision-safe conversation branching is unavailable"
		}
		state, err := mutationStore.TranscriptMutationState(ctx, sourceSessionID)
		if err != nil {
			return durablePreviousResponseResolution{}, http.StatusInternalServerError, "failed to inspect conversation revision"
		}
		expectedState = &state
	}

	// Check source activity before spending a helper call, then lock again before
	// committing because work may have started while notes were generated.
	unlockSource, busy := s.lockBranchSourceRuntime(sourceSessionID)
	if busy {
		return durablePreviousResponseResolution{}, http.StatusConflict, "cannot branch while source work is active"
	}
	unlockSource()

	pathNote, status, message, operationCtx, releasePathNote := s.prepareBranchPathNoteOnce(ctx, sourceSessionID, msgID, idempotencyKey, branchContext)
	defer releasePathNote()
	if status != 0 {
		return durablePreviousResponseResolution{}, status, message
	}

	unlockSource, busy = s.lockBranchSourceRuntime(sourceSessionID)
	if busy {
		return durablePreviousResponseResolution{}, http.StatusConflict, "cannot branch while source work is active"
	}
	defer unlockSource()

	branchStore, ok := s.store.(session.ConversationBranchStore)
	if !ok {
		return durablePreviousResponseResolution{}, http.StatusConflict, "conversation branching is unavailable"
	}
	result, err := branchStore.CreateBranch(operationCtx, sourceSessionID, session.CreateBranchOptions{
		CreatedBy:       identityID(ctx),
		AnchorMessageID: msgID,
		ExpectedState:   expectedState,
		ExpectedRev:     expectedRev,
		IdempotencyKey:  strings.TrimSpace(idempotencyKey),
		PathNote:        pathNote,
	})
	switch {
	case errors.Is(err, session.ErrBranchConflict):
		return durablePreviousResponseResolution{}, http.StatusConflict, "conversation changed in another client; refresh and try again"
	case errors.Is(err, session.ErrBranchIdempotencyConflict):
		return durablePreviousResponseResolution{}, http.StatusConflict, "idempotency key was already used for a different branch point"
	case errors.Is(err, session.ErrBranchingUnsupported):
		return durablePreviousResponseResolution{}, http.StatusConflict, "conversation branching is unavailable"
	case errors.Is(err, session.ErrNotFound):
		return durablePreviousResponseResolution{}, http.StatusBadRequest, "branch source or anchor was not found"
	case err != nil:
		return durablePreviousResponseResolution{}, http.StatusInternalServerError, "failed to create conversation branch"
	case result.Session == nil || strings.TrimSpace(result.Session.ID) == "":
		return durablePreviousResponseResolution{}, http.StatusInternalServerError, "failed to create conversation branch"
	}
	latestID := durableResponseIDForMessageID(result.AnchorMessageID)
	if result.AnchorMessageID == 0 {
		latestID = durableResponseMessagePrefix + "0"
	}
	return durablePreviousResponseResolution{
		sessionID: result.Session.ID,
		latestID:  latestID,
	}, 0, ""
}

func (s *serveServer) resolveDurablePreviousResponseID(ctx context.Context, previousResponseID, headerSessionID string, inputMessages []core.Message, allowIdentifiedUserBatch bool) (durablePreviousResponseResolution, int, string) {
	msgID, ok := parseDurableResponseMessageID(previousResponseID)
	if !ok {
		return durablePreviousResponseResolution{}, 0, ""
	}
	if s.store == nil {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, fmt.Sprintf("previous_response_id %q not found (session history is unavailable)", previousResponseID)
	}
	if err := wire.ValidateDurableContinuationInput(inputMessages, allowIdentifiedUserBatch); err != nil {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, err.Error()
	}

	msg, err := getMessageByID(ctx, s.store, msgID)
	if err != nil || msg.ID == 0 {
		if _, ok := s.responseToSession.Load(previousResponseID); ok {
			return durablePreviousResponseResolution{}, 0, ""
		}
		return durablePreviousResponseResolution{}, http.StatusBadRequest, fmt.Sprintf("previous_response_id %q not found", previousResponseID)
	}
	if !isVisibleContinuationRole(msg.Role) {
		return durablePreviousResponseResolution{}, http.StatusBadRequest, "previous_response_id must refer to a user or assistant message"
	}
	if headerSessionID != "" && headerSessionID != msg.SessionID {
		return durablePreviousResponseResolution{}, http.StatusConflict, fmt.Sprintf("session_id %q conflicts with previous_response_id session %q", headerSessionID, msg.SessionID)
	}
	return durablePreviousResponseResolution{sessionID: msg.SessionID, latestID: durableResponseIDForMessageID(msg.ID)}, 0, ""
}

// Check freshness only after checking for an exact replay. The original
// request itself advances the durable cursor, even before its first token.
func (s *serveServer) checkDurableCursor(ctx context.Context, sessionID, previousResponseID string) (int, string) {
	msgID, ok := parseDurableResponseMessageID(previousResponseID)
	if !ok {
		// Only message-backed continuations use the durable transcript cursor.
		return 0, ""
	}
	latestMsgID, err := latestVisibleMessageID(ctx, s.store, sessionID)
	if err != nil {
		return http.StatusBadRequest, fmt.Sprintf("previous_response_id %q not found", previousResponseID)
	}
	if latestMsgID == 0 || latestMsgID != msgID {
		latestID := durableResponseIDForMessageID(latestMsgID)
		if latestID == "" {
			latestID = "unknown"
		}
		return http.StatusConflict, fmt.Sprintf("previous_response_id %q is stale; latest is %q", previousResponseID, latestID)
	}
	return 0, ""
}

func getMessageByID(ctx context.Context, store session.Store, msgID int64) (session.Message, error) {
	msg, err := store.GetMessageByID(ctx, msgID)
	if msg != nil {
		return *msg, err
	}
	return session.Message{}, err
}

func (s *serveServer) latestDurableResponseIDForSession(ctx context.Context, sessionID string) string {
	if s == nil || s.store == nil || sessionID == "" {
		return ""
	}
	msgID, err := latestVisibleMessageID(ctx, s.store, sessionID)
	if err != nil {
		return ""
	}
	return durableResponseIDForMessageID(msgID)
}

func (s *serveServer) latestDurableResponseIDForSessionBestEffort(ctx context.Context, sessionID string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), durableResponseLookupLimit)
	defer cancel()
	return s.latestDurableResponseIDForSession(lookupCtx, sessionID)
}
