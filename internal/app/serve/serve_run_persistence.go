package serve

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	transcriptstore "github.com/term-llm/term-llm/internal/session/transcript"
)

// serveRunSpec gives the run's durability modes explicit names at construction.
type serveRunSpec struct {
	idleOpeningRowID int64 // Set only when idle compaction and input have committed together.
	stateful         bool
	persisted        bool
	replaceHistory   bool
	batchInitial     bool
}

// serveRunPersistence owns transcript state shared by engine callbacks during
// one runOnce invocation. Its lifetime ends after final reconciliation. It does
// not own the runtime lock, checkout lease, activity reservation, engine stream,
// cancellation, or callback installation/removal.
type serveRunPersistence struct {
	rt                                  *serveRuntime
	sessionID                           string
	turnIndex                           int
	stateful, persisted, replaceHistory bool
	batchInitial                        bool
	injectedPlatform                    string

	mu                                                      sync.Mutex
	baseHistory, inputMessages, produced                    []core.Message
	systemPromptInjected                                    bool
	lastAppendedIdx                                         int
	assistantSnapshotDirty, assistantSnapshotNeedsReconcile bool
	pendingAssistantIdx                                     int
	pendingAssistantMsgID                                   int64
	pendingAssistantTextPersisted                           bool
	resetTranscript                                         bool
	appendOnlyPersisted, initialPersisted                   bool
	initialMessages                                         []core.Message
	initialAppendedIdx                                      int
	lastAppendResult                                        appendMessagesResult

	compactionUsageMu sync.Mutex
	compactionUsage   core.Usage
}

func newServeRunPersistence(rt *serveRuntime, sessionID string, turnIndex int, spec serveRunSpec, baseHistory, inputMessages []core.Message, systemPromptInjected bool, injectedPlatform string) *serveRunPersistence {
	p := &serveRunPersistence{rt: rt, sessionID: sessionID, turnIndex: turnIndex, stateful: spec.stateful, persisted: spec.persisted, replaceHistory: spec.replaceHistory, batchInitial: spec.batchInitial, baseHistory: baseHistory, inputMessages: inputMessages, systemPromptInjected: systemPromptInjected, injectedPlatform: injectedPlatform, pendingAssistantIdx: -1}
	p.appendOnlyPersisted = spec.persisted && !spec.replaceHistory && rt.historyPersisted && (!isIdentifiedUserBatch(inputMessages) || spec.batchInitial)
	// Snapshot writes replace the active context; the store keeps a compacted
	// session's archive. Only an explicit fresh-history run owns, and resets, the
	// whole transcript.
	p.resetTranscript = spec.replaceHistory
	if systemPromptInjected {
		p.initialMessages = append(p.initialMessages, core.SystemText(rt.systemPrompt))
	}
	p.initialMessages = append(p.initialMessages, inputMessages...)
	if spec.idleOpeningRowID > 0 {
		p.initialPersisted = true
		p.initialAppendedIdx = len(p.initialMessages)
		p.lastAppendResult = appendMessagesResult{Complete: true, LastRowID: spec.idleOpeningRowID}
	}
	return p
}
func (p *serveRunPersistence) persistPlatformInjectionLocked() {
	if p.injectedPlatform != "" && (p.stateful || p.persisted) {
		p.rt.lastInjectedPlatform = p.injectedPlatform
	}
}
func (p *serveRunPersistence) buildSnapshotLocked() []core.Message {
	out := make([]core.Message, 0, len(p.baseHistory)+len(p.inputMessages)+len(p.produced)+1)
	if p.systemPromptInjected {
		out = append(out, core.SystemText(p.rt.systemPrompt))
	}
	out = append(out, p.baseHistory...)
	out = append(out, p.inputMessages...)
	out = append(out, p.produced...)
	return out
}
func (p *serveRunPersistence) snapshot() []core.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buildSnapshotLocked()
}

func (p *serveRunPersistence) appendOnlyCaughtUpLocked() bool {
	return p.appendOnlyPersisted && p.initialPersisted && p.initialAppendedIdx >= len(p.initialMessages) && p.lastAppendedIdx >= len(p.produced) && !p.assistantSnapshotDirty && !p.assistantSnapshotNeedsReconcile
}
func (p *serveRunPersistence) appendInitialLocked(ctx context.Context) bool {
	if p.initialAppendedIdx >= len(p.initialMessages) {
		p.initialPersisted = true
		return true
	}
	var result appendMessagesResult
	// One batch commits every opening row or none, so a refused turn leaves no
	// partial prefix behind.
	if p.batchInitial || session.SupportsBatchTranscriptWriter(p.rt.store) {
		result = p.rt.appendMessagesBatchDetailed(ctx, p.sessionID, p.initialMessages[p.initialAppendedIdx:], p.turnIndex)
	} else {
		result = p.rt.appendMessagesDetailed(ctx, p.sessionID, p.initialMessages[p.initialAppendedIdx:], p.turnIndex)
	}
	p.lastAppendResult = result
	p.initialAppendedIdx += result.Written
	if p.initialAppendedIdx < len(p.initialMessages) {
		p.appendOnlyPersisted = false
		p.rt.historyPersisted = false
		return false
	}
	p.initialPersisted = true
	return true
}

// persistInitial commits the run's opening messages before provider dispatch.
// It reports false only when that commit failed: the model must not answer a
// turn whose input is not durable. Runs without a store, fresh-history
// replacements and rush handoffs commit their input elsewhere.
func (p *serveRunPersistence) persistInitial(ctx context.Context, replacingExisting bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := responseRunFromContext(ctx)
	recoverUnsent := run != nil && run.recoverUnsent
	if recoverUnsent && (!p.persisted || p.replaceHistory) {
		return false
	}
	if !p.persisted || (p.replaceHistory && replacingExisting) {
		return true
	}
	if recoverUnsent || !p.appendOnlyPersisted {
		ctx = session.WithInitialSteering(ctx, wire.ResponseClientMessageIDs(p.inputMessages), recoverUnsent)
	}
	if p.appendOnlyPersisted {
		return p.appendInitialLocked(ctx)
	}
	// Rush must commit the claimed inputs atomically with the handoff. A
	// snapshot would write the messages without authorizing provider dispatch.
	if rushFromContext(ctx) != nil {
		return true
	}
	return p.writeInitialSnapshotLocked(ctx)
}

// writeInitialSnapshotLocked commits the history and input that precede the
// run. It reports whether they are durable, even if the boundary is unpublished.
func (p *serveRunPersistence) writeInitialSnapshotLocked(ctx context.Context) bool {
	initial := make([]core.Message, 0, len(p.baseHistory)+len(p.inputMessages)+1)
	if p.systemPromptInjected {
		initial = append(initial, core.SystemText(p.rt.systemPrompt))
	}
	initial = append(initial, p.baseHistory...)
	initial = append(initial, p.inputMessages...)
	committed, published := p.rt.persistSnapshotWithInitialBoundaryResult(ctx, p.sessionID, initial, p.resetTranscript, true)
	if committed {
		p.initialAppendedIdx = len(p.initialMessages)
	}
	p.initialPersisted = committed && published
	return committed
}
func (p *serveRunPersistence) updateStateAndAppendLocked(ctx context.Context) {
	if p.stateful {
		snapshot := p.buildSnapshotLocked()
		p.rt.history = snapshot
		p.rt.historyPersisted = false
		p.rt.advanceSideQuestionTranscript(snapshot)
	}
	if p.persisted {
		if p.appendOnlyPersisted {
			if !p.appendInitialLocked(ctx) {
				p.persistPlatformInjectionLocked()
				return
			}
			if p.lastAppendedIdx < len(p.produced) {
				result := p.rt.appendMessagesDetailed(ctx, p.sessionID, p.produced[p.lastAppendedIdx:], p.turnIndex)
				p.lastAppendResult = result
				p.lastAppendedIdx += result.Written
				if p.lastAppendedIdx < len(p.produced) {
					p.appendOnlyPersisted = false
					p.rt.historyPersisted = false
				}
			}
			p.persistPlatformInjectionLocked()
			return
		}
		if !p.initialPersisted {
			p.writeInitialSnapshotLocked(ctx)
		}
		if p.initialPersisted && p.lastAppendedIdx < len(p.produced) {
			result := p.rt.appendMessagesDetailed(ctx, p.sessionID, p.produced[p.lastAppendedIdx:], p.turnIndex)
			p.lastAppendResult = result
			p.lastAppendedIdx += result.Written
		}
	}
	p.persistPlatformInjectionLocked()
}
func (p *serveRunPersistence) upsertAssistantLocked(ctx context.Context, assistant core.Message, finalize bool) {
	if p.pendingAssistantIdx < 0 {
		p.pendingAssistantIdx = len(p.produced)
		p.produced = append(p.produced, assistant)
		p.pendingAssistantTextPersisted = false
	} else {
		p.produced[p.pendingAssistantIdx] = assistant
	}
	p.assistantSnapshotDirty = true
	if p.stateful {
		snapshot := p.buildSnapshotLocked()
		p.rt.history = snapshot
		p.rt.historyPersisted = false
		p.rt.advanceSideQuestionTranscript(snapshot)
	}
	if !p.persisted {
		p.persistPlatformInjectionLocked()
		return
	}
	if p.appendOnlyPersisted {
		if !p.appendInitialLocked(ctx) {
			p.persistPlatformInjectionLocked()
			return
		}
	} else if !p.initialPersisted {
		if p.writeInitialSnapshotLocked(ctx); !p.initialPersisted {
			p.persistPlatformInjectionLocked()
			return
		}
	}
	dbCtx, cancel := inlinePersistContext(ctx, 10*time.Second)
	defer cancel()
	message := session.NewMessage(p.sessionID, assistant, -1)
	message.TurnIndex = p.turnIndex
	if p.pendingAssistantMsgID != 0 {
		message.ID = p.pendingAssistantMsgID
		_, err := runResponseRunPersistence(ctx, []core.Message{assistant}, func(fence session.ResponseRunFence) (int64, error) {
			return transcriptstore.UpdateStreamingMessageWithTranscriptRev(session.WithResponseRunFence(dbCtx, fence), p.rt.store, p.sessionID, message, finalize)
		})
		if err == nil {
			p.assistantSnapshotDirty = false
			if finalize {
				p.pendingAssistantTextPersisted = true
			}
			p.persistPlatformInjectionLocked()
			return
		}
		if !errors.Is(err, session.ErrNotFound) {
			p.assistantSnapshotNeedsReconcile = true
			p.appendOnlyPersisted = false
			p.rt.historyPersisted = false
			log.Printf("[serve] session UpdateMessage failed for %s: %v", p.sessionID, err)
			p.persistPlatformInjectionLocked()
			return
		}
		p.pendingAssistantMsgID = 0
		p.pendingAssistantTextPersisted = false
		message = session.NewMessage(p.sessionID, assistant, -1)
		message.TurnIndex = p.turnIndex
	}
	_, err := runResponseRunPersistence(ctx, []core.Message{assistant}, func(fence session.ResponseRunFence) (int64, error) {
		return transcriptstore.AddMessageWithTranscriptRev(session.WithResponseRunFence(dbCtx, fence), p.rt.store, p.sessionID, message)
	})
	if err != nil {
		p.assistantSnapshotNeedsReconcile = true
		p.appendOnlyPersisted = false
		p.rt.historyPersisted = false
		log.Printf("[serve] session AddMessage failed for %s: %v", p.sessionID, err)
		p.persistPlatformInjectionLocked()
		return
	}
	p.pendingAssistantMsgID = message.ID
	p.pendingAssistantTextPersisted = finalize
	p.assistantSnapshotDirty = false
	if p.pendingAssistantIdx+1 > p.lastAppendedIdx {
		p.lastAppendedIdx = p.pendingAssistantIdx + 1
	}
	p.persistPlatformInjectionLocked()
}
func (p *serveRunPersistence) addCompactionUsage(usage core.Usage) {
	p.compactionUsageMu.Lock()
	p.compactionUsage.Add(usage)
	p.compactionUsageMu.Unlock()
}
func (p *serveRunPersistence) compactionUsageSnapshot() core.Usage {
	p.compactionUsageMu.Lock()
	defer p.compactionUsageMu.Unlock()
	return p.compactionUsage
}

func (p *serveRunPersistence) recordCompactionStats(result *engine.CompactionResult) {
	p.rt.recordHelperStats("compaction", result.Model, result.Usage)
	if p.rt.statsCompactionCB != nil {
		p.rt.statsCompactionCB(result)
	}
}

// Platform callbacks own persistence, but the runtime needs the durable
// boundary identity and must retain the new cache routing ID even if the refresh fails.
func (rt *serveRuntime) refreshPlatformCompactionMeta(ctx context.Context, routingID string) {
	if rt.sessionMeta == nil {
		return
	}
	if rt.store != nil && rt.sessionMeta.ID != "" {
		if refreshed, err := rt.store.Get(ctx, rt.sessionMeta.ID); err == nil && refreshed != nil {
			rt.sessionMeta = refreshed
		}
	}
	rt.sessionMeta.CacheRoutingID = routingID
}

func (p *serveRunPersistence) applyCompaction(cbCtx context.Context, result *engine.CompactionResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if result == nil {
		return nil
	}
	p.recordCompactionStats(result)
	previousCompactionSeq := -1
	previousCompactionCount := 0
	if session.HasCompactionBoundary(p.rt.sessionMeta) {
		previousCompactionSeq = p.rt.sessionMeta.CompactionSeq
		previousCompactionCount = p.rt.sessionMeta.CompactionCount
	}
	var carry bool
	var compacted []core.Message
	if cb := p.rt.compactionCB; cb != nil {
		if err := cb(cbCtx, result); err != nil {
			return err
		}
		p.rt.refreshPlatformCompactionMeta(cbCtx, result.EnsureCacheRoutingID())
		// Platform callbacks persist only durable replacement history. Keep the
		// runtime snapshot durable too; Engine keeps ActiveMessages in its
		// in-flight request and restores ephemeral plan context on later streams.
		compacted = append(compacted, result.NewMessages...)
	} else {
		if p.pendingAssistantIdx >= 0 {
			cbCtx, carry = session.WithPendingAssistant(cbCtx, p.rt.store, p.sessionID, p.pendingAssistantMsgID)
		}
		updated, _, refreshed, err := session.ApplyCompaction(cbCtx, p.rt.store, p.rt.sessionMeta, nil, result)
		if err != nil {
			return err
		}
		if refreshed != nil {
			p.rt.sessionMeta = refreshed
		}
		compacted = make([]core.Message, 0, len(updated))
		for _, msg := range updated {
			compacted = append(compacted, msg.ToLLMMessage())
		}
	}
	if session.HasCompactionBoundary(p.rt.sessionMeta) &&
		(p.rt.sessionMeta.CompactionSeq != previousCompactionSeq || p.rt.sessionMeta.CompactionCount > previousCompactionCount) {
		p.rt.recordPendingCompactionIdentity(p.rt.sessionMeta.CompactionSeq, p.rt.sessionMeta.CompactionCount)
	}
	if !result.Usage.IsZero() {
		p.compactionUsageMu.Lock()
		p.compactionUsage.Add(result.Usage)
		p.compactionUsageMu.Unlock()
	}
	if !result.Usage.BillableCountersZero() && p.rt.store != nil && p.rt.sessionMeta != nil {
		if err := p.rt.store.UpdateMetrics(cbCtx, p.rt.sessionMeta.ID, 0, 0, result.Usage.InputTokens, result.Usage.OutputTokens, result.Usage.CachedInputTokens, result.Usage.CacheWriteTokens); err == nil {
			p.rt.sessionMeta.InputTokens += result.Usage.InputTokens
			p.rt.sessionMeta.OutputTokens += result.Usage.OutputTokens
			p.rt.sessionMeta.CachedInputTokens += result.Usage.CachedInputTokens
			p.rt.sessionMeta.CacheWriteTokens += result.Usage.CacheWriteTokens
			p.rt.recordDurableModelUsage(cbCtx, p.rt.sessionMeta.ID, result.Model, session.ModelUsageCompaction, result.Usage, 1, 0)
		}
	}
	p.baseHistory = compacted
	// The run now continues from a compaction boundary: later writes replace
	// the active tail, never reset the transcript.
	p.resetTranscript = false
	p.inputMessages = nil
	if carry {
		p.produced = []core.Message{p.produced[p.pendingAssistantIdx]}
		p.pendingAssistantIdx = 0
	} else {
		p.produced = nil
		p.pendingAssistantIdx = -1
		p.pendingAssistantMsgID = 0
		p.pendingAssistantTextPersisted = false
	}
	p.lastAppendedIdx = len(p.produced)
	p.initialPersisted = p.persisted
	p.initialAppendedIdx = len(p.initialMessages)
	p.systemPromptInjected = false
	p.assistantSnapshotDirty = false
	p.assistantSnapshotNeedsReconcile = false
	if p.stateful {
		p.rt.history = p.buildSnapshotLocked()
		p.rt.historyPersisted = p.persisted
		// Compaction replaced the transcript any lane branched from.
		p.rt.invalidateSideQuestionSnapshot()
		p.rt.refreshSideQuestionSnapshot(p.rt.sideQuestionReplayBoundary(compacted))
	}
	p.rt.engine.SetContextEstimateBaseline(0, 0)
	p.persistPlatformInjectionLocked()
	return nil
}

func (p *serveRunPersistence) persistRuntimeSwitch(cbCtx context.Context, change engine.RuntimeSwitch) error {
	marker := core.ModelSwapMarker{
		FromProvider: runtimeProviderKey(p.rt),
		FromModel:    change.PreviousModel,
		FromEffort:   change.PreviousReasoningEffort,
		ToProvider:   runtimeProviderKey(p.rt),
		ToModel:      change.Model,
		ToEffort:     change.ReasoningEffort,
		BoundaryID:   change.BoundaryID,
		Status:       "succeeded",
	}
	msg := tagResponseRunMessage(cbCtx, core.ModelSwapEventMessage(marker), -1)
	p.mu.Lock()
	defer p.mu.Unlock()
	markerIndex := len(p.produced)
	p.produced = append(p.produced, msg)
	p.updateStateAndAppendLocked(cbCtx)
	if p.persisted && markerIndex >= p.lastAppendedIdx {
		p.produced = p.produced[:markerIndex]
		if p.stateful {
			p.rt.history = p.buildSnapshotLocked()
		}
		return errors.New("model switch boundary was not durably persisted")
	}
	return nil
}
