package serve

import (
	"context"
	"errors"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

func (p *serveRunPersistence) assistantSnapshot(ctx context.Context, turnIndex int, assistant core.Message) error {
	assistant = tagResponseRunMessage(ctx, assistant, turnIndex)
	if run := responseRunFromContext(ctx); run != nil && run.boundary != nil {
		run.boundary.UpdateAssistant(run.id, assistant)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upsertAssistantLocked(ctx, assistant, false)
	p.commitAnsweredSwitchLocked(ctx, assistant)
	if p.rt.assistantSnapshotCB != nil {
		return p.rt.assistantSnapshotCB(ctx, turnIndex, assistant)
	}
	return nil
}

func (p *serveRunPersistence) responseCompleted(ctx context.Context, turnIndex int, assistant core.Message, metrics core.TurnMetrics) error {
	p.rt.refreshResponseDeadline()
	assistant = tagResponseRunMessage(ctx, assistant, turnIndex)
	if run := responseRunFromContext(ctx); run != nil && run.boundary != nil {
		run.boundary.UpdateAssistant(run.id, assistant)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upsertAssistantLocked(ctx, assistant, true)
	p.commitAnsweredSwitchLocked(ctx, assistant)
	if p.rt.responseCompletedCB != nil {
		return p.rt.responseCompletedCB(ctx, turnIndex, assistant, metrics)
	}
	return nil
}

func (p *serveRunPersistence) turnCompleted(ctx context.Context, turnIndex int, messages []core.Message, metrics core.TurnMetrics) error {
	messages = core.StripEphemeralMessages(messages)
	if len(messages) > 0 && messages[0].Role == core.RoleAssistant {
		p.rt.refreshResponseDeadline()
	}
	for i := range messages {
		messages[i] = tagResponseRunMessage(ctx, messages[i], turnIndex)
	}
	p.commitCompletedTurn(ctx, turnIndex, messages)
	p.rt.persistTurnAccounting(ctx, p.persisted, p.sessionID, messages, metrics)
	if p.rt.turnCompletedCB != nil {
		return p.rt.turnCompletedCB(ctx, turnIndex, messages, metrics)
	}
	return nil
}

func (p *serveRunPersistence) commitCompletedTurn(ctx context.Context, turnIndex int, messages []core.Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAppendResult = appendMessagesResult{}
	appendStart := 0
	if len(messages) > 0 && messages[0].Role == core.RoleAssistant {
		p.upsertAssistantLocked(ctx, messages[0], !p.pendingAssistantTextPersisted)
		p.commitAnsweredSwitchLocked(ctx, messages[0])
		appendStart = 1
	}
	if appendStart < len(messages) {
		p.produced = append(p.produced, messages[appendStart:]...)
		p.updateStateAndAppendLocked(ctx)
	}
	lastDurableID := p.pendingAssistantMsgID
	durableComplete := p.persisted && p.initialPersisted && !p.assistantSnapshotDirty && !p.assistantSnapshotNeedsReconcile
	if appendStart < len(messages) {
		lastDurableID = p.lastAppendResult.LastRowID
		durableComplete = durableComplete && p.lastAppendResult.Complete
	}
	if run := responseRunFromContext(ctx); run != nil {
		run.commitCompletedBoundary(turnIndex, messages, lastDurableID, durableComplete)
	}
	if p.persisted && p.assistantSnapshotDirty && p.pendingAssistantMsgID != 0 {
		p.committedAssistantNeedsReconcile = true
	}
	p.resetPendingAssistantLocked()
	if p.stateful {
		// This is the web's single provider-complete boundary: the turn's stream has
		// returned, so exporting provider state here pairs it with the messages it
		// belongs to instead of reading it while output is in flight.
		p.rt.refreshSideQuestionSnapshot(p.rt.sideQuestionBoundary(p.buildSnapshotLocked(), lastDurableID, durableComplete))
	}
}

var errUsageNotCheckpointed = errors.New("usage checkpoint has no durable session")

// usageCheckpoint makes the spend of a provider-run tool loop durable while the
// loop is still running, so a long delegated run does not read as zero tokens
// until it ends. Only token counters move here: the turn, its tool calls and its
// time are counted once, by turnCompleted, which receives whatever usage no
// checkpoint took.
func (p *serveRunPersistence) usageCheckpoint(ctx context.Context, _ int, usage core.Usage) error {
	rt := p.rt
	if !p.persisted || rt.store == nil || rt.sessionMeta == nil || strings.TrimSpace(p.sessionID) == "" {
		return errUsageNotCheckpointed
	}
	if err := rt.store.UpdateMetrics(ctx, p.sessionID, 0, 0, usage.InputTokens, usage.OutputTokens, usage.CachedInputTokens, usage.CacheWriteTokens); err != nil {
		return err
	}
	rt.sessionMeta.InputTokens += usage.InputTokens
	rt.sessionMeta.OutputTokens += usage.OutputTokens
	rt.sessionMeta.CachedInputTokens += usage.CachedInputTokens
	rt.sessionMeta.CacheWriteTokens += usage.CacheWriteTokens
	rt.recordDurableModelUsage(ctx, p.sessionID, rt.usageModel(), session.ModelUsageMain, usage, 0, 0)
	return nil
}
