package serve

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/serve/branchnotes"
	"github.com/term-llm/term-llm/internal/app/serve/notification"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

var errResponseClientMessageAlreadyCommitted = errors.New("response client message is already committed")

const maxResponseClientMessageIDLength = wire.MaxResponseClientMessageIDLength

type followUpClaimLease struct {
	once    sync.Once
	release func()
}

func (l *followUpClaimLease) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.once.Do(l.release)
}

type resolvedResponsesRequest struct {
	firstParty         bool
	req                responsesCreateRequest
	inputMessages      []core.Message
	replaceHistory     bool
	sessionID          string
	previousResponseID string
	previousDurable    bool
	freshConversation  bool
	durableRuntime     bool
	uiStream           bool
	idempotencyKey     string
	idempotencyScope   string
	requestFingerprint string
}

func validateResponseReasoningMode(provider, model, mode string, explicit bool) (normalized string, clearStale bool, err error) {
	normalized = strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		return "", false, nil
	}
	if normalized != "standard" && normalized != "pro" {
		if explicit {
			return "", false, fmt.Errorf("reasoning.mode must be standard or pro")
		}
		return "", true, nil
	}
	if !llm.SupportsReasoningMode(provider, model) {
		if explicit {
			return "", false, fmt.Errorf("reasoning.mode is not supported by provider %q model %q", provider, model)
		}
		return "", true, nil
	}
	return normalized, false, nil
}

func prepareResponseClientMessageIDs(messages []core.Message, requestID string, firstParty bool) (bool, error) {
	return wire.PrepareResponseClientMessageIDs(messages, requestID, firstParty)
}

func (s *serveServer) handleResponses(w http.ResponseWriter, r *http.Request) {
	// Linked retries with an old instance may only read a durable receipt.
	// All mutations, and all ordinary requests, keep the existing fence.
	_, linked := linkeddevices.DeviceFromRequest(r)
	replayOnly := linked && r.Method == http.MethodPost && len(r.Header.Values(responseServerInstanceHeader)) == 1 && !s.matchesResponseAdmissionInstance(r)
	if !replayOnly && !s.allowResponseAdmission(w, r) {
		return
	}
	if err := requireJSONContentType(r); err != nil {
		writeOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.responseTimeout())
	defer cancel()

	var req responsesCreateRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	reqStart := time.Now()
	s.verboseLog("→ POST /v1/responses model=%s tools=%d stream=%v body=%d bytes",
		req.Model, len(req.Tools), req.Stream, r.ContentLength)
	defer func() { s.verboseLog("← POST /v1/responses completed in %s", time.Since(reqStart)) }()

	inputMessages, replaceHistory, err := parseResponsesInput(req.Input)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, uploads.ParseErrorType(err), err.Error())
		return
	}
	if len(inputMessages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "input is required")
		return
	}
	firstParty, identifiedUserBatch, stop := s.validateResponsesAdmissionRequest(w, r, ctx, &req, inputMessages, &replaceHistory)
	if stop {
		return
	}

	if replayOnly && (!wantsLinkedToolReceipt(r, req) || !req.Stream || req.Branch || len(wire.ToolResultIDs(inputMessages)) == 0) {
		writeResponseAdmissionInstanceChanged(w)
		return
	}
	admission, stop := s.prepareResponsesSessionAdmission(w, r, ctx, req)
	if stop {
		return
	}
	ctx, stop = s.prepareLinkedToolContinuation(w, r, ctx, req, inputMessages, admission, replayOnly)
	if stop {
		return
	}
	s.authors.StampInputs(r, s.store, inputMessages)
	resolved, stop := s.resolveResponsesSession(w, r, ctx, req, inputMessages, identifiedUserBatch, admission, &replaceHistory)
	if stop {
		return
	}
	if s.validateResolvedResponsesAdmission(w, r, ctx, admission.draftID, resolved.sessionID) {
		return
	}

	ctx = session.ContextWithNotificationOrigin(ctx, s.notifications.Origin(s, r, isFirstPartyUIResponseRequest(r)))
	r = r.WithContext(ctx)
	s.handleResolvedResponses(w, r, ctx, resolvedResponsesRequest{
		firstParty:         firstParty,
		req:                req,
		inputMessages:      inputMessages,
		replaceHistory:     replaceHistory,
		sessionID:          resolved.sessionID,
		previousResponseID: resolved.previousResponseID,
		previousDurable:    resolved.previousDurable,
		freshConversation:  req.PreviousResponseID == "",
		durableRuntime:     resolved.branched,
		uiStream:           branchUsesFirstPartyUIStream(r, resolved.branched),
		idempotencyKey:     admission.runIdempotencyKey,
		idempotencyScope:   admission.draftID,
		requestFingerprint: admission.requestFingerprint,
	})
}

type responsesSessionAdmission struct {
	headerSessionID    string
	draftID            string
	runIdempotencyKey  string
	requestFingerprint string
	reservedSessionID  string
}

type resolvedResponsesSession struct {
	sessionID          string
	previousResponseID string
	previousDurable    bool
	branched           bool
}

func (s *serveServer) validateResponsesAdmissionRequest(w http.ResponseWriter, r *http.Request, ctx context.Context, req *responsesCreateRequest, inputMessages []core.Message, replaceHistory *bool) (bool, bool, bool) {
	clientMessageID := strings.TrimSpace(req.ClientMessageID)
	firstParty := isFirstPartyUIResponseRequest(r)
	if _, supported := session.AsUnsentSteeringStore(s.store); req.RecoverUnsent && (!supported || !firstParty || !req.Stream || req.Branch || strings.TrimSpace(req.PreviousResponseID) == "" || len(inputMessages) != 1 || inputMessages[0].Role != core.RoleUser) {
		writeOpenAIError(w, 400, "invalid_request_error", "recover_unsent requires one streaming Web UI message in an existing conversation")
		return false, false, true
	}
	if req.Persistent && (len(inputMessages) != 1 || inputMessages[0].Role != core.RoleUser || req.Branch || req.Reasoning != nil || strings.TrimSpace(req.ReasoningEffort) != "" || req.MultiAgent != nil || len(req.Truncation) > 0) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "persistent requires one new user message without branching, fixed reasoning, multi-agent or truncation options")
		return false, false, true
	}
	if r.Header.Get(requestPushSubscriptionHeader) != "" && (!firstParty || !req.Stream) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "completion notification target is only valid for first-party streaming responses")
		return false, false, true
	}
	if req.UIContext != nil {
		c := req.UIContext
		if !firstParty || len(c.AssetVersion) > 64 || len(c.Generation) > 64 || len(c.Loaded) > 64 || c.Width < 0 || c.Width > 20000 || c.Height < 0 || c.Height > 20000 {
			writeOpenAIError(w, 400, "invalid_request_error", "invalid UI context")
			return false, false, true
		}
		for _, id := range c.Loaded {
			if len(id) > 64 {
				writeOpenAIError(w, 400, "invalid_request_error", "invalid UI context")
				return false, false, true
			}
		}
	}
	req.Agent = strings.TrimSpace(req.Agent)
	if req.Agent != "" && !firstParty {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "agent is available only to the Web UI")
		return false, false, true
	}
	if req.Agent != "" && !agents.IsSafeLookupName(req.Agent) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid agent name")
		return false, false, true
	}
	if req.Agent != "" && !s.agentAvailable(req.Agent) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "agent is not available")
		return false, false, true
	}
	if req.NoProject && strings.TrimSpace(req.ProjectID) != "" {
		writeProjectError(w, http.StatusBadRequest, "invalid_project_selection", "no_project and project_id are mutually exclusive")
		return false, false, true
	}
	if req.NoProject && !firstParty {
		writeProjectError(w, http.StatusBadRequest, "invalid_project_selection", "no_project is available only to the Web UI")
		return false, false, true
	}
	if req.NoProject && !s.projectsEnabled {
		writeProjectError(w, http.StatusBadRequest, "projects_disabled", "no_project is not accepted while project mode is disabled")
		return false, false, true
	}
	if req.UseDefaultWorkspace && s.projectsEnabled {
		bootstrapUsable := false
		if firstParty && strings.TrimSpace(s.bootstrapProjectID) != "" {
			if projects, ok := s.projectStore(); ok {
				if bootstrap, getErr := projects.GetProject(ctx, s.bootstrapProjectID); getErr == nil && bootstrap != nil && !bootstrap.Archived() {
					bootstrapUsable = projectStatus(*bootstrap).Available
				}
			}
		}
		if bootstrapUsable {
			req.ProjectID = s.bootstrapProjectID
			req.UseDefaultWorkspace = false
			log.Printf("[serve] deprecated use_default_workspace translated to bootstrap project; refresh Web UI assets")
		} else {
			writeProjectError(w, http.StatusConflict, "refresh_required", "the server's project support changed; refresh to continue")
			return false, false, true
		}
	}
	if firstParty && clientMessageID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "client_message_id is required for first-party requests")
		return false, false, true
	}
	if len(clientMessageID) > maxResponseClientMessageIDLength {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "client_message_id is too long")
		return false, false, true
	}
	identifiedUserBatch, err := prepareResponseClientMessageIDs(inputMessages, clientMessageID, firstParty)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return false, false, true
	}
	if identifiedUserBatch && req.PreviousResponseID != "" {
		*replaceHistory = false
	}
	if req.Branch && strings.TrimSpace(req.PreviousResponseID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "branch requires previous_response_id")
		return false, false, true
	}
	if req.BranchContext != nil && !req.Branch {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "branch_context requires branch=true")
		return false, false, true
	}
	return firstParty, identifiedUserBatch, false
}

func (s *serveServer) prepareResponsesSessionAdmission(w http.ResponseWriter, r *http.Request, ctx context.Context, req responsesCreateRequest) (responsesSessionAdmission, bool) {
	// External /v1/responses callers follow OpenAI-style chaining:
	// previous_response_id continues a conversation; no previous response means a
	// fresh conversation, even if a session_id header is reused for persistence.
	headerSessionID := resolveRequestSessionID(r)
	if err := s.validateRequestSessionID(ctx, headerSessionID); err != nil {
		status, errorType, message := sessionIDErrorResponse(err)
		writeOpenAIError(w, status, errorType, message)
		return responsesSessionAdmission{}, true
	}
	// A delegated transcript is readable, not writable. A disabled composer only
	// communicates that intent; once a child is an ordinary selectable session,
	// every generic session action becomes reachable through this API, so the
	// fence has to live here. Corrections use the ordinary session steering and
	// response cancellation endpoints rather than starting a rival response.
	//
	// Checked again below on the resolved session ID: this early rejection keeps
	// an explicit header from reaching any of the branch/resume machinery.
	if delegated, delegatedErr := s.sessionIsDelegatedRun(ctx, headerSessionID); delegatedErr != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to look up session")
		return responsesSessionAdmission{}, true
	} else if delegated {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", delegatedSessionWriteMessage)
		return responsesSessionAdmission{}, true
	}
	draftID := strings.TrimSpace(r.Header.Get(requestDraftIDHeader))
	if draftID != "" && (!isFirstPartyUIResponseRequest(r) || headerSessionID != "" || req.PreviousResponseID != "" || !validResponseDraftID(draftID)) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "draft id is only valid for a first-party new conversation")
		return responsesSessionAdmission{}, true
	}
	runIdempotencyKey := responseRunIdempotencyKey(r, req)
	requestFingerprint := ""
	if req.Stream && (runIdempotencyKey != "" || wantsLinkedToolReceipt(r, req)) {
		var fingerprintErr error
		requestFingerprint, fingerprintErr = responseRequestFingerprint(req)
		requestFingerprint = notification.RequestFingerprint(r, requestFingerprint)
		if fingerprintErr != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to fingerprint response request")
			return responsesSessionAdmission{}, true
		}
	}
	reservedSessionID := ""
	if draftID != "" && req.Stream && runIdempotencyKey != "" {
		var reserveErr error
		reservedSessionID, reserveErr = s.ensureResponseRuns().reserveSessionForIdempotency(draftID, runIdempotencyKey, requestFingerprint)
		if errors.Is(reserveErr, errResponseRunKeyConflict) {
			writeOpenAIError(w, http.StatusConflict, "conflict_error", reserveErr.Error())
			return responsesSessionAdmission{}, true
		}
		if reserveErr != nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", reserveErr.Error())
			return responsesSessionAdmission{}, true
		}
		if run, found, replayErr := s.ensureResponseRuns().getByIdempotencyClaim(draftID, runIdempotencyKey, requestFingerprint); replayErr != nil {
			writeOpenAIError(w, http.StatusConflict, "conflict_error", replayErr.Error())
			return responsesSessionAdmission{}, true
		} else if found {
			w.Header().Set("x-session-id", run.sessionID)
			w.Header().Set("x-response-id", run.id)
			s.setReplaySessionNumberHeader(ctx, w, run.sessionID)
			s.streamResponseRunEvents(ctx, w, run, 0)
			return responsesSessionAdmission{}, true
		}
	}
	return responsesSessionAdmission{
		headerSessionID:    headerSessionID,
		draftID:            draftID,
		runIdempotencyKey:  runIdempotencyKey,
		requestFingerprint: requestFingerprint,
		reservedSessionID:  reservedSessionID,
	}, false
}

func (s *serveServer) resolveResponsesSession(w http.ResponseWriter, r *http.Request, ctx context.Context, req responsesCreateRequest, inputMessages []core.Message, identifiedUserBatch bool, admission responsesSessionAdmission, replaceHistory *bool) (resolvedResponsesSession, bool) {
	sessionID := ""
	previousDurable := false
	resolvedPreviousResponseID := req.PreviousResponseID
	branched := false
	if req.PreviousResponseID != "" {
		if req.Branch {
			idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
			if idempotencyKey == "" {
				idempotencyKey = responseIdempotencyKeyFromRequest(r)
			}
			durable, status, msg := s.resolveDurableBranch(ctx, req.PreviousResponseID, admission.headerSessionID, inputMessages, identifiedUserBatch, req.ExpectedRev, idempotencyKey, req.BranchContext)
			if status != 0 {
				errType := "invalid_request_error"
				if status == http.StatusConflict {
					errType = "conflict_error"
				} else if status >= http.StatusInternalServerError {
					errType = "server_error"
				}
				writeOpenAIError(w, status, errType, msg)
				return resolvedResponsesSession{}, true
			}
			sessionID = durable.sessionID
			resolvedPreviousResponseID = durable.latestID
			previousDurable = true
			branched = true
			w.Header().Set("x-session-id", sessionID)
			if durable.latestID != durableResponseMessagePrefix+"0" {
				w.Header().Set("x-branch-anchor-id", durable.latestID)
			}
		} else if durable, status, msg := s.resolveDurablePreviousResponseID(ctx, req.PreviousResponseID, admission.headerSessionID, inputMessages, identifiedUserBatch); status != 0 {
			errType := "invalid_request_error"
			if status == http.StatusConflict {
				errType = "conflict_error"
			}
			writeOpenAIError(w, status, errType, msg)
			return resolvedResponsesSession{}, true
		} else if durable.sessionID != "" {
			sessionID = durable.sessionID
			previousDurable = true
		} else {
			sid, ok := s.responseToSession.Load(req.PreviousResponseID)
			if !ok {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error",
					fmt.Sprintf("previous_response_id %q not found (session may have expired)", req.PreviousResponseID))
				return resolvedResponsesSession{}, true
			}
			sidStr, isStr := sid.(string)
			if !isStr || sidStr == "" {
				writeOpenAIError(w, http.StatusInternalServerError, "server_error", "corrupted session mapping")
				return resolvedResponsesSession{}, true
			}
			if admission.headerSessionID != "" && admission.headerSessionID != sidStr {
				writeOpenAIError(w, http.StatusConflict, "conflict_error",
					fmt.Sprintf("session_id %q conflicts with previous_response_id session %q", admission.headerSessionID, sidStr))
				return resolvedResponsesSession{}, true
			}
			sessionID = sidStr
		}
	}
	if sessionID == "" {
		sessionID = admission.headerSessionID
		if sessionID == "" {
			sessionID = admission.reservedSessionID
		}
		if sessionID == "" {
			sessionID = session.NewID()
		}
		w.Header().Set("x-session-id", sessionID)
		// External Responses semantics: the input replaces this ID's conversation.
		*replaceHistory = !branchnotes.AwaitsFirstTurn(ctx, s.store, sessionID)
	}
	return resolvedResponsesSession{
		sessionID:          sessionID,
		previousResponseID: resolvedPreviousResponseID,
		previousDurable:    previousDurable,
		branched:           branched,
	}, false
}

func (s *serveServer) handleResponseRuntimeError(w http.ResponseWriter, r *http.Request, ctx context.Context, req responsesCreateRequest, sessionID, previousResponseID string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errServeSessionBusy) {
		// No UI send has been admitted yet. Return a definitive rejection so
		// the browser restores the composer instead of retrying a headerless
		// synthetic failure stream as an unknown-outcome send.
		if req.Stream && !isFirstPartyUIResponseRequest(r) {
			model := strings.TrimSpace(req.Model)
			if model == "" {
				if existing, ok := s.sessionMgr.Get(sessionID); ok && existing != nil {
					model = existing.defaultModel
				}
			}
			s.streamFailedResponseRun(ctx, w, sessionID, previousResponseID, model, "conflict_error", err.Error())
			return true
		}
		writeOpenAIError(w, http.StatusConflict, "conflict_error", err.Error())
		return true
	}
	if errors.Is(err, errServeSessionPersistence) {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
		return true
	}
	writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
	return true
}

func (s *serveServer) validateRuntimePreviousResponse(w http.ResponseWriter, ctx context.Context, sessionID, previousResponseID string, previousDurable bool, runtime *serveRuntime, stateful bool, inputMessages []core.Message) bool {
	if previousResponseID == "" {
		return true
	}
	if !previousDurable {
		lastResponseID := runtime.getLastResponseID()
		if lastResponseID == "" {
			if latest, ok := s.sessionToResponse.Load(sessionID); ok {
				if value, ok := latest.(string); ok {
					lastResponseID = strings.TrimSpace(value)
				}
			}
		}
		if lastResponseID != "" && previousResponseID != lastResponseID {
			writeOpenAIError(w, http.StatusConflict, "conflict_error", fmt.Sprintf("previous_response_id %q is stale; latest is %q", previousResponseID, lastResponseID))
			if !stateful {
				s.unregisterResponseIDs(runtime)
				runtime.Close()
			}
			return false
		}
	}
	s.populateResponsesToolResultNames(ctx, sessionID, runtime, inputMessages)
	return true
}

func (s *serveServer) prepareResolvedResponseAdmission(w http.ResponseWriter, r *http.Request, ctx context.Context, rr resolvedResponsesRequest, inputMessages []core.Message, sessionID, idempotencyScope, idempotencyKey string) (_ serveWorkspaceBinding, _ func(), stop bool) {
	if isFirstPartyUIResponseRequest(r) && len(wire.ResponseClientMessageIDs(inputMessages)) == 0 {
		assignFinalResponseClientMessageID(inputMessages, rr.req.ClientMessageID)
	}
	release, err := s.claimResponsePreparation(ctx, rr, sessionID, idempotencyScope, idempotencyKey)
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", err.Error())
		return serveWorkspaceBinding{}, func() {}, true
	}
	defer func() {
		if stop {
			release()
		}
	}()
	_, paired := linkeddevices.DeviceFromRequest(r)
	binding, err := s.resolveWorkspace(ctx, serveWorkspaceRequest{
		SessionID: sessionID, ProjectID: rr.req.ProjectID, WorktreeDir: rr.req.WorktreeDir,
		ConstrainWorktree: paired, FirstPartyUI: isFirstPartyUIResponseRequest(r), FreshConversation: rr.freshConversation, AllowNoProject: rr.req.NoProject,
	})
	if err != nil {
		writeWorkspaceError(w, err)
		return serveWorkspaceBinding{}, func() {}, true
	}
	if rr.req.Stream && idempotencyKey != "" {
		run, found, replayErr := s.ensureResponseRuns().getByIdempotencyClaim(idempotencyScope, idempotencyKey, rr.requestFingerprint)
		if errors.Is(replayErr, errResponseRunKeyConflict) {
			writeOpenAIError(w, http.StatusConflict, "conflict_error", replayErr.Error())
			return serveWorkspaceBinding{}, func() {}, true
		}
		if found {
			if paired && run.linkedDeviceID != linkedRuntimePrincipal(ctx).DeviceID {
				writeLinkedToolHandoffNotFound(w)
				return serveWorkspaceBinding{}, func() {}, true
			}
			w.Header().Set("x-session-id", run.sessionID)
			w.Header().Set("x-response-id", run.id)
			s.setReplaySessionNumberHeader(ctx, w, run.sessionID)
			release()
			s.streamResponseRunEvents(ctx, w, run, 0)
			return serveWorkspaceBinding{}, func() {}, true
		}
	}
	if rr.previousDurable && !rr.req.Branch {
		if status, message := s.checkDurableCursor(ctx, sessionID, rr.previousResponseID); status != 0 {
			kind := "invalid_request_error"
			if status == http.StatusConflict {
				kind = "conflict_error"
			}
			writeOpenAIError(w, status, kind, message)
			return serveWorkspaceBinding{}, func() {}, true
		}
	}
	// Read-only idempotent replays above do not prepare or execute a runtime.
	if err := s.checkLinkedSessionMCP(ctx, sessionID); err != nil {
		writeOpenAIError(w, http.StatusForbidden, "permission_error", err.Error())
		return serveWorkspaceBinding{}, func() {}, true
	}
	if s.commitFeature().ActiveForSession(ctx, sessionID) {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", "a commit workflow is active for this session or checkout")
		return serveWorkspaceBinding{}, func() {}, true
	}
	return binding, release, false
}

func assignFinalResponseClientMessageID(messages []core.Message, clientMessageID string) {
	clientMessageID = strings.TrimSpace(clientMessageID)
	if clientMessageID == "" {
		return
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == core.RoleUser {
			messages[i].ClientMessageID = clientMessageID
			return
		}
	}
}

func (s *serveServer) handleResolvedResponses(w http.ResponseWriter, r *http.Request, ctx context.Context, rr resolvedResponsesRequest) {
	req := rr.req
	inputMessages := rr.inputMessages
	replaceHistory := rr.replaceHistory
	sessionID := rr.sessionID
	previousResponseID := rr.previousResponseID
	previousDurable := rr.previousDurable
	freshConversation := rr.freshConversation
	idempotencyKey := strings.TrimSpace(rr.idempotencyKey)
	idempotencyScope := strings.TrimSpace(rr.idempotencyScope)
	if idempotencyScope == "" {
		idempotencyScope = sessionID
	}
	workspaceBinding, releaseAdmission, stop := s.prepareResolvedResponseAdmission(w, r, ctx, rr, inputMessages, sessionID, idempotencyScope, idempotencyKey)
	if stop {
		return
	}
	defer releaseAdmission()
	// Chained requests are locked to the persisted provider/model/
	// reasoning_effort unless the client explicitly asks for a mid-conversation
	// model swap. External bare session_id requests start a fresh conversation,
	// even when reusing an existing session ID, so fresh conversations may choose
	// new runtime settings and syncPersistedSessionRuntime will update the row.
	// First-party UI append requests are stateful appends.
	runtimePlan := s.prepareResponseRuntimePlan(ctx, &req, sessionID, freshConversation)
	if runtimePlan.effortOnlyChange {
		ctx = withResponseEffortChange(ctx, sessionID, req.ReasoningEffort)
		r = r.WithContext(ctx)
	}
	defaultProvider, requestedRuntime := runtimePlan.defaultProvider, runtimePlan.requested
	swapPlan, reqProvider := runtimePlan.swap, runtimePlan.provider

	var runtime *serveRuntime
	var stateful bool
	var modelSwapExec *responseModelSwapExecution
	var followUpOwner *serveRuntime
	var followUpOwnerStateful bool
	var followUpClaims *followUpClaimLease

	freshProvider := reqProvider
	if freshConversation && freshProvider == "" {
		freshProvider = defaultProvider
	}
	if rr.firstParty && sessionID != "" {
		if _, supported := session.AsSessionInputRefresher(s.store); supported {
			prepared, prepareErr := s.prepareUIRuntime(ctx, serveRuntimeRequest{
				SessionID: sessionID, Provider: freshProvider, Model: req.Model, Agent: req.Agent, RefreshInputs: true, fresh: freshConversation,
			}, workspaceBinding)
			var workspaceErr *serveWorkspaceError
			if errors.As(prepareErr, &workspaceErr) {
				writeWorkspaceError(w, prepareErr)
				return
			}
			if s.handleResponseRuntimeError(w, r, ctx, req, sessionID, previousResponseID, prepareErr) {
				return
			}
			runtime, stateful = prepared, true
		}
	}
	if swapPlan.enabled {
		previousRuntime, previousStateful, getErr := s.runtimeForProviderModelRequest(ctx, sessionID, swapPlan.previousProvider, swapPlan.previousModel)
		if s.handleResponseRuntimeError(w, r, ctx, req, sessionID, previousResponseID, getErr) {
			return
		}
		if !s.validateRuntimePreviousResponse(w, ctx, sessionID, previousResponseID, previousDurable, previousRuntime, previousStateful, inputMessages) {
			return
		}
		var err error
		modelSwapExec, err = s.beginResponseModelSwap(ctx, sessionID, swapPlan, inputMessages)
		if s.handleResponseRuntimeError(w, r, ctx, req, sessionID, previousResponseID, err) {
			return
		}
		runtime = modelSwapExec.candidate
		stateful = true
		followUpOwner = modelSwapExec.previous
		followUpOwnerStateful = true
		if followUpOwner == nil {
			followUpOwner = previousRuntime
			followUpOwnerStateful = previousStateful
		}
	} else {
		var err error
		if runtime != nil {
			// Already prepared before request tool projection and model swap.
		} else if previousResponseID != "" || rr.durableRuntime {
			runtime, stateful, err = s.runtimeForProviderRequest(ctx, sessionID, reqProvider)
		} else {
			runtime, stateful, err = s.runtimeForFreshAgentProviderRequest(ctx, sessionID, freshProvider, req.Agent)
		}
		if s.handleResponseRuntimeError(w, r, ctx, req, sessionID, previousResponseID, err) {
			return
		}
		if freshConversation {
			providerForNormalization := reqProvider
			if providerForNormalization == "" {
				providerForNormalization = runtimeProviderKey(runtime)
			}
			req.Model, req.ReasoningEffort = normalizeProviderModelEffort(providerForNormalization, req.Model, req.ReasoningEffort)
		}

		if !s.validateRuntimePreviousResponse(w, ctx, sessionID, previousResponseID, previousDurable, runtime, stateful, inputMessages) {
			return
		}
		followUpOwner = runtime
		followUpOwnerStateful = stateful
	}

	effectiveProvider := strings.TrimSpace(reqProvider)
	if effectiveProvider == "" {
		effectiveProvider = runtimeProviderKey(runtime)
	}
	effectiveModel := strings.TrimSpace(req.Model)
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(runtime.defaultModel)
	}
	modeRequestedExplicitly := requestedRuntime.reasoningMode != ""
	reasoningMode := ""
	if req.Reasoning != nil {
		reasoningMode = req.Reasoning.Mode
	}
	reasoningMode, clearStaleReasoningMode, reasoningModeErr := validateResponseReasoningMode(effectiveProvider, effectiveModel, reasoningMode, modeRequestedExplicitly)
	if req.Persistent && reasoningModeErr == nil {
		reasoningModeErr = runtime.modelPolicy.CheckPersistent(runtime.modelPolicyConfig, runtime.agentName, effectiveProvider, effectiveModel)
	}
	if reasoningModeErr != nil {
		if modelSwapExec != nil {
			modelSwapExec.markRolledBack()
		}
		if !stateful {
			s.unregisterResponseIDs(runtime)
			runtime.Close()
		}
		s.handleResponseRuntimeError(w, r, ctx, req, sessionID, previousResponseID, reasoningModeErr)
		return
	}
	if req.Reasoning != nil {
		req.Reasoning.Mode = reasoningMode
	}
	if swapPlan.enabled {
		swapPlan.requestedReasoningMode = reasoningMode
		modelSwapExec.plan.requestedReasoningMode = reasoningMode
	}
	var claimErr error
	followUpClaims, claimErr = s.claimUIFollowUp(ctx, isFirstPartyUIResponseRequest(r), req.RecoverUnsent, followUpOwner, followUpOwnerStateful, sessionID, inputMessages)
	if claimErr != nil {
		if modelSwapExec != nil {
			modelSwapExec.markRolledBack()
		}
		if !stateful {
			s.unregisterResponseIDs(runtime)
			runtime.Close()
		}
		if errors.Is(claimErr, errResponseClientMessageAlreadyCommitted) {
			writeOpenAIError(w, http.StatusConflict, "client_message_already_committed", claimErr.Error())
		} else if errors.Is(claimErr, errServeSessionBusy) {
			writeOpenAIError(w, http.StatusConflict, "conflict_error", claimErr.Error())
		} else {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", claimErr.Error())
		}
		return
	}
	claimsTransferred := false
	defer func() {
		if !claimsTransferred {
			followUpClaims.Release()
		}
	}()
	if freshConversation {
		if workspaceBinding.RuntimeDir != "" || strings.TrimSpace(req.ProjectID) != "" || req.NoProject {
			// Create only an unbound persistence shell first. Runtime/model metadata is
			// updated after the selected project or explicit No project workspace is
			// applied, so a conflicting project bind cannot mutate the winner's settings.
			if err := s.ensurePersistedSessionForProjectBinding(ctx, sessionID, runtime, req.Model); err != nil {
				if modelSwapExec != nil {
					modelSwapExec.markRolledBack()
				}
				if !stateful {
					s.unregisterResponseIDs(runtime)
					runtime.Close()
				}
				writeProjectError(w, http.StatusInternalServerError, "projects_unavailable", err.Error())
				return
			}
			if err := s.bindResolvedWorkspace(ctx, sessionID, runtime, workspaceBinding); err != nil {
				if modelSwapExec != nil {
					modelSwapExec.markRolledBack()
				}
				if !stateful {
					s.unregisterResponseIDs(runtime)
					runtime.Close()
				}
				writeWorkspaceError(w, err)
				return
			}
			s.syncPersistedSessionRuntime(ctx, sessionID, runtime, req.Model, req.ReasoningEffort, reasoningMode, true, "", false)
		} else {
			s.syncPersistedSessionRuntime(ctx, sessionID, runtime, req.Model, req.ReasoningEffort, reasoningMode, true, req.WorktreeDir, req.UseDefaultWorkspace)
		}
	}

	cleanupRuntime := !stateful
	if cleanupRuntime {
		defer func() {
			if !cleanupRuntime {
				return
			}
			runtime.Close()
			s.unregisterResponseIDs(runtime)
		}()
	}

	if isFirstPartyUIResponseRequest(r) {
		s.augmentMessagesWithMentions(ctx, runtime, sessionID, req.WorktreeDir, inputMessages)
	}

	// Idempotency is currently backed by response-run event replay, so only
	// streaming stateful requests register keys. Non-streaming responses are not
	// cached/replayed here.
	runIdempotencyKey := idempotencyKey
	if !stateful {
		runIdempotencyKey = ""
	}
	peer, _ := linkeddevices.DeviceFromRequest(r)
	ctx = withServeRuntimeSetup(ctx, linkedMCPRunGuard(peer, runtime, serveRuntimeSetupFromContext(ctx)))
	r = r.WithContext(ctx)
	llmReq := s.buildResponsesLLMRequest(req, runtime, sessionID, isFirstPartyUIResponseRequest(r))
	if !freshConversation && req.Reasoning != nil {
		if clearStaleReasoningMode || ((reasoningMode == "standard" || reasoningMode == "pro") && llm.SupportsReasoningMode(effectiveProvider, effectiveModel)) {
			s.syncPersistedSessionReasoningMode(ctx, sessionID, runtime, reasoningMode)
		}
	}

	if runtime.toolMgr != nil && runtime.toolMgr.Registry != nil {
		runtime.toolMgr.Registry.SetUIBrowserContext(req.UIContext)
	}
	resetResponseIDsOnSuccess := freshConversation || swapPlan.enabled
	if req.Stream && s.store != nil {
		if num, created := runtime.ensureSessionInStore(r.Context(), sessionID, inputMessages); num > 0 {
			w.Header().Set("x-session-number", strconv.FormatInt(num, 10))
			if created {
				s.publishEvent(serveEventInput{Type: serveEventSessionCreated, SessionID: sessionID, OperationID: runIdempotencyKey})
			}
		}
	}
	if req.Stream {
		var claimsDone func()
		if followUpClaims != nil {
			claimsDone = followUpClaims.Release
			claimsTransferred = true
		}
		if rr.uiStream && stateful {
			if selected := ProcessSessionInputs().Ready(s.store, sessionID); selected != nil && runtime.selectedSessionInputs() != selected {
				if claimsDone != nil {
					claimsDone()
				}
				writeOpenAIError(w, http.StatusConflict, "conflict_error", "session runtime changed before admission")
				return
			}
		}
		ctx, runner, closeForeground := s.typedForegroundClientToolRunner(ctx, runtime, llmReq.Tools, rr.firstParty)
		defer closeForeground()
		turn := s.notifications.TurnAdmission(s, ctx, inputMessages, previousResponseID)
		inputMessages = s.attachDictationHandoverMessages(ctx, runtime, effectiveProvider, effectiveModel, idempotencyScope, sessionID, req, inputMessages, rr.firstParty && stateful)
		started := s.streamResponseRun(ctx, w, runtime, stateful, replaceHistory, inputMessages, llmReq, sessionID, startResponseRunOptions{
			idleContextPolicy:         s.responseIdleContextPolicy(ctx, r, rr, stateful, modelSwapExec, followUpClaims),
			clientToolRunner:          runner,
			previousResponseID:        previousResponseID,
			uiSession:                 rr.uiStream && stateful,
			firstParty:                rr.firstParty,
			ownerWeb:                  s.ownerWebHistory(ctx, rr.firstParty && stateful),
			recoverUnsent:             req.RecoverUnsent,
			resetResponseIDsOnSuccess: resetResponseIDsOnSuccess,
			modelSwap:                 modelSwapExec,
			idempotencyKey:            runIdempotencyKey,
			idempotencyScope:          rr.idempotencyScope,
			requestFingerprint:        rr.requestFingerprint,
			notificationTurn:          turn,
			startsActiveTurn:          turn != nil && turn.Human,
			onDone:                    claimsDone,
			onAdmissionDone:           releaseAdmission,
		})
		if !stateful && started {
			cleanupRuntime = false
		}
		return
	}

	inputMessages = s.attachDictationHandoverMessages(ctx, runtime, effectiveProvider, effectiveModel, idempotencyScope, sessionID, req, inputMessages, rr.firstParty && stateful)
	s.executeSynchronousResponse(ctx, w, runtime, stateful, replaceHistory, inputMessages, llmReq, sessionID, previousResponseID, modelSwapExec, resetResponseIDsOnSuccess, releaseAdmission)
}
func (s *serveServer) populateResponsesToolResultNames(ctx context.Context, sessionID string, runtime *serveRuntime, messages []core.Message) {
	var snapshot func() []core.Message
	if runtime != nil {
		snapshot = runtime.snapshotHistory
	}
	wire.PopulateResponsesToolResultNames(ctx, s.store, sessionID, snapshot, messages)
}

func (s *serveServer) setReplaySessionNumberHeader(ctx context.Context, w http.ResponseWriter, sessionID string) {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.Number <= 0 {
		return
	}
	w.Header().Set("x-session-number", strconv.FormatInt(sess.Number, 10))
}

func responseIdempotencyKeyFromRequest(r *http.Request) string {
	return wire.ResponseIdempotencyKey(r)
}

func validResponseDraftID(value string) bool {
	return wire.ValidResponseDraftID(value)
}

func responseRunIdempotencyKey(r *http.Request, req responsesCreateRequest) string {
	key := responseIdempotencyKeyFromRequest(r)
	if req.Branch && strings.TrimSpace(req.IdempotencyKey) != "" {
		// The branch body key scopes both child materialization and replay of
		// that child's first run. Non-branch requests retain header semantics.
		key = strings.TrimSpace(req.IdempotencyKey)
	}
	return key
}

func branchUsesFirstPartyUIStream(r *http.Request, branched bool) bool {
	return branched && isFirstPartyUIResponseRequest(r)
}

func isFirstPartyUIResponseRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.Header.Get("X-Term-LLM-UI-Version")) != ""
}

func responseServerTools(runtime *serveRuntime, requested map[string]bool, includeServerTools bool) []core.ToolSpec {
	if includeServerTools {
		return runtime.selectTools(nil)
	}
	return runtime.selectTools(requested)
}

func appendResponsePassthroughTools(serverTools []core.ToolSpec, passthroughTools []core.ToolSpec, toolMap map[string]string) []core.ToolSpec {
	return wire.AppendResponsePassthroughTools(serverTools, passthroughTools, toolMap)
}
