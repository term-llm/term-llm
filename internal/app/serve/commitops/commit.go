package commitops

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/commitworkflow"
	"github.com/term-llm/term-llm/internal/gitcommit"
	"github.com/term-llm/term-llm/internal/restart"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/worktree"
)

// Host supplies the runtime observations needed by commit workflows.
// No runtime lock or runtime object crosses this boundary.
type Host interface {
	Store() session.Store
	ResolveCheckout(context.Context, session.Session) (runtimeDir, repoRoot string, err error)
	ActiveResponseBlocker(sessionID, checkout string) string
	ActiveSkillSessions() []string
	ChildRunner(context.Context, string) (runpkg.ChildRunner, error)
	MessageAgent() string
	RecoveryTestCommand(root string) []string
	AdmitWork(http.ResponseWriter, *http.Request) (context.Context, func(), bool)
}

// Component owns commit workflow runs, persisted operations and their shutdown.
type Component struct {
	host               Host
	coordinator        gitcommit.MutationCoordinator
	commitMu           sync.Mutex
	commitRuns         map[string]*serveCommitRun
	commitOperations   map[string]*serveCommitOperation
	commitOperationsWG sync.WaitGroup
	commitRunsWG       sync.WaitGroup
	commitStopping     bool
}

// New constructs a commit workflow component using the host checkout coordinator.
func New(host Host, coordinator gitcommit.MutationCoordinator) *Component {
	return &Component{host: host, coordinator: coordinator}
}

const commitOperationProviderKey = "term-llm.commit-operations.v1"

var ErrCheckoutBusy = errors.New("the checkout is busy with another response or Git operation")

type serveCommitRun struct {
	mu             sync.Mutex
	ID             string                        `json:"run_id"`
	SessionID      string                        `json:"session_id"`
	Kind           string                        `json:"kind"`
	Status         string                        `json:"status"`
	AgentName      string                        `json:"agent_name,omitempty"`
	AgentSource    string                        `json:"agent_source,omitempty"`
	ChildSessionID string                        `json:"child_session_id,omitempty"`
	Proposal       *commitworkflow.ScopeProposal `json:"proposal,omitempty"`
	Message        string                        `json:"message,omitempty"`
	Provider       string                        `json:"provider,omitempty"`
	Model          string                        `json:"model,omitempty"`
	Error          string                        `json:"error,omitempty"`
	StartedAt      time.Time                     `json:"started_at"`
	CompletedAt    time.Time                     `json:"completed_at,omitempty"`
	checkoutRoot   string
	cancel         context.CancelFunc
	events         []any
}

func (r *serveCommitRun) snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string]any{"run_id": r.ID, "session_id": r.SessionID, "kind": r.Kind, "status": r.Status, "agent_name": r.AgentName, "agent_source": r.AgentSource, "child_session_id": r.ChildSessionID, "proposal": r.Proposal, "message": r.Message, "provider": r.Provider, "model": r.Model, "error": r.Error, "started_at": r.StartedAt, "completed_at": r.CompletedAt}
}

type serveCommitOperation struct {
	cancelPrepare    context.CancelFunc
	RecoveryAction   string                   `json:"recovery_action,omitempty"`
	RecoveryProgress string                   `json:"recovery_progress,omitempty"`
	SupersededBy     string                   `json:"superseded_by,omitempty"`
	Kind             string                   `json:"kind,omitempty"`
	PublishResult    *gitcommit.PublishResult `json:"publish_result,omitempty"`
	ID               string                   `json:"operation_id"`
	SessionID        string                   `json:"session_id"`
	IdempotencyKey   string                   `json:"idempotency_key"`
	RequestHash      string                   `json:"request_hash"`
	Status           string                   `json:"status"`
	Expected         gitcommit.Fingerprint    `json:"expected_fingerprint"`
	Message          string                   `json:"message,omitempty"`
	Result           *gitcommit.CommitResult  `json:"result,omitempty"`
	Error            string                   `json:"error,omitempty"`
	ErrorKind        gitcommit.ErrorKind      `json:"error_kind,omitempty"`
	CreatedAt        time.Time                `json:"created_at"`
	UpdatedAt        time.Time                `json:"updated_at"`
	checkoutRoot     string
}

type commitStageBody struct {
	Mode                gitcommit.StageMode   `json:"mode"`
	Paths               []string              `json:"paths"`
	ExpectedStatusToken string                `json:"expected_status_token"`
	ExpectedFingerprint gitcommit.Fingerprint `json:"expected_fingerprint"`
}
type commitRunBody struct {
	Kind                string                `json:"kind"`
	Intent              string                `json:"intent"`
	ScopeSummary        string                `json:"scope_summary"`
	ExpectedStatusToken string                `json:"expected_status_token"`
	ExpectedFingerprint gitcommit.Fingerprint `json:"expected_fingerprint"`
}
type commitOperationBody struct {
	Recovery            *recoveryRequest          `json:"recovery,omitempty"`
	Kind                string                    `json:"kind,omitempty"`
	Publish             *gitcommit.PublishRequest `json:"publish,omitempty"`
	Message             string                    `json:"message"`
	ExpectedFingerprint gitcommit.Fingerprint     `json:"expected_fingerprint"`
}

func (s *Component) SessionCheckout(ctx context.Context, sessionID string) (*session.Session, string, error) {
	if s.host.Store() == nil {
		return nil, "", session.ErrNotFound
	}
	sess, err := s.host.Store().Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, "", session.ErrNotFound
	}
	dir := ""
	if strings.TrimSpace(sess.ProjectID) != "" {
		runtimeDir, repoRoot, resolveErr := s.host.ResolveCheckout(ctx, *sess)
		if resolveErr != nil {
			return nil, "", resolveErr
		}
		dir = strings.TrimSpace(runtimeDir)
		if dir == "" {
			dir = strings.TrimSpace(repoRoot)
		}
	} else if strings.TrimSpace(sess.WorktreeDir) != "" {
		dir = strings.TrimSpace(sess.WorktreeDir)
	} else {
		dir = strings.TrimSpace(sess.CWD)
	}
	if dir == "" {
		return nil, "", errors.New("session has no active checkout")
	}
	return sess, dir, nil
}

func (s *Component) commitRepository(ctx context.Context, sessionID string) (*session.Session, *gitcommit.Repository, error) {
	sess, dir, err := s.SessionCheckout(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	repo, err := gitcommit.OpenWithCoordinator(ctx, dir, s.coordinator)
	return sess, repo, err
}

type serveCommitBlocker struct {
	sessionID string
	activity  string
}

func (b *serveCommitBlocker) message(ctx context.Context, s Host, sessionID string) string {
	if b.sessionID == sessionID {
		return "this session has " + b.activity + "; wait for it to finish before using Git commit"
	}
	label := fmt.Sprintf("%q", b.sessionID)
	if s.Store() != nil {
		if sess, err := s.Store().Get(ctx, b.sessionID); err == nil && sess != nil {
			if title := sess.PreferredShortTitle(); title != "" {
				label = fmt.Sprintf("%q (%s)", title, b.sessionID)
			}
		}
	}
	return fmt.Sprintf("the checkout is busy: another session %s sharing this checkout has %s; wait for it to finish before using Git commit", label, b.activity)
}

func (s *Component) checkoutActivity(sessionID, checkout string) *serveCommitBlocker {
	if id := s.host.ActiveResponseBlocker(sessionID, checkout); id != "" {
		return &serveCommitBlocker{sessionID: id, activity: "an active response"}
	}
	activeSkillSessions := s.host.ActiveSkillSessions()
	for _, id := range activeSkillSessions {
		if id == sessionID {
			return &serveCommitBlocker{sessionID: id, activity: "an active skill run"}
		}
		if checkout != "" {
			if _, dir, err := s.SessionCheckout(context.Background(), id); err == nil && CanonicalCheckout(dir) == checkout {
				return &serveCommitBlocker{sessionID: id, activity: "an active skill run"}
			}
		}
	}
	return nil
}

// commitBlocker checks the whole checkout, not just the requested session.
// Return the owner so an idle session is not incorrectly described as busy.
func (s *Component) commitBlocker(sessionID string, includeChildRuns bool) *serveCommitBlocker {
	checkout := ""
	if _, dir, err := s.SessionCheckout(context.Background(), sessionID); err == nil {
		checkout = CanonicalCheckout(dir)
	}
	if blocker := s.checkoutActivity(sessionID, checkout); blocker != nil {
		return blocker
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if includeChildRuns {
		for _, run := range s.commitRuns {
			if run.SessionID == sessionID || (checkout != "" && run.checkoutRoot == checkout) {
				run.mu.Lock()
				active := run.Status == "running" || run.Status == "cancelling"
				run.mu.Unlock()
				if active {
					return &serveCommitBlocker{sessionID: run.SessionID, activity: "an active commit workflow"}
				}
			}
		}
	}
	for _, operation := range s.commitOperations {
		matches := operation.SessionID == sessionID || (checkout != "" && operation.checkoutRoot == checkout)
		if matches && (operation.Status == "queued" || operation.Status == "running") {
			return &serveCommitBlocker{sessionID: operation.SessionID, activity: "a queued or running Git operation"}
		}
	}
	return nil
}

func CanonicalCheckout(dir string) string {
	root, err := worktree.CheckoutRoot(dir)
	if err != nil {
		return ""
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return ""
	}
	return filepath.Clean(root)
}

// ActiveForSession blocks new model/tool work while a commit workflow can
// mutate the same session or checkout. Idempotent replay is checked by callers
// before this admission check so reconnects remain available.
func (s *Component) ActiveForSession(ctx context.Context, sessionID string) bool {
	checkout := ""
	if _, dir, err := s.SessionCheckout(ctx, sessionID); err == nil {
		checkout = CanonicalCheckout(dir)
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	for _, run := range s.commitRuns {
		if run == nil {
			continue
		}
		run.mu.Lock()
		active := run.Status == "running" || run.Status == "cancelling"
		matches := run.SessionID == sessionID || (checkout != "" && run.checkoutRoot == checkout)
		run.mu.Unlock()
		if active && matches {
			return true
		}
	}
	for _, operation := range s.commitOperations {
		// Isolated preparation never mutates this checkout. Publishing takes
		// the normal exclusion back and rechecks for intervening activity.
		if operation == nil || operation.cancelPrepare != nil {
			continue
		}
		active := operation.Status == "queued" || operation.Status == "running"
		matches := operation.SessionID == sessionID || (checkout != "" && operation.checkoutRoot == checkout)
		if active && matches {
			return true
		}
	}
	return false
}

func decodeCommitJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return false
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid commit request: "+err.Error())
		return false
	}
	return true
}
func writeCommitError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "server_error"
	switch {
	case errors.Is(err, session.ErrNotFound), gitcommit.IsKind(err, gitcommit.ErrNotRepository):
		status = http.StatusNotFound
		code = "not_found_error"
	case errors.Is(err, ErrCheckoutBusy), gitcommit.IsKind(err, gitcommit.ErrStale), gitcommit.IsKind(err, gitcommit.ErrIndexLock):
		status = http.StatusConflict
		code = "conflict_error"
	case gitcommit.IsKind(err, gitcommit.ErrInvalidSelection), gitcommit.IsKind(err, gitcommit.ErrEmptyIndex), gitcommit.IsKind(err, gitcommit.ErrConflict), gitcommit.IsKind(err, gitcommit.ErrUnsupportedOperation), gitcommit.IsKind(err, gitcommit.ErrIntentToAdd):
		status = http.StatusUnprocessableEntity
		code = "invalid_request_error"
	case gitcommit.IsKind(err, gitcommit.ErrGitMissing):
		status = http.StatusServiceUnavailable
	}
	wire.WriteOpenAIError(w, status, code, err.Error())
}

func (s *Component) HandleCommitStatus(w http.ResponseWriter, r *http.Request, sessionID string) {
	if blocker := s.commitBlocker(sessionID, true); blocker != nil {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", blocker.message(r.Context(), s.host, sessionID))
		return
	}
	_, repo, err := s.commitRepository(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	state, err := repo.Inspect(r.Context())
	if err != nil {
		writeCommitError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, state)
}
func (s *Component) HandleCommitStage(w http.ResponseWriter, r *http.Request, sessionID string) {
	var body commitStageBody
	if !decodeCommitJSON(w, r, &body) {
		return
	}
	if blocker := s.commitBlocker(sessionID, true); blocker != nil {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", blocker.message(r.Context(), s.host, sessionID))
		return
	}
	_, repo, err := s.commitRepository(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	state, err := repo.Stage(r.Context(), gitcommit.StageRequest{Mode: body.Mode, Paths: body.Paths, StatusToken: body.ExpectedStatusToken}, body.ExpectedFingerprint)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, state)
}

func (s *Component) HandleCreateCommitRun(w http.ResponseWriter, r *http.Request, sessionID string) {
	workCtx, release, ok := s.host.AdmitWork(w, r)
	if !ok {
		return
	}
	defer release()
	var body commitRunBody
	if !decodeCommitJSON(w, r, &body) {
		return
	}
	if body.Kind != "scope" && body.Kind != "message" {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "kind must be scope or message")
		return
	}
	if blocker := s.commitBlocker(sessionID, false); blocker != nil {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", blocker.message(r.Context(), s.host, sessionID))
		return
	}
	sess, dir, err := s.SessionCheckout(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	runner, err := s.host.ChildRunner(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	agentName := s.host.MessageAgent()
	ctx, cancel := context.WithCancel(workCtx)
	run := &serveCommitRun{ID: "commit_run_" + wire.RandomSuffix(), SessionID: sessionID, Kind: body.Kind, Status: "running", AgentName: agentName, StartedAt: time.Now().UTC(), checkoutRoot: CanonicalCheckout(dir), cancel: cancel}
	s.commitMu.Lock()
	if s.commitStopping {
		s.commitMu.Unlock()
		cancel()
		wire.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "commit operations are shutting down")
		return
	}
	if s.commitRuns == nil {
		s.commitRuns = map[string]*serveCommitRun{}
	}
	for _, existing := range s.commitRuns {
		existing.mu.Lock()
		active := existing.Status == "running" || existing.Status == "cancelling"
		if active && run.checkoutRoot != "" && existing.checkoutRoot == run.checkoutRoot && existing.SessionID != sessionID {
			existing.mu.Unlock()
			s.commitMu.Unlock()
			cancel()
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "a commit workflow is already active for this checkout")
			return
		}
		if existing.SessionID == sessionID && active && existing.cancel != nil {
			existing.cancel()
		}
		existing.mu.Unlock()
	}
	for _, operation := range s.commitOperations {
		matches := operation.SessionID == sessionID || (run.checkoutRoot != "" && operation.checkoutRoot == run.checkoutRoot)
		if matches && (operation.Status == "queued" || operation.Status == "running") {
			s.commitMu.Unlock()
			cancel()
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "a commit operation is already active for this checkout")
			return
		}
	}
	s.commitRuns[run.ID] = run
	s.commitRunsWG.Add(1)
	s.commitMu.Unlock()
	_ = restart.Default.Go(ctx, func(ctx context.Context) {
		defer s.commitRunsWG.Done()
		defer cancel()
		request := commitworkflow.Request{ParentSessionID: sess.ID, CheckoutDir: dir, AgentName: agentName, Intent: body.Intent, ScopeSummary: body.ScopeSummary, ExpectedFingerprint: body.ExpectedFingerprint, ExpectedStatusToken: body.ExpectedStatusToken, Runner: runner, Progress: func(_ string, event tools.SubagentEvent) {
			run.mu.Lock()
			if len(run.events) < 1024 {
				run.events = append(run.events, event)
			}
			run.mu.Unlock()
		}}
		var runErr error
		var meta commitworkflow.ChildRunMetadata
		var completedProposal *commitworkflow.ScopeProposal
		var completedMessage string
		if body.Kind == "scope" {
			proposal, childMeta, err := commitworkflow.New().PlanScope(ctx, request)
			meta = childMeta
			runErr = err
			if err == nil {
				completedProposal = &proposal
			}
		} else {
			message, childMeta, err := commitworkflow.New().DraftMessage(ctx, request)
			meta = childMeta
			runErr = err
			if err == nil {
				completedMessage = message
			}
		}
		run.mu.Lock()
		run.Proposal = completedProposal
		run.Message = completedMessage
		run.AgentName = meta.AgentName
		run.AgentSource = meta.AgentSource
		run.ChildSessionID = meta.ChildSessionID
		run.Provider = meta.Provider
		run.Model = meta.Model
		run.CompletedAt = time.Now().UTC()
		if errors.Is(runErr, context.Canceled) {
			run.Status = "cancelled"
		} else if runErr != nil {
			run.Status = "failed"
			run.Error = runErr.Error()
		} else {
			run.Status = "complete"
		}
		run.cancel = nil
		run.mu.Unlock()
	})
	snapshot := run.snapshot()
	snapshot["events_url"] = "/v1/sessions/" + sessionID + "/commit-runs/" + run.ID + "/events"
	wire.WriteJSON(w, http.StatusAccepted, snapshot)
}

func (s *Component) commitRun(sessionID, runID string) *serveCommitRun {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	run := s.commitRuns[runID]
	if run == nil || run.SessionID != sessionID {
		return nil
	}
	return run
}
func (s *Component) HandleGetCommitRun(w http.ResponseWriter, _ *http.Request, sessionID, runID string) {
	run := s.commitRun(sessionID, runID)
	if run == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "commit run not found")
		return
	}
	wire.WriteJSON(w, http.StatusOK, run.snapshot())
}
func (s *Component) HandleCancelCommitRun(w http.ResponseWriter, _ *http.Request, sessionID, runID string) {
	run := s.commitRun(sessionID, runID)
	if run == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "commit run not found")
		return
	}
	run.mu.Lock()
	cancel := run.cancel
	if run.Status == "running" {
		run.Status = "cancelling"
	}
	run.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	wire.WriteJSON(w, http.StatusAccepted, run.snapshot())
}
func (s *Component) HandleCommitRunEvents(w http.ResponseWriter, r *http.Request, sessionID, runID string) {
	restart.Passive(r.Context())
	run := s.commitRun(sessionID, runID)
	if run == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "commit run not found")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	writer := bufio.NewWriter(w)
	for {
		snapshot := run.snapshot()
		data, _ := json.Marshal(snapshot)
		fmt.Fprintf(writer, "event: snapshot\ndata: %s\n\n", data)
		writer.Flush()
		if flusher != nil {
			flusher.Flush()
		}
		status, _ := snapshot["status"].(string)
		if status != "running" && status != "cancelling" {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func operationMapKey(sessionID, id string) string { return sessionID + "\x00" + id }
func (s *Component) loadCommitOperationsLocked(ctx context.Context, sessionID string) {
	prefix := sessionID + "\x00"
	for key := range s.commitOperations {
		if strings.HasPrefix(key, prefix) {
			return
		}
	}
	store, ok := s.host.Store().(session.ProviderStateStore)
	if !ok {
		return
	}
	raw, err := store.LoadProviderState(ctx, sessionID, commitOperationProviderKey)
	if err != nil || len(raw) == 0 {
		return
	}
	var records []*serveCommitOperation
	if json.Unmarshal(raw, &records) != nil {
		return
	}
	changed := false
	for _, op := range records {
		if op == nil {
			continue
		}
		if op.Status == "queued" || op.Status == "running" {
			op.Status = "uncertain"
			op.Error = "server restarted before the Git outcome was classified"
			op.UpdatedAt = time.Now().UTC()
			changed = true
		}
		s.commitOperations[operationMapKey(sessionID, op.ID)] = op
	}
	if changed {
		s.persistCommitOperationsLocked(context.Background(), sessionID)
	}
}
func (s *Component) persistCommitOperationsLocked(ctx context.Context, sessionID string) {
	store, ok := s.host.Store().(session.ProviderStateStore)
	if !ok {
		return
	}
	var records []*serveCommitOperation
	prefix := sessionID + "\x00"
	for key, op := range s.commitOperations {
		if strings.HasPrefix(key, prefix) {
			records = append(records, op)
		}
	}
	raw, _ := json.Marshal(records)
	_ = store.SaveProviderState(ctx, sessionID, commitOperationProviderKey, raw)
}
func (s *Component) findOperationByKeyLocked(sessionID, key string) *serveCommitOperation {
	for mapKey, op := range s.commitOperations {
		if strings.HasPrefix(mapKey, sessionID+"\x00") && op.IdempotencyKey == key {
			return op
		}
	}
	return nil
}

func (s *Component) HandleCommitPublishPlan(w http.ResponseWriter, r *http.Request, sessionID string) {
	kind := r.URL.Query().Get("kind")
	if kind != "push" && kind != "pr" {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "kind must be push or pr")
		return
	}
	if blocker := s.commitBlocker(sessionID, true); blocker != nil {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", blocker.message(r.Context(), s.host, sessionID))
		return
	}
	_, repo, err := s.commitRepository(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	plan, err := repo.PublishPlan(r.Context(), kind == "pr")
	if err != nil {
		writeCommitError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, plan)
}

// Recheck admission while holding the same lock used to enqueue the operation.
func (s *Component) checkoutBusyLocked(op *serveCommitOperation) bool {
	for _, activeRun := range s.commitRuns {
		activeRun.mu.Lock()
		active := activeRun.Status == "running" || activeRun.Status == "cancelling"
		matches := activeRun.SessionID == op.SessionID || (op.checkoutRoot != "" && activeRun.checkoutRoot == op.checkoutRoot)
		activeRun.mu.Unlock()
		if active && matches {
			return true
		}
	}
	for _, active := range s.commitOperations {
		matches := active.SessionID == op.SessionID || (op.checkoutRoot != "" && active.checkoutRoot == op.checkoutRoot)
		if matches && (active.Status == "queued" || active.Status == "running") {
			return true
		}
	}
	return false
}

func (s *Component) HandleCreateCommitOperation(w http.ResponseWriter, r *http.Request, sessionID string) {
	workCtx, release, ok := s.host.AdmitWork(w, r)
	if !ok {
		return
	}
	defer release()
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "Idempotency-Key is required")
		return
	}
	// Manual conflict edits can span several files (480 KiB before JSON
	// escaping). Keep the smaller existing limit for ordinary operations.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	var body commitOperationBody
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&body); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid commit operation: "+err.Error())
		return
	}
	if decoder.Decode(new(any)) != io.EOF || len(raw) > 128<<10 && (body.Recovery == nil || len(body.Recovery.Edits) == 0) {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "oversized or trailing data in commit operation")
		return
	}
	if !body.validKind() {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid operation kind or publish request")
		return
	}
	canonical, _ := json.Marshal(body)
	sum := sha256.Sum256(canonical)
	hash := hex.EncodeToString(sum[:])
	s.commitMu.Lock()
	if s.commitOperations == nil {
		s.commitOperations = map[string]*serveCommitOperation{}
	}
	s.loadCommitOperationsLocked(r.Context(), sessionID)
	if existing := s.findOperationByKeyLocked(sessionID, key); existing != nil {
		if existing.RequestHash != hash {
			s.commitMu.Unlock()
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "Idempotency-Key was already used with a different request")
			return
		}
		snapshot := *existing
		s.commitMu.Unlock()
		wire.WriteJSON(w, http.StatusAccepted, snapshot)
		return
	}
	s.commitMu.Unlock()
	if blocker := s.commitBlocker(sessionID, true); blocker != nil {
		s.commitMu.Lock()
		existing := s.findOperationByKeyLocked(sessionID, key)
		if existing != nil && existing.RequestHash == hash {
			snapshot := *existing
			s.commitMu.Unlock()
			wire.WriteJSON(w, http.StatusAccepted, snapshot)
			return
		}
		s.commitMu.Unlock()
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", blocker.message(r.Context(), s.host, sessionID))
		return
	}
	_, repo, err := s.commitRepository(r.Context(), sessionID)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	op := &serveCommitOperation{Kind: body.Kind, ID: "commit_op_" + wire.RandomSuffix(), SessionID: sessionID, IdempotencyKey: key, RequestHash: hash, Status: "queued", Expected: body.ExpectedFingerprint, Message: body.Message, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), checkoutRoot: filepath.Clean(repo.CheckoutRoot())}
	s.commitMu.Lock()
	if existing := s.findOperationByKeyLocked(sessionID, key); existing != nil {
		if existing.RequestHash != hash {
			s.commitMu.Unlock()
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "Idempotency-Key was already used with a different request")
			return
		}
		snapshot := *existing
		s.commitMu.Unlock()
		wire.WriteJSON(w, http.StatusAccepted, snapshot)
		return
	}
	if s.commitStopping {
		s.commitMu.Unlock()
		wire.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "commit operations are shutting down")
		return
	}
	if s.checkoutBusyLocked(op) {
		s.commitMu.Unlock()
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "a commit workflow or operation is already running for this checkout")
		return
	}
	source, err := s.recoverySourceLocked(sessionID, body.Recovery)
	if err != nil {
		s.commitMu.Unlock()
		writeCommitError(w, err)
		return
	}
	if body.Recovery != nil {
		op.RecoveryAction = body.Recovery.Action
		op.Expected = gitcommit.Fingerprint{HeadOID: source.HeadOID, CheckoutID: repo.CheckoutID()}
		if op.RecoveryAction != "approve" {
			workCtx, op.cancelPrepare = context.WithTimeout(workCtx, 10*time.Minute)
		}
	}
	s.commitOperations[operationMapKey(sessionID, op.ID)] = op
	s.persistCommitOperationsLocked(context.Background(), sessionID)
	s.commitOperationsWG.Add(1)
	initialSnapshot := *op
	s.commitMu.Unlock()
	_ = restart.Default.Go(workCtx, func(ctx context.Context) {
		defer s.commitOperationsWG.Done()
		s.commitMu.Lock()
		op.Status = "running"
		op.UpdatedAt = time.Now().UTC()
		s.persistCommitOperationsLocked(context.Background(), sessionID)
		s.commitMu.Unlock()
		var result gitcommit.CommitResult
		var publishResult *gitcommit.PublishResult
		var commitErr error
		if body.Recovery != nil {
			publishResult, commitErr = s.recoverPush(ctx, repo, op, *body.Recovery, source)
		} else if body.Publish != nil {
			published, err := repo.Publish(ctx, body.Kind, *body.Publish)
			publishResult, commitErr = &published, err
		} else {
			result, commitErr = repo.Commit(ctx, body.Message, body.ExpectedFingerprint)
		}
		s.commitMu.Lock()
		op.PublishResult = publishResult
		op.RecoveryProgress = ""
		if body.Recovery != nil && publishResult != nil {
			s.supersedeRecoveryLocked(sessionID, body.Recovery.SourceID, op)
		}
		op.UpdatedAt = time.Now().UTC()
		if commitErr != nil {
			op.Status = "failed"
			op.Error = commitErr.Error()
			var typedErr *gitcommit.Error
			if errors.As(commitErr, &typedErr) {
				op.ErrorKind = typedErr.Kind
			}
			if gitcommit.IsKind(commitErr, gitcommit.ErrUncertain) {
				op.Status = "uncertain"
			}
		} else {
			op.Status = "succeeded"
			if publishResult == nil {
				op.Result = &result
			}
		}
		s.persistCommitOperationsLocked(context.Background(), sessionID)
		s.commitMu.Unlock()
	})
	wire.WriteJSON(w, http.StatusAccepted, initialSnapshot)
}
func (s *Component) HandleGetCommitOperation(w http.ResponseWriter, r *http.Request, sessionID, operationID string) {
	s.commitMu.Lock()
	if s.commitOperations == nil {
		s.commitOperations = map[string]*serveCommitOperation{}
	}
	s.loadCommitOperationsLocked(r.Context(), sessionID)
	op := s.commitOperations[operationMapKey(sessionID, operationID)]
	if op == nil {
		s.commitMu.Unlock()
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "commit operation not found")
		return
	}
	snapshot := *op
	s.commitMu.Unlock()
	wire.WriteJSON(w, http.StatusOK, snapshot)
}

func (s *Component) Stop(ctx context.Context) error {
	s.commitMu.Lock()
	s.commitStopping = true
	for _, op := range s.commitOperations {
		if op.cancelPrepare != nil {
			op.cancelPrepare()
		}
	}
	runs := make([]*serveCommitRun, 0, len(s.commitRuns))
	for _, run := range s.commitRuns {
		runs = append(runs, run)
	}
	s.commitMu.Unlock()
	for _, run := range runs {
		run.mu.Lock()
		cancel := run.cancel
		run.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	done := make(chan struct{})
	go func() {
		s.commitRunsWG.Wait()
		s.commitOperationsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.commitMu.Lock()
		sessions := map[string]struct{}{}
		for _, operation := range s.commitOperations {
			if operation.Status == "queued" || operation.Status == "running" {
				operation.Status = "uncertain"
				operation.Error = "server shutdown timed out before the Git outcome was classified"
				operation.UpdatedAt = time.Now().UTC()
				sessions[operation.SessionID] = struct{}{}
			}
		}
		for sessionID := range sessions {
			s.persistCommitOperationsLocked(context.Background(), sessionID)
		}
		s.commitMu.Unlock()
		return ctx.Err()
	}
}
