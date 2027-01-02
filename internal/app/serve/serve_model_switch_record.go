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

	"github.com/term-llm/term-llm/internal/app/serve/modelswap"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

// recordModelSwitch stores and publishes sw's marker right after input, which
// triggered it. The target must not be called if that fails, or the transcript
// would hide which model answered.
func (p *serveRunPersistence) recordModelSwitch(ctx context.Context, sw *modelswap.Switch, input []core.Message) error {
	if sw == nil || sw.Recorded() {
		return nil
	}
	run := responseRunFromContext(ctx)
	msg := tagResponseRunMessage(ctx, sw.Message(run.responseID()), -1)
	p.mu.Lock()
	defer p.mu.Unlock()
	sw.MarkOpened(input, p.inputMessages, p.turnIndex)
	// Input that is not stored yet takes the marker along when it is.
	if p.initialPersisted {
		var commit *session.SwitchCommit
		if sess := sw.Session(); sess != nil {
			commit = &session.SwitchCommit{Session: sess}
		}
		if !p.appendSwitchLocked(ctx, msg, commit) {
			p.rt.history, p.rt.historyPersisted = nil, false
			return runPersistenceError(ctx)
		}
		p.initialAppendedIdx++
	} else if sess := sw.Session(); sess != nil {
		p.switchCommit = &session.SwitchCommit{Session: sess}
	}
	p.inputMessages = append(slices.Clip(p.inputMessages), msg)
	p.initialMessages = append(slices.Clip(p.initialMessages), msg)
	sw.MarkRecorded(p.persisted)
	run.publishModelSwitch(sw)
	return nil
}

// writeSnapshot stores messages as the active context, together with the switch
// that this run's input brought along.
func (p *serveRunPersistence) writeSnapshot(ctx context.Context, messages []core.Message, reset, initial bool) (committed, published bool) {
	committed = p.writeInput(ctx, func(ctx context.Context) bool {
		committed, published = p.rt.persistSnapshotWithInitialBoundaryResult(ctx, p.sessionID, messages, reset, initial)
		return committed
	})
	return committed, published && committed
}

// writeInput runs write, which stores the input, and puts the switch that came
// with the input into effect.
func (p *serveRunPersistence) writeInput(ctx context.Context, write func(context.Context) bool) bool {
	commit := p.switchCommit
	if !write(session.WithSwitchCommit(ctx, commit)) || !p.adoptCommit(ctx, commit) {
		return false
	}
	p.switchCommit = nil
	return true
}

// adoptCommit follows a commit that was just stored. A store that could not
// apply it along with the transcript saves the session now.
func (p *serveRunPersistence) adoptCommit(ctx context.Context, commit *session.SwitchCommit) bool {
	if commit == nil {
		return true
	}
	if !commit.Applied() && p.rt.store.Update(ctx, commit.Session) != nil {
		return false
	}
	p.rt.sessionMeta = commit.Session
	return true
}

// appendSwitchLocked stores a marker and, in the same transaction, the session
// metadata that puts the switch into effect.
func (p *serveRunPersistence) appendSwitchLocked(ctx context.Context, msg core.Message, commit *session.SwitchCommit) bool {
	return p.rt.appendMessagesDetailed(session.WithSwitchCommit(ctx, commit), p.sessionID, []core.Message{msg}, p.turnIndex).Written > 0 && p.adoptCommit(ctx, commit)
}

// resumeHandover reports whether the attempt before a handover already stored
// this run's input. New output then goes after it.
func (p *serveRunPersistence) resumeHandover(ctx context.Context) bool {
	turnIndex, ok := modelswap.FromContext(ctx, p.sessionID).ResumeInput()
	if !ok || !p.persisted {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turnIndex = turnIndex
	p.appendOnlyPersisted, p.initialPersisted, p.initialAppendedIdx = true, true, len(p.initialMessages)
	return true
}

// stageCompactionLocked keeps a compaction made during a switch out of the stored
// conversation, which is still the previous model's, until the switch commits. It
// reports the new context and whether the pending assistant row continues in it.
func (p *serveRunPersistence) stageCompactionLocked(ctx context.Context, sw *modelswap.Switch, result *engine.CompactionResult) (compacted []core.Message, carry bool, err error) {
	limit, openID := len(p.produced), int64(0)
	if p.pendingAssistantIdx >= 0 && p.pendingAssistantMsgID != 0 {
		limit, openID, carry = p.pendingAssistantIdx, p.pendingAssistantMsgID, true
	}
	if !p.flushProducedLocked(ctx, limit) {
		return nil, false, runPersistenceError(ctx)
	}
	var active []session.Message
	for _, msg := range p.buildSnapshotLocked() {
		active = append(active, *session.NewMessage(p.sessionID, msg, -1))
	}
	rows := session.StageCompaction(p.sessionID, active, result)
	if err := sw.StageCompaction(ctx, p.rt.store, rows, openID, result.EnsureCacheRoutingID()); err != nil {
		return nil, false, err
	}
	p.appendOnlyPersisted = true // a snapshot would replace the stored conversation
	return webHistoryMessages(rows), carry, nil
}

// selection can be read without rt.mu while a turn is running. The construction
// fields stay immutable; a committed handover replaces all three together.
func (rt *serveRuntime) selection() modelswap.Runtime {
	if selected := rt.handover.Load(); selected != nil {
		return *selected
	}
	return modelswap.Runtime{Provider: rt.provider, Key: rt.providerKey, Model: rt.defaultModel}
}

func (rt *serveRuntime) activeInterruptModel() string {
	rt.interruptMu.Lock()
	defer rt.interruptMu.Unlock()
	if rt.activeInterrupt != nil {
		return strings.TrimSpace(rt.activeInterrupt.model)
	}
	return ""
}

func (rt *serveRuntime) parentModelState() (modelpolicy.Policy, runpkg.ParentModel) {
	if rt == nil {
		return modelpolicy.Policy{}, runpkg.ParentModel{}
	}
	active, hasHandover := rt.activeInterruptModel(), rt.handover.Load() != nil
	var metaProvider, metaModel string
	if active == "" && !hasHandover && rt.mu.TryLock() {
		if rt.sessionMeta != nil {
			metaProvider, metaModel = rt.sessionMeta.ProviderKey, rt.sessionMeta.Model
		}
		rt.mu.Unlock()
	}
	return rt.modelPolicy, rt.selection().ParentModel(active, metaProvider, metaModel, hasHandover)
}

func (rt *serveRuntime) applyHandover(change engine.RuntimeSwitch) {
	// Publish both halves of the active identity before dispatch. A buffered
	// switch event can arrive too late (or after a subsequent switch).
	rt.interruptMu.Lock()
	if change.Refusal != nil {
		rt.handover.Store(&modelswap.Runtime{Provider: change.TargetProvider, Key: change.Provider, Model: change.Model})
	}
	if active := rt.activeInterrupt; active != nil {
		active.model, active.reasoningEffort = normalizeProviderModelEffort(runtimeProviderKey(rt), change.Model, change.ReasoningEffort)
	}
	rt.interruptMu.Unlock()
	if change.Refusal == nil {
		return
	}
	if manager := rt.mcpManagerSnapshot(); manager != nil {
		manager.SetSamplingProvider(change.TargetProvider, change.Model, rt.yoloEnabled())
	}
}

// Progressive jobs write their own turn rows rather than using serveRunPersistence.
func (rt *serveRuntime) progressiveSwitch(callback engine.RuntimeSwitchCallback) engine.RuntimeSwitchCallback {
	return func(ctx context.Context, change engine.RuntimeSwitch) error {
		if callback != nil {
			if err := callback(ctx, change); err != nil {
				return err
			}
		}
		rt.applyHandover(change)
		return nil
	}
}

// persistRuntimeSwitch records a change of provider, model or effort before
// the next request. Local hosts can supply their own ordered writer.
func (p *serveRunPersistence) persistRuntimeSwitch(cbCtx context.Context, change engine.RuntimeSwitch) (err error) {
	marker := change.ModelSwapMarker(runtimeProviderKey(p.rt))
	if p.rt.platform == "web" || p.rt.platform == "" {
		marker = modelswap.RuntimeMarker(marker)
	}
	msg := tagResponseRunMessage(cbCtx, core.ModelSwapEventMessage(marker), -1)
	p.mu.Lock()
	defer p.mu.Unlock()
	run := responseRunFromContext(cbCtx)
	restore := run.setRushSettings(marker.ToModel, marker.ToEffort)
	defer func() {
		if err != nil {
			restore()
		}
	}()
	opening := modelswap.FromContext(cbCtx, p.sessionID)
	if p.persisted {
		if !p.flushProducedLocked(cbCtx, len(p.produced)) {
			return runPersistenceError(cbCtx)
		}
		commit, err := opening.RuntimeCommit(cbCtx, p.rt.store, p.sessionID, change, marker)
		if err != nil {
			return err
		}
		if !p.appendSwitchLocked(cbCtx, msg, commit) {
			return errors.New("model switch boundary was not durably persisted")
		}
		if commit.Applied() && commit.Opening != nil {
			briefed := opening.BriefingPending()
			opening.Resolve(core.ModelSwapSucceeded, cmp.Or(opening.Marker().Strategy, "naive"))
			p.showCommittedSwitchLocked(cbCtx, opening, len(commit.Context) > 0, briefed)
		}
		p.lastAppendedIdx++
	} else if p.rt.runtimeSwitchCB != nil {
		if err := p.rt.runtimeSwitchCB(cbCtx, change); err != nil {
			return err
		}
	}
	p.rt.applyHandover(change)
	p.rt.stats.mu.Lock()
	p.rt.stats.billingModel = change.Model
	p.rt.stats.mu.Unlock()
	p.produced = append(p.produced, msg)
	p.publishStatefulSnapshotLocked()
	if opening != nil {
		opening.ChangedTo(marker)
	}
	return nil
}

// commitAnsweredSwitchLocked puts the switch into effect together with the
// target's first stored answer, rather than at the end of a turn that may take
// hours. Should that fail, the next stored answer or the end of the turn retries.
func (p *serveRunPersistence) commitAnsweredSwitchLocked(ctx context.Context, answer core.Message) {
	sw := modelswap.FromContext(ctx, p.sessionID)
	if p.pendingAssistantMsgID == 0 || p.assistantSnapshotDirty || p.assistantSnapshotNeedsReconcile || !modelswap.Answers(answer) {
		return
	}
	briefed := sw.BriefingPending()
	committed, opened, err := sw.CommitAnswer(ctx)
	if err != nil {
		log.Printf("[serve] commit model switch for %s: %v", p.sessionID, err)
	}
	if !committed {
		return
	}
	p.showCommittedSwitchLocked(ctx, sw, opened, briefed)
	p.publishStatefulSnapshotLocked()
}

// showCommittedSwitchLocked publishes a switch stored during the turn and mirrors
// it in future snapshots, including a briefing whose input was already stored. opened says
// that its pending context now starts the active one.
func (p *serveRunPersistence) showCommittedSwitchLocked(ctx context.Context, sw *modelswap.Switch, opened, briefed bool) {
	msg, run := tagResponseRunMessage(ctx, sw.Message(""), -1), responseRunFromContext(ctx)
	sw.EndPendingContext()
	p.rt.swapCandidate.Store(false)
	run.publishModelSwitch(sw)
	if opened {
		// A stop that arrives now must not leave the runtime with the old boundary.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		run.invalidateDurableBoundary()
		p.rt.refreshSessionMetaAfterSnapshot(ctx, p.sessionID, nil)
	}
	if briefed {
		p.inputMessages = append(slices.Clip(p.inputMessages), msg)
	} else {
		p.inputMessages = modelswap.ReplaceMarker(p.inputMessages, msg)
	}
}

// runPersistenceError reports a failed write, or the stop that caused it.
func runPersistenceError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errServeSessionPersistence, err)
	}
	return errServeSessionPersistence
}

func (r *responseRun) responseID() string {
	if r == nil {
		return ""
	}
	return r.id
}

// setRushSettings sets what a replacement of this run starts with, and returns a
// function that restores the previous settings.
func (r *responseRun) setRushSettings(model, effort string) (restore func()) {
	if r == nil {
		return func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	previousModel, previousEffort := r.rushRequest.Model, r.rushRequest.ReasoningEffort
	r.rushRequest.Model, r.rushRequest.ReasoningEffort = model, effort
	return func() { r.setRushSettings(previousModel, previousEffort) }
}

// stopRequested reports whether a client asked to stop the run.
func (r *responseRun) stopRequested() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelRequested
}

func (r *responseRun) publishModelSwitch(sw *modelswap.Switch) {
	if r != nil {
		_ = r.appendEvent("response.model_switch", sw.Event(r.id))
	}
}

// saveModelSwitch stores sw's outcome in its marker. With sess, that puts the
// switch into effect. If a failure is going to be retried, it does not count
// against the durability of the run.
func (s *serveServer) saveModelSwitch(ctx context.Context, sessionID string, sw *modelswap.Switch, sess *session.Session, withEstimate, retried bool) (applied bool, err error) {
	msg := tagResponseRunMessage(ctx, sw.Message(responseRunFromContext(ctx).responseID()), -1)
	if s.store == nil || sessionID == "" {
		return false, nil // the marker lives only in the runtime's history
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var saveErr error
	_, err = runResponseRunPersistence(ctx, []core.Message{msg}, func(fence session.ResponseRunFence) (rev int64, err error) {
		rev, applied, saveErr = sw.Save(session.WithResponseRunFence(dbCtx, fence), s.store, msg, sess, withEstimate)
		if retried {
			return rev, nil
		}
		return rev, saveErr
	})
	return applied, cmp.Or(err, saveErr)
}

// settleModelSwitch gives a switch that did not take effect its outcome, and the
// same to changes that the target made during the turn. A switch whose turn never
// became part of the conversation leaves no trace.
func (s *serveServer) settleModelSwitch(ctx context.Context, sessionID string, sw *modelswap.Switch, candidate *serveRuntime, status, strategy string) {
	if !sw.Opened() {
		return
	}
	for _, marker := range sw.AbandonChanges(status) {
		msg := tagResponseRunMessage(ctx, core.ModelSwapEventMessage(marker), -1)
		if err := s.updateSwitchMarker(ctx, sessionID, msg); err != nil {
			log.Printf("[serve] settle model change for %s: %v", sessionID, err)
		}
		showModelSwitch(ctx, candidate, marker, modelswap.EventPayload(marker))
	}
	sw.Resolve(status, strategy)
	s.reportModelSwitch(ctx, sessionID, sw, candidate)
}

// reportModelSwitch stores and publishes the state of a switch that has not
// taken effect.
func (s *serveServer) reportModelSwitch(ctx context.Context, sessionID string, sw *modelswap.Switch, candidate *serveRuntime) {
	if _, err := s.saveModelSwitch(ctx, sessionID, sw, nil, false, false); err != nil {
		log.Printf("[serve] settle model switch for %s: %v", sessionID, err)
	}
	showModelSwitch(ctx, candidate, sw.Marker(), sw.Event(""))
}

func (s *serveServer) updateSwitchMarker(ctx context.Context, sessionID string, msg core.Message) error {
	if s.store == nil || sessionID == "" {
		return nil
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err := runResponseRunPersistence(ctx, []core.Message{msg}, func(fence session.ResponseRunFence) (int64, error) {
		return modelswap.UpdateMarker(session.WithResponseRunFence(dbCtx, fence), s.store, sessionID, msg)
	})
	return err
}

func showModelSwitch(ctx context.Context, candidate *serveRuntime, marker core.ModelSwapMarker, event map[string]any) {
	if candidate != nil {
		candidate.mu.Lock()
		candidate.history = modelswap.ReplaceMarker(candidate.history, tagResponseRunMessage(ctx, core.ModelSwapEventMessage(marker), -1))
		candidate.mu.Unlock()
	}
	if run := responseRunFromContext(ctx); run != nil {
		_ = run.appendEvent("response.model_switch", event)
	}
}

// commitIdleModelSwitch records a switch made between turns and puts it into
// effect by saving sess. The caller holds rt.mu.
func (s *serveServer) commitIdleModelSwitch(ctx context.Context, rt *serveRuntime, sw *modelswap.Switch, sess *session.Session, withEstimate bool) error {
	rev, _, err := sw.BetweenTurns().Save(ctx, s.store, sw.Message(""), sess, withEstimate)
	if err != nil {
		return fmt.Errorf("%w: record model switch: %w", errServeSessionPersistence, err)
	}
	rt.sessionMeta = sess
	// Another process may have written just before the marker. Reload rather than
	// taking that for a write of this process.
	rt.history, rt.historyPersisted = nil, false
	rt.restorePersistedHistory(ctx, sess)
	s.publishEvent(serveEventInput{Type: serveEventSessionTranscriptChanged, SessionID: sess.ID, TranscriptRev: rev, Reason: "model_switch"})
	return nil
}

// keepRecordedSwitches adds the switches in the stored conversation to input,
// if that is the client's own copy about to replace it.
func (rt *serveRuntime) keepRecordedSwitches(ctx context.Context, spec serveRunSpec, sessionID string, input []core.Message) ([]core.Message, error) {
	if !spec.replaceHistory || !spec.persisted {
		return input, nil
	}
	rows, err := rt.store.GetMessages(ctx, sessionID, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: load model switches: %w", errServeSessionPersistence, err)
	}
	return modelswap.KeepMarkers(rows, input), nil
}
