package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/modelswap"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

type responseRuntimeSettings struct {
	provider      string
	model         string
	effort        string
	reasoningMode string
}

type responseModelSwapPlan struct {
	enabled                bool
	fallbackHandover       bool
	requestedProvider      string
	requestedModel         string
	requestedEffort        string
	requestedReasoningMode string
	previousProvider       string
	previousModel          string
	previousEffort         string
	record                 *modelswap.Switch
}

type responseModelSwapExecution struct {
	plan            responseModelSwapPlan
	candidate       *serveRuntime
	previous        *serveRuntime
	previousHistory []core.Message
	restoreHistory  []core.Message
	commit          func()
	rollback        func()
	committed       bool
	rolledBack      bool
}

func responseRequestedRuntime(req responsesCreateRequest, defaultProvider string) responseRuntimeSettings {
	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		provider = strings.TrimSpace(defaultProvider)
	}
	effort := req.ReasoningEffort
	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		effort = req.Reasoning.Effort
	}
	model, effort := normalizeProviderModelEffort(provider, req.Model, effort)
	reasoningMode := ""
	if req.Reasoning != nil {
		reasoningMode = strings.ToLower(strings.TrimSpace(req.Reasoning.Mode))
	}
	return responseRuntimeSettings{
		provider:      provider,
		model:         model,
		effort:        effort,
		reasoningMode: reasoningMode,
	}
}

func (s *serveServer) persistedRuntimeSettings(ctx context.Context, sessionID string, defaultProvider string) responseRuntimeSettings {
	settings := responseRuntimeSettings{provider: strings.TrimSpace(defaultProvider)}
	if s.store == nil || sessionID == "" {
		return settings
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return settings
	}
	provider := strings.TrimSpace(sess.ProviderKey)
	if provider == "" {
		provider = appruntime.ResolveSessionProviderKey(s.currentConfig(), sess)
	}
	if provider == "" {
		provider = strings.TrimSpace(defaultProvider)
	}
	settings.provider = provider
	settings.model, settings.effort = normalizeProviderModelEffort(provider, sess.Model, sess.ReasoningEffort)
	settings.reasoningMode = strings.ToLower(strings.TrimSpace(sess.ReasoningMode))
	return settings
}

func isModelSwapRequest(req responsesCreateRequest, persisted, requested responseRuntimeSettings) bool {
	if req.ModelSwap == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(req.ModelSwap.Mode))
	if mode != "" && mode != "auto" && mode != "naive_then_handover" {
		return false
	}
	if requested.provider != "" && persisted.provider != "" && requested.provider != persisted.provider {
		return true
	}
	if requested.model != "" && requested.model != persisted.model {
		return true
	}
	if requested.effort != persisted.effort {
		return true
	}
	return false
}

// isEffortOnlySwap excludes real model changes, including selecting a known
// model when the persisted model is unknown. An omitted target keeps the model.
func isEffortOnlySwap(plan responseModelSwapPlan) bool {
	return plan.enabled && plan.requestedProvider == plan.previousProvider &&
		(plan.requestedModel == "" || plan.requestedModel == plan.previousModel) &&
		plan.requestedEffort != plan.previousEffort
}

func buildResponseModelSwapPlan(req responsesCreateRequest, persisted, requested responseRuntimeSettings) responseModelSwapPlan {
	if !isModelSwapRequest(req, persisted, requested) {
		return responseModelSwapPlan{}
	}
	fallback := strings.ToLower(strings.TrimSpace(req.ModelSwap.Fallback))
	return responseModelSwapPlan{
		enabled:           true,
		fallbackHandover:  !slices.Contains([]string{"none", "off", "disabled", "false"}, fallback),
		requestedProvider: requested.provider,
		requestedModel:    requested.model,
		requestedEffort:   requested.effort,
		previousProvider:  persisted.provider,
		previousModel:     persisted.model,
		previousEffort:    persisted.effort,
	}
}

func (p responseModelSwapPlan) previousLabel() string {
	return modelswap.Label(p.previousProvider, p.previousModel)
}

func (p responseModelSwapPlan) targetLabel(candidate *serveRuntime) string {
	return modelswap.Label(p.requestedProvider, effectiveTargetModel(p, candidate))
}

func (p responseModelSwapPlan) startMessage(candidate *serveRuntime) string {
	return modelswap.StartMessage(p.previousLabel(), p.targetLabel(candidate), normalizeReasoningEffort(p.previousEffort), normalizeReasoningEffort(p.requestedEffort))
}

func copyLLMMessageSlice(in []core.Message) []core.Message { return append([]core.Message(nil), in...) }

// loadPersistedLLMHistory loads the session's active context, as runtime
// hydration does. It must not read the whole transcript: for a compacted
// session that would feed archived rows to the model and, via ReplaceMessages,
// copy them into the active tail.
func (s *serveServer) loadPersistedLLMHistory(ctx context.Context, sessionID string) []core.Message {
	if s.store == nil || sessionID == "" {
		return nil
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil
	}
	stored, err := session.LoadActiveMessages(ctx, s.store, sess)
	if err != nil || len(stored) == 0 {
		return nil
	}
	return webHistoryMessages(stored)
}

func (s *serveServer) beginResponseModelSwap(ctx context.Context, sessionID string, plan responseModelSwapPlan, inputMessages []core.Message) (*responseModelSwapExecution, error) {
	if !plan.enabled {
		return nil, nil
	}
	previous, _, err := s.runtimeForProviderModelRequest(ctx, sessionID, plan.previousProvider, plan.previousModel)
	if err != nil {
		return nil, err
	}
	if previous == nil {
		return nil, fmt.Errorf("session %q has no previous runtime", sessionID)
	}
	// Hydrate recreated runtimes before snapshotting so handover and naive
	// continuation start from the persisted pre-turn conversation.
	previous.ensurePersistedSession(ctx, sessionID, inputMessages)
	restoreHistory, durable, idle := previous.snapshotSeedHistory()
	if !idle {
		return nil, errServeSessionBusy
	}
	if len(restoreHistory) == 0 {
		restoreHistory = s.loadPersistedLLMHistory(ctx, sessionID)
		durable = len(restoreHistory) > 0 // an empty result may be a failed load
	}
	previousHistory := core.FilterConversationMessages(copyLLMMessageSlice(restoreHistory))

	agentName := strings.TrimSpace(previous.agentName)
	if agentName == "" {
		agentName = s.requestedRuntimeAgent(ctx, sessionID, "")
	}
	create := func(ctx context.Context) (*serveRuntime, error) {
		return s.createRequestRuntime(ctx, serveRuntimeRequest{SessionID: sessionID, Provider: plan.requestedProvider, Model: plan.requestedModel, Agent: agentName, Inputs: previous.selectedSessionInputs(), swapCandidate: true})
	}
	candidate, retainedPrevious, commit, rollback, err := s.sessionMgr.BeginSwap(ctx, sessionID, create)
	if err != nil {
		return nil, err
	}
	// A replacement runtime must restore the same session workspace as a
	// normal resume before MCP setup or any tool execution.
	if err := s.ensureRuntimeBaseDirForSession(ctx, sessionID, candidate); err != nil {
		if rollback != nil {
			rollback()
		}
		return nil, err
	}
	if err := s.ensureRuntimeMCPForSession(ctx, sessionID, candidate); err != nil {
		if rollback != nil {
			rollback()
		}
		return nil, err
	}
	if retainedPrevious != nil && retainedPrevious != previous {
		retainedPrevious.ensurePersistedSession(ctx, sessionID, inputMessages)
		if hist, histDurable, histIdle := retainedPrevious.snapshotSeedHistory(); histIdle {
			restoreHistory, durable = hist, histDurable
			previousHistory = core.FilterConversationMessages(copyLLMMessageSlice(hist))
		}
	}
	plan.previousModel = cmp.Or(plan.previousModel, strings.TrimSpace(previous.selection().Model))
	// Keep transcript-only events in the candidate's durable history. The
	// engine filters them at the provider boundary; filtering here would erase
	// earlier model-swap markers when the candidate persists its snapshot.
	seedRuntimeHistory(candidate, restoreHistory, durable)
	plan.record = modelswap.NewSwitch(sessionID, modelSwapMarker(plan, candidate, core.ModelSwapStarted, ""))
	plan.record.CommitOnAnswer(func(ctx context.Context) (bool, error) {
		return s.commitAnsweredSwitch(ctx, sessionID, plan, candidate)
	})
	return &responseModelSwapExecution{
		plan:            plan,
		candidate:       candidate,
		previous:        retainedPrevious,
		previousHistory: previousHistory,
		restoreHistory:  restoreHistory,
		commit:          commit,
		rollback:        rollback,
	}, nil
}

// snapshotSeedHistory copies an idle runtime's history and reports whether the
// copy is the stored transcript.
func (rt *serveRuntime) snapshotSeedHistory() (history []core.Message, durable, idle bool) {
	if rt == nil || !rt.mu.TryLock() {
		return nil, false, false
	}
	defer rt.mu.Unlock()
	return copyLLMMessageSlice(rt.history), rt.historyPersisted, true
}

// seedRuntimeHistory starts rt on history with a fresh provider conversation.
// A durable seed lets rt's first turn append instead of rewriting the stored
// transcript from provider messages, which drops stored-only row fields.
func seedRuntimeHistory(rt *serveRuntime, history []core.Message, durable bool) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.history = copyLLMMessageSlice(history)
	rt.historyPersisted = durable
	rt.cumulativeUsage = core.Usage{}
	rt.lastInjectedPlatform = ""
	if rt.engine != nil {
		rt.engine.ResetConversation()
	}
}

func (exec *responseModelSwapExecution) markCommitted() {
	if exec == nil || exec.committed || exec.rolledBack {
		return
	}
	exec.committed = true
	if exec.commit != nil {
		exec.commit()
	}
}

func (exec *responseModelSwapExecution) markRolledBack() {
	if exec == nil || exec.committed || exec.rolledBack {
		return
	}
	exec.rolledBack = true
	if exec.rollback != nil {
		exec.rollback()
	}
}

// tookEffect reports whether the target already owns the conversation, so that a
// failure ends the turn, not the switch.
func (exec *responseModelSwapExecution) tookEffect() bool {
	return exec.plan.record.Committed() || exec.candidate.handover.Load() != nil
}

// finalSettings returns what the session is saved with once the switch commits.
func (p responseModelSwapPlan) finalSettings(candidate *serveRuntime) (model, effort, reasoningMode string) {
	model, effort = p.record.Final(effectiveTargetModel(p, candidate), p.requestedEffort)
	if candidate.handover.Load() == nil {
		reasoningMode = p.requestedReasoningMode
	}
	return model, effort, reasoningMode
}

// commitAnsweredSwitch commits while the turn that holds candidate.mu goes on. It
// leaves the workspace alone, which tools may be using.
func (s *serveServer) commitAnsweredSwitch(ctx context.Context, sessionID string, plan responseModelSwapPlan, candidate *serveRuntime) (applied bool, err error) {
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return false, cmp.Or(err, session.ErrNotFound)
	}
	model, effort, mode := plan.finalSettings(candidate)
	reconcilePersistedRuntimeSettings(sessionID, sess, candidate, resolvePersistedRuntimeModel(candidate, model, effort, mode, true))
	ctx = modelswap.WithSave(ctx, func(sess *session.Session, withEstimate bool) (err error) {
		applied, err = s.saveModelSwitch(ctx, sessionID, plan.record, sess, withEstimate, true)
		return err
	})
	if err = candidate.syncSessionMetadata(ctx, s.store, sess, true); err == nil {
		candidate.sessionMeta = sess
	}
	return applied, err
}

// commitModelSwap puts the switch into effect, unless the turn already did, and
// releases the previous runtime. One transaction saves the session's new model,
// the marker's outcome and any pending context. If it fails, the previous model
// keeps the conversation as it was.
func (s *serveServer) commitModelSwap(ctx context.Context, sessionID string, exec *responseModelSwapExecution, strategy string) error {
	candidate, sw := exec.candidate, exec.plan.record
	if sw.Committed() {
		exec.markCommitted() // the turn has shown the outcome
		return nil
	}
	model, effort, mode := exec.plan.finalSettings(candidate)
	sw.Resolve(core.ModelSwapSucceeded, strategy)
	applied, pending := false, sw.ContextPending()
	saveCtx := modelswap.WithSave(ctx, func(sess *session.Session, withEstimate bool) (err error) {
		if pending && (!candidate.historyPersisted || sw.OutputLost()) {
			return errors.New("output is not stored")
		}
		applied, err = s.saveModelSwitch(ctx, sessionID, sw, sess, withEstimate, false)
		return err
	})
	if err := s.syncPersistedSessionRuntime(saveCtx, sessionID, candidate, model, effort, mode, true, "", false); err != nil {
		exec.markRolledBack()
		s.restoreModelSwapRollback(ctx, sessionID, exec, candidate, core.ModelSwapFailed, strategy)
		return fmt.Errorf("%w: commit model switch: %w", errServeSessionPersistence, err)
	}
	sw.EndPendingContext()
	showModelSwitch(ctx, candidate, sw.Marker(), sw.Event(""))
	exec.markCommitted()
	candidate.mu.Lock()
	defer candidate.mu.Unlock()
	// A stop that arrives now must not leave the new runtime without its history.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if applied && pending {
		responseRunFromContext(ctx).invalidateDurableBoundary()
		candidate.refreshSessionMetaAfterSnapshot(ctx, sessionID, nil)
		candidate.history, candidate.historyPersisted = nil, false
		candidate.restorePersistedHistory(ctx, candidate.sessionMeta)
	}
	candidate.swapCandidate.Store(false)
	candidate.persistProviderState(ctx, sessionID)
	return nil
}

// syncSessionMetadata publishes the candidate reading with its new identity.
func (rt *serveRuntime) syncSessionMetadata(ctx context.Context, store session.Store, meta *session.Session, changed bool) error {
	if rt.swapCandidate.Load() && rt.engine != nil {
		if total, count, window := rt.engine.ContextEstimateSnapshot(); total > 0 {
			meta.LastTotalTokens, meta.LastMessageCount, meta.LastContextWindow = total, count, window
			return modelswap.SaveSession(ctx, store, meta, true, changed)
		}
	}
	return modelswap.SaveSession(ctx, store, meta, false, changed)
}

func isModelSwapFallbackEligible(err error) bool {
	return !errors.Is(err, errServeSessionBusy) && modelswap.FallbackEligible(err)
}

func effectiveTargetModel(plan responseModelSwapPlan, candidate *serveRuntime) string {
	model := strings.TrimSpace(plan.requestedModel)
	if model == "" && candidate != nil {
		model = strings.TrimSpace(candidate.selection().Model)
	}
	return model
}

// runModelSwapHandover asks the previous model for a briefing. The marker tells
// so first, as that can take a while.
func (s *serveServer) runModelSwapHandover(ctx context.Context, sessionID string, exec *responseModelSwapExecution) (*engine.HandoverResult, error) {
	if exec == nil || exec.candidate == nil {
		return nil, fmt.Errorf("model swap execution is not initialized")
	}
	exec.plan.record.Resolve(core.ModelSwapStarted, "handover")
	s.reportModelSwitch(ctx, sessionID, exec.plan.record, exec.candidate)
	messages := core.FilterConversationMessages(copyLLMMessageSlice(exec.previousHistory))
	if len(messages) == 0 {
		return nil, fmt.Errorf("no messages to hand over")
	}
	previousModel := exec.plan.previousModel
	targetModel := effectiveTargetModel(exec.plan, exec.candidate)
	sourceLabel := modelswap.Label(exec.plan.previousProvider, previousModel)
	targetLabel := modelswap.Label(exec.plan.requestedProvider, targetModel)

	helper := exec.previous
	if s.runtimeFactory != nil {
		rt, err := s.runtimeFactory(ctx, serveRuntimeRequest{Provider: exec.plan.previousProvider, Model: previousModel})
		if err != nil {
			return nil, err
		}
		helper = rt
		defer helper.Close()
	}
	if helper == nil || helper.selection().Provider == nil {
		return nil, fmt.Errorf("previous provider is unavailable for handover")
	}
	result, err := llm.Handover(ctx, helper.selection().Provider, previousModel, runtimeSystemPrompt(exec.previous), runtimeSystemPrompt(exec.candidate), messages, sourceLabel, targetLabel, helperCompactionConfig(helper, previousModel), engine.HandoverOptions{AllowProviderFork: true})
	if result != nil {
		s.recordModelSwapHandoverUsage(ctx, sessionID, exec, result.Usage)
	}
	return result, err
}

func runtimeSystemPrompt(rt *serveRuntime) string {
	if rt == nil {
		return ""
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.systemPrompt
}

func modelSwapMarker(plan responseModelSwapPlan, candidate *serveRuntime, status, strategy string) core.ModelSwapMarker {
	return core.ModelSwapMarker{
		FromProvider: plan.previousProvider,
		FromModel:    plan.previousModel,
		FromEffort:   plan.previousEffort,
		ToProvider:   plan.requestedProvider,
		ToModel:      effectiveTargetModel(plan, candidate),
		ToEffort:     plan.requestedEffort,
		Strategy:     strategy,
		Status:       status,
	}
}

func setRuntimeHistoryPreserveEngine(rt *serveRuntime, history []core.Message) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.history = copyLLMMessageSlice(history)
	rt.historyPersisted = false
	rt.mu.Unlock()
}

func (s *serveServer) restoreModelSwapRollback(ctx context.Context, sessionID string, exec *responseModelSwapExecution, candidate *serveRuntime, status, strategy string) {
	if exec == nil || !exec.plan.enabled {
		return
	}
	sw := exec.plan.record
	addMarker := sw.Opened() && !sw.Recorded()
	s.settleModelSwitch(ctx, sessionID, sw, candidate, status, strategy)
	// Roll back provider selection, not the conversation. The candidate may
	// have already committed the trigger input and many tool rounds. Replacing
	// them with restoreHistory would erase those durable rows and their IDs.
	if s.store != nil && sessionID != "" {
		setRuntimeHistoryPreserveEngine(exec.previous, nil)
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if exec.previous != nil {
			s.syncPersistedSessionRuntime(dbCtx, sessionID, exec.previous, exec.plan.previousModel, exec.plan.previousEffort, "", false, "", false)
		}
		return
	}
	// Without storage, retain whatever the candidate produced in memory on the
	// conversation; after a handover it only knows the briefing.
	restoredHistory := copyLLMMessageSlice(exec.restoreHistory)
	if sw.ContextPending() {
		restoredHistory, addMarker = append(restoredHistory, sw.Input()...), true
	} else if candidate != nil {
		if history := candidate.snapshotHistory(); len(history) > 0 {
			restoredHistory = history
		}
	}
	if addMarker {
		restoredHistory = append(restoredHistory, sw.Message(""))
	}
	setRuntimeHistoryPreserveEngine(exec.previous, restoredHistory)
}

// settleStoppedModelSwap resolves a swap whose target turn was cancelled or
// timed out. A stop ends the turn, not the switch: a target that began
// answering has accepted the carried-over context and keeps the session.
func (s *serveServer) settleStoppedModelSwap(ctx context.Context, sessionID string, exec *responseModelSwapExecution, candidate *serveRuntime, responded bool, status, strategy string) {
	responded = responded || exec.tookEffect()
	// A run that lost its lease no longer owns the session's runtime identity. It
	// did when it stored a switch that has already been committed.
	if run := responseRunFromContext(ctx); responded && !exec.plan.record.Committed() && run != nil && run.validateLifecycle != nil && run.validateLifecycle() != nil {
		responded = false
	}
	if !responded {
		exec.markRolledBack()
		s.settleModelSwitch(ctx, sessionID, exec.plan.record, candidate, status, strategy)
		// The candidate may have committed input; reload it when resuming.
		if exec.previous != nil && exec.previous.store != nil {
			setRuntimeHistoryPreserveEngine(exec.previous, nil)
		}
		return
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = s.commitModelSwap(dbCtx, sessionID, exec, strategy) // it rolled back and recorded the failure
}

// beginHandover puts candidate on the briefing and returns the input for it. The
// session's usage carries over with the conversation.
func (exec *responseModelSwapExecution) beginHandover(candidate *serveRuntime, handover *engine.HandoverResult) []core.Message {
	seed, input := exec.plan.record.BeginHandover(handover.NewMessages, exec.restoreHistory)
	seedRuntimeHistory(candidate, seed, candidate.store != nil)
	addRuntimeUsage(candidate, handover.Usage)
	return input
}

func addRuntimeUsage(rt *serveRuntime, usage core.Usage) {
	if rt == nil || usage.IsZero() {
		return
	}
	rt.mu.Lock()
	rt.cumulativeUsage.Add(usage)
	rt.mu.Unlock()
}

func (s *serveServer) recordModelSwapHandoverUsage(ctx context.Context, sessionID string, exec *responseModelSwapExecution, usage core.Usage) {
	if exec == nil || usage.IsZero() {
		return
	}

	// The source runtime survives rollback, so account there as soon as the
	// helper finishes. The candidate receives the same cumulative usage after
	// its retry history is seeded; only one of the two runtimes survives.
	addRuntimeUsage(exec.previous, usage)
	model := exec.plan.previousModel
	if exec.previous != nil {
		exec.previous.recordHelperStats("handover", model, usage)
	}
	if exec.candidate != nil && exec.candidate != exec.previous {
		exec.candidate.recordHelperStats("handover", model, usage)
	}

	if s.store == nil || sessionID == "" || usage.BillableCountersZero() {
		return
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.store.UpdateMetrics(dbCtx, sessionID, 0, 0, usage.InputTokens, usage.OutputTokens, usage.CachedInputTokens, usage.CacheWriteTokens); err != nil {
		log.Printf("[serve] failed to persist model-swap handover usage for %s: %v", sessionID, err)
		return
	}
	appruntime.RecordStoreModelUsage(dbCtx, s.store, sessionID, model, session.ModelUsageHandover, usage, 1, 0)
	if exec.previous != nil {
		exec.previous.mu.Lock()
		if meta := exec.previous.sessionMeta; meta != nil {
			meta.InputTokens += usage.InputTokens
			meta.OutputTokens += usage.OutputTokens
			meta.CachedInputTokens += usage.CachedInputTokens
			meta.CacheWriteTokens += usage.CacheWriteTokens
		}
		exec.previous.mu.Unlock()
	}
}

func (s *serveServer) executeResponseRunModelSwap(runCtx context.Context, runtime *serveRuntime, run *responseRun, stateful bool, replaceHistory bool, inputMessages []core.Message, llmReq core.Request, sessionID, respID, model string, created int64, options startResponseRunOptions) {
	exec := options.modelSwap
	mgr := s.ensureResponseRuns()
	if exec == nil || !exec.plan.enabled {
		return
	}
	runCtx = modelswap.WithSwitch(runCtx, exec.plan.record)
	appendProgress := func(stage, message string) {
		marker := modelSwapMarker(exec.plan, runtime, "", "")
		marker.ToModel, marker.ToEffort = exec.plan.record.Final(marker.ToModel, marker.ToEffort)
		if stage == "complete" {
			marker.ToProvider = runtimeProviderKey(runtime)
		}
		_ = run.appendEvent("response.model_swap.progress", modelswap.ProgressPayload(stage, message, marker))
	}
	continuationID := func() string {
		owner := runtime
		if exec.rolledBack && exec.previous != nil {
			owner = exec.previous
		}
		return s.responseRunContinuationID(runCtx, owner, sessionID, respID)
	}
	failRun := func(errType string, err error) {
		message := "model swap failed"
		if err != nil {
			message = err.Error()
		}
		hadSubscribers, failErr := run.fail(map[string]any{
			"response": exec.terminalResponse(continuationID(), model, created, "failed"),
			"error": map[string]any{
				"message": message,
				"type":    errType,
			},
		}, errType, message)
		if options.uiSession {
			switch {
			case hadSubscribers:
				runtime.clearLastUIRunError()
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
				runtime.clearLastUIRunError()
			default:
				runtime.setLastUIRunError(message)
			}
		}
		if failErr != nil {
			_ = failErr
		}
	}
	failRunForError := func(err error) {
		if responseRunTimedOut(runCtx) {
			failRun("timeout_error", errors.New(responseRunTimeoutMessage(s.responseTimeout())))
			return
		}
		failRun("invalid_request_error", err)
	}
	// finishStopped ends a turn stopped by timeout or cancellation; the switch
	// itself survives only if the target had begun answering.
	finishStopped := func(err error, responded bool, strategy string) bool {
		timedOut, stopped := responseRunTimedOut(runCtx), run.stopRequested()
		if !timedOut && !stopped && !modelswap.Stopped(err) {
			return false
		}
		status := core.ModelSwapFailed
		if stopped && !timedOut {
			status = core.ModelSwapCancelled
		}
		s.settleStoppedModelSwap(runCtx, sessionID, exec, runtime, responded, status, strategy)
		if timedOut {
			failRun("timeout_error", errors.New(responseRunTimeoutMessage(s.responseTimeout())))
			return true
		}
		cancelled, _ := run.finishCancelled(map[string]any{
			"response": exec.terminalResponse(continuationID(), model, created, "cancelled"),
		})
		if !cancelled { // Nobody stopped the turn: the provider or the server gave up.
			failRun(responseRunErrorType(err), err)
		} else if options.uiSession {
			runtime.clearLastUIRunError()
		}
		return true
	}

	completeSwap := func(strategy string, result serveRunResult) {
		if err := s.commitModelSwap(runCtx, sessionID, exec, strategy); err != nil {
			appendProgress("failed", fmt.Sprintf("Model swap failed; restored %s.", exec.plan.previousLabel()))
			failRun("server_error", errServeSessionPersistence)
			return
		}
		if options.uiSession {
			runtime.clearLastUIRunError()
		}
		if options.resetResponseIDsOnSuccess {
			s.unregisterSessionResponseIDs(sessionID)
		}
		finalModel, finalEffort := exec.plan.record.Final(model, strings.TrimSpace(exec.plan.requestedEffort))
		appendProgress("complete", fmt.Sprintf("Continuing on %s.", modelswap.Label(runtimeProviderKey(runtime), finalModel)))
		completeResponse := map[string]any{
			"id":               continuationID(),
			"object":           "response",
			"created":          created,
			"model":            finalModel,
			"provider":         runtimeProviderKey(runtime),
			"reasoning_effort": finalEffort,
			"status":           "completed",
			"usage":            usagePayload(result.Usage),
			"session_usage":    usagePayload(result.SessionUsage),
			"context_usage":    result.ContextUsage,
			// The client tool calls this response stopped on; authoritative even when empty.
			"pending_client_calls": wire.PendingClientCallsPayload(result.PendingClientCalls()),
		}
		if err := run.complete(map[string]any{"response": completeResponse}, result.Usage, result.SessionUsage); err == nil {
			s.scheduleAutoTitle(sessionID, runtime.selection().Key)
		}
	}

	appendProgress("naive_start", exec.plan.startMessage(runtime))
	visible, responded := false, false
	streamState := &responseRunStreamState{}
	result, err := runtime.RunWithEventsAndStart(runCtx, true, false, inputMessages, llmReq, func() {
		mgr.setActiveRun(sessionID, respID)
	}, func(ev core.Event) error {
		visible = visible || modelswap.VisibleOutput(ev)
		responded = responded || modelswap.Responded(ev)
		return s.appendResponseRunEvent(runtime, run, streamState, ev)
	})
	if err == nil {
		completeSwap("naive", result)
		return
	}

	if finishStopped(err, responded, "naive") {
		return
	}
	if exec.tookEffect() {
		failRun(responseRunErrorType(err), errors.Join(err, s.commitModelSwap(runCtx, sessionID, exec, "naive")))
		return
	}

	if visible || !exec.plan.fallbackHandover || !exec.plan.record.Recorded() || !isModelSwapFallbackEligible(err) {
		exec.markRolledBack()
		s.restoreModelSwapRollback(runCtx, sessionID, exec, runtime, "failed", "naive")
		appendProgress("failed", fmt.Sprintf("Model swap failed; restored %s.", exec.plan.previousLabel()))
		failRun(responseRunErrorType(err), err)
		return
	}

	appendProgress("handover_start", fmt.Sprintf("Naive continuation failed; preparing handover from %s…", exec.plan.previousLabel()))
	handover, handoverErr := s.runModelSwapHandover(runCtx, sessionID, exec)
	if handoverErr != nil && finishStopped(handoverErr, false, "handover") {
		return
	}
	if handoverErr != nil {
		exec.markRolledBack()
		s.restoreModelSwapRollback(runCtx, sessionID, exec, runtime, "failed", "handover")
		appendProgress("failed", fmt.Sprintf("Model swap failed; restored %s.", exec.plan.previousLabel()))
		failRunForError(modelswap.CombinedError(err, handoverErr))
		return
	}

	appendProgress("handover_done", fmt.Sprintf("Handover ready; retrying on %s…", exec.plan.targetLabel(runtime)))
	fallbackInput := exec.beginHandover(runtime, handover)
	streamState = &responseRunStreamState{thought: streamState.thought.Continue()}
	retryResponded := false
	result, retryErr := runtime.RunWithEventsAndStart(runCtx, true, false, fallbackInput, llmReq, func() {
		mgr.setActiveRun(sessionID, respID)
	}, func(ev core.Event) error {
		retryResponded = retryResponded || modelswap.Responded(ev)
		return s.appendResponseRunEvent(runtime, run, streamState, ev)
	})
	if retryErr != nil && finishStopped(retryErr, retryResponded, "handover") {
		return
	}
	if retryErr != nil && exec.tookEffect() {
		failRun(responseRunErrorType(retryErr), errors.Join(retryErr, s.commitModelSwap(runCtx, sessionID, exec, "handover")))
		return
	}
	if retryErr != nil {
		exec.markRolledBack()
		s.restoreModelSwapRollback(runCtx, sessionID, exec, runtime, "failed", "handover")
		appendProgress("failed", fmt.Sprintf("Model swap failed; restored %s.", exec.plan.previousLabel()))
		failRunForError(modelswap.CombinedError(err, retryErr))
		return
	}
	result.Usage.Add(handover.Usage)

	completeSwap("handover", result)
}

func (s *serveServer) settleStoppedSynchronousSwap(ctx context.Context, sessionID string, exec *responseModelSwapExecution, runtime *serveRuntime, responded bool, err error, strategy string) bool {
	if !modelswap.Stopped(err) {
		return false
	}
	status := core.ModelSwapCancelled
	if errors.Is(err, context.DeadlineExceeded) {
		status = core.ModelSwapFailed
	}
	s.settleStoppedModelSwap(ctx, sessionID, exec, runtime, responded, status, strategy)
	return true
}

func (s *serveServer) runResponseWithModelSwapFallback(ctx context.Context, runtime *serveRuntime, stateful bool, replaceHistory bool, inputMessages []core.Message, llmReq core.Request, sessionID string, exec *responseModelSwapExecution) (serveRunResult, string, error) {
	if exec == nil || !exec.plan.enabled {
		result, err := runtime.Run(ctx, stateful, replaceHistory, inputMessages, llmReq)
		return result, "", err
	}
	ctx = modelswap.WithSwitch(ctx, exec.plan.record)
	visible, responded := false, false
	result, err := runtime.RunWithEvents(ctx, true, false, inputMessages, llmReq, func(ev core.Event) error {
		visible = visible || modelswap.VisibleOutput(ev)
		responded = responded || modelswap.Responded(ev)
		return nil
	})
	if s.settleStoppedSynchronousSwap(ctx, sessionID, exec, runtime, responded, err, "naive") {
		return serveRunResult{}, "", err
	}
	if err == nil || exec.tookEffect() {
		if commitErr := s.commitModelSwap(ctx, sessionID, exec, "naive"); commitErr != nil {
			return serveRunResult{}, "", commitErr
		}
		return result, "naive", err
	}
	if visible || !exec.plan.fallbackHandover || !exec.plan.record.Recorded() || !isModelSwapFallbackEligible(err) {
		exec.markRolledBack()
		s.restoreModelSwapRollback(ctx, sessionID, exec, runtime, "failed", "naive")
		return serveRunResult{}, "", err
	}

	handover, handoverErr := s.runModelSwapHandover(ctx, sessionID, exec)
	if s.settleStoppedSynchronousSwap(ctx, sessionID, exec, runtime, false, handoverErr, "handover") {
		return serveRunResult{}, "", handoverErr
	}
	if handoverErr != nil {
		exec.markRolledBack()
		s.restoreModelSwapRollback(ctx, sessionID, exec, runtime, "failed", "handover")
		return serveRunResult{}, "", modelswap.CombinedError(err, handoverErr)
	}
	fallbackInput := exec.beginHandover(runtime, handover)
	retryResponded := false
	result, retryErr := runtime.RunWithEvents(ctx, true, false, fallbackInput, llmReq, func(ev core.Event) error {
		retryResponded = retryResponded || modelswap.Responded(ev)
		return nil
	})
	if s.settleStoppedSynchronousSwap(ctx, sessionID, exec, runtime, retryResponded, retryErr, "handover") {
		return serveRunResult{}, "", modelswap.CombinedError(err, retryErr)
	}
	if retryErr != nil && exec.tookEffect() {
		return serveRunResult{}, "", errors.Join(retryErr, s.commitModelSwap(ctx, sessionID, exec, "handover"))
	}
	if retryErr != nil {
		exec.markRolledBack()
		s.restoreModelSwapRollback(ctx, sessionID, exec, runtime, "failed", "handover")
		return serveRunResult{}, "", modelswap.CombinedError(err, retryErr)
	}
	result.Usage.Add(handover.Usage)
	if err := s.commitModelSwap(ctx, sessionID, exec, "handover"); err != nil {
		return serveRunResult{}, "", err
	}
	return result, "handover", nil
}
