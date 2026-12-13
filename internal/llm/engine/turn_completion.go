package engine

import (
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/restart"
)

// engineTurnCompletion borrows a settled provider attempt and the run-level
// values that its terminal path may advance. It never owns stream cleanup.
type engineTurnCompletion struct {
	ctx                                           context.Context
	send                                          corestream.Sender
	req                                           *core.Request
	attempt, maxTurns                             int
	runID                                         string
	modelSwitchOrdinal, nextTurn                  *int
	forcedChoice                                  *forcedChoiceState
	originalToolChoice                            core.ToolChoice
	originalTools                                 []core.ToolSpec
	turnCallback                                  TurnCompletedCallback
	responseCallback                              ResponseCompletedCallback
	compaction                                    *runCompactionController
	sendDone                                      func() error
	task                                          *restart.Task
	checkpointErr                                 *error
	baseMessageCount                              int
	toolCalls, syncToolCalls                      []core.ToolCall
	syncToolResults                               []core.Message
	textBuilder, reasoningBuilder                 *strings.Builder
	reasoningSummaryParts                         []string
	reasoningItemID, reasoningEncryptedContent    string
	reasoningKind                                 core.ReasoningKind
	providerReplayParts, inlineSyncParts          []core.Part
	turnMetrics                                   core.TurnMetrics
	buildOrderedInlineAssistant                   func([]core.Part) core.Message
	finish                                        finishStatus
	preserveInlineToolOrder, syncToolsExecuted    bool
	inlineToolLoop                                bool
	terminationReason                             string
	stallGuard                                    *stallGuardRunState
	hasFinalAnswer, replayFollowup, briefToolCall bool
	recoveredToolWork                             bool
	recoveryPriorErr, uncommittedPriorErr         error
}

func (e *Engine) completeTextTurn(c *engineTurnCompletion) (bool, error) {
	send, req := c.send, *c.req
	forcedChoice := *c.forcedChoice
	originalToolChoice, originalTools := c.originalToolChoice, c.originalTools
	compaction := c.compaction
	compaction.req = &req
	toolCalls := c.toolCalls
	textBuilder, reasoningBuilder := c.textBuilder, c.reasoningBuilder
	reasoningSummaryParts, reasoningItemID := c.reasoningSummaryParts, c.reasoningItemID
	reasoningEncryptedContent, reasoningKind := c.reasoningEncryptedContent, c.reasoningKind
	providerReplayParts := c.providerReplayParts
	syncToolsExecuted := c.syncToolsExecuted
	recoveredToolWork := c.recoveredToolWork
	recoveryPriorErr, uncommittedPriorErr := c.recoveryPriorErr, c.uncommittedPriorErr
	defer func() {
		*c.req = req
		*c.forcedChoice = forcedChoice
		compaction.req = c.req
	}()
	// A forced tool_choice is satisfied by any tool use: ordinary or inline-sync
	// tool calls, tool work recovered after a stream failure, or a native
	// discovery call (not an ordinary tool call). Spend the force so a later
	// text-only turn is accepted as the answer instead of being re-forced, which
	// streamed the final answer twice and, for native discovery, discarded the
	// discovery and repeated the search. A completed forced retry turn also
	// spends it (the retry is granted once), but a soft-compaction summary turn
	// does not: it ran instead of the owed forced retry, which follows it.
	if len(toolCalls) > 0 || syncToolsExecuted || recoveredToolWork || partsContainDiscoveryCall(providerReplayParts) ||
		(forcedChoice == forcedChoiceRetryNext && !compaction.softActive) {
		forcedChoice = forcedChoiceSpent
	}
	if len(toolCalls) == 0 && !syncToolsExecuted {
		hasContent := textBuilder.Len() > 0 || reasoningBuilder.Len() > 0 || len(reasoningSummaryParts) > 0 || reasoningItemID != "" || reasoningEncryptedContent != "" || len(providerReplayParts) > 0
		if !hasContent && !c.hasFinalAnswer && !compaction.softActive {
			if recoveredToolWork && recoveryPriorErr != nil {
				return true, recoveryPriorErr
			}
			if uncommittedPriorErr != nil {
				return true, uncommittedPriorErr
			}
		}
		// The model ignored a forced tool_choice: retry once, still forced.
		// openProviderTurnStream applies the force to that retry turn.
		if !(req.Persistent != nil && c.hasFinalAnswer) && forcedToolChoiceOffered(originalToolChoice, compaction.recall) && forcedChoice == forcedChoiceUnspent && !compaction.softInjected {
			req.ToolChoice = originalToolChoice
			forcedChoice = forcedChoiceRetryNext
			return true, errEngineTurnAdvance
		}
		var finalMsg core.Message
		if hasContent {
			finalMsg = buildAssistantMessageWithReasoningMetadata(
				textBuilder.String(),
				nil,
				reasoningBuilder.String(),
				reasoningSummaryParts,
				reasoningItemID,
				reasoningEncryptedContent,
				reasoningKind,
			)
			if c.preserveInlineToolOrder && len(c.inlineSyncParts) > 0 {
				finalMsg = c.buildOrderedInlineAssistant(c.inlineSyncParts)
			}
			finalMsg = attachProviderReplayParts(finalMsg, providerReplayParts)
			if compaction.softActive {
				brief := ContinuationBriefFromAssistantMessage(finalMsg)
				if brief != "" && !c.briefToolCall && compaction.config != nil && compaction.softOriginalCount > 0 {
					result := env.CompactionResultFromBriefPrepared(compaction.systemPrompt, brief, compaction.softPrepared, compaction.softOriginalCount, *compaction.config)
					result.Model = strings.TrimSpace(req.Model)
					result.Usage = compaction.softUsage
					if compaction.apply(result) {
						compaction.resetSoft()
						req.Messages = append(req.Messages, core.UserText(ContextContinuationPrompt))
						req.Tools = append([]core.ToolSpec(nil), originalTools...)
						req.ToolChoice = originalToolChoice
						return true, errEngineTurnRetry
					}
				} else if compaction.config != nil {
					if err := send.Send(core.Event{Type: core.EventPhase, Text: PhaseCompactingSummarizeHistory}); err != nil {
						return true, err
					}
					if compaction.applySoftHardFallback(originalTools, originalToolChoice) {
						return true, errEngineTurnRetry
					}
				}
				compaction.restoreSoftFailure(originalTools, originalToolChoice, errCompactionBriefUnusable)
				return true, errEngineTurnRetry
			}
		}
		if compaction.softActive {
			if compaction.config != nil {
				if err := send.Send(core.Event{Type: core.EventPhase, Text: PhaseCompactingSummarizeHistory}); err != nil {
					return true, err
				}
				if compaction.applySoftHardFallback(originalTools, originalToolChoice) {
					return true, errEngineTurnRetry
				}
			}
			compaction.restoreSoftFailure(originalTools, originalToolChoice, errCompactionBriefUnusable)
			return true, errEngineTurnRetry
		}
		return true, e.settleTextResponse(c, &req, finalMsg)
	}

	// If only sync tools were executed (MCP path), decide whether to continue
	return false, nil
}

func (e *Engine) completeSyncTurn(c *engineTurnCompletion) (bool, error) {
	ctx, send, req := c.ctx, c.send, *c.req
	attempt, maxTurns, runID := c.attempt, c.maxTurns, c.runID
	modelSwitchOrdinal, nextTurn := *c.modelSwitchOrdinal, *c.nextTurn
	forcedChoice := *c.forcedChoice
	turnCallback := c.turnCallback
	compaction, sendDone := c.compaction, c.sendDone
	compaction.req = &req
	toolCalls, syncToolCalls, syncToolResults := c.toolCalls, c.syncToolCalls, c.syncToolResults
	textBuilder, reasoningBuilder := c.textBuilder, c.reasoningBuilder
	reasoningSummaryParts, reasoningItemID := c.reasoningSummaryParts, c.reasoningItemID
	reasoningEncryptedContent, reasoningKind := c.reasoningEncryptedContent, c.reasoningKind
	providerReplayParts, inlineSyncParts := c.providerReplayParts, c.inlineSyncParts
	turnMetrics := c.turnMetrics
	buildOrderedInlineAssistant := c.buildOrderedInlineAssistant
	finish := c.finish
	preserveInlineToolOrder := c.preserveInlineToolOrder
	// A rejected finish needs the ordinary bounded follow-up path, even
	// when the provider normally completes its tool loop inline.
	syncToolsExecuted, inlineToolLoop := c.syncToolsExecuted, c.inlineToolLoop && finish != finishRejected
	defer func() {
		*c.req = req
		*c.modelSwitchOrdinal = modelSwitchOrdinal
		*c.nextTurn = nextTurn
		*c.forcedChoice = forcedChoice
		compaction.req = c.req
	}()

	if len(toolCalls) == 0 && syncToolsExecuted {
		// Preserve the provider's streamed text/tool/text ordering. Inline MCP loops
		// (Cursor, Grok, agy) can emit a final assistant segment after one or more
		// tools in the same stream; rebuilding from separate text/tool accumulators
		// moves that final text above the tools when the persisted message replaces
		// live output.
		var assistantMsg core.Message
		if preserveInlineToolOrder && len(inlineSyncParts) > 0 {
			assistantMsg = buildOrderedInlineAssistant(inlineSyncParts)
		} else {
			assistantMsg = buildAssistantMessageWithReasoningMetadata(
				textBuilder.String(),
				e.withToolPreview(syncToolCalls),
				reasoningBuilder.String(),
				reasoningSummaryParts,
				reasoningItemID,
				reasoningEncryptedContent,
				reasoningKind,
			)
		}
		assistantMsg = attachProviderReplayParts(assistantMsg, providerReplayParts)
		compaction.maybeAfterResponse(append([]core.Message{assistantMsg}, syncToolResults...))
		req.Messages = append(req.Messages, assistantMsg)
		req.Messages = append(req.Messages, syncToolResults...)

		// For MCP path, tools already executed synchronously during streaming,
		// so we call turnCallback with the complete turn (assistant + tool results).
		// ResponseCallback was effectively the streaming itself.
		if turnCallback != nil {
			turnMetrics.ToolCalls = len(syncToolCalls)
			turnMessages := []core.Message{assistantMsg}
			turnMessages = append(turnMessages, syncToolResults...)
			cbCtx, cancel := callbackContext(ctx)
			_ = turnCallback(cbCtx, attempt, turnMessages, turnMetrics)
			cancel()
		}

		// Inline-loop providers normally finish after their synchronous tool
		// stream. A dynamically registered tool is the exception: grok-bin
		// deliberately ends the current ACP prompt so the next provider turn can
		// reconnect with the expanded MCP catalogue. claude-bin and grok-bin
		// use the same tool-result flush for queued steering.
		if finish == finishAccepted {
			if err := sendDone(); err != nil {
				return true, err
			}
			return true, nil
		}
		if !inlineToolLoop {
			if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
				return true, err
			}
		}
		if inlineToolLoop {
			pendingTools := e.hasPendingToolSpecs(runID)
			canContinue := attempt < maxTurns-1
			canFlushSteering := pendingTools || e.providerSupportsInlineFlush()
			continued := false
			if pendingTools {
				req.Messages = append(req.Messages, core.UserText(dynamicToolContinuationPrompt))
			}
			if canFlushSteering && canContinue {
				var err error
				continued, err = e.continueWithSteering(ctx, send, &req, turnCallback, attempt, core.Message{}, true, attempt < maxTurns-2, c.stallGuard)
				if err != nil {
					return true, err
				}
			}
			if pendingTools || continued {
				if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
					return true, err
				}
				return true, errEngineTurnAdvance
			}
			if err := sendDone(); err != nil {
				return true, err
			}
			return true, nil
		}
		if attempt == maxTurns-1 {
			e.markSteeringRunNonConsuming()
			return true, turnsExhausted(send, maxTurns)
		}
		req.Messages = rejectedFinishFollowup(req.Messages, c.inlineToolLoop, finish)

		// Check for user steering (MCP sync path).
		if steering := e.drainSteeringForNextTurn(attempt < maxTurns-2); len(steering) > 0 {
			if err := appendTurnSteering(ctx, send, &req, turnCallback, attempt, steering, c.stallGuard); err != nil {
				return true, err
			}
			if !inlineToolLoop {
				if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
					return true, err
				}
			}
		}

		// Continue the loop - provider will receive updated messages on next turn
		return true, errEngineTurnAdvance
	}
	return false, nil
}

func (e *Engine) rejectFinalTurnSteering(attempt, maxTurns int) {
	if attempt == maxTurns-1 {
		e.markSteeringRunNonConsuming()
	}
}

func (e *Engine) completeAsyncTurn(c *engineTurnCompletion) error {
	ctx, send, req := c.ctx, c.send, *c.req
	attempt, maxTurns, runID := c.attempt, c.maxTurns, c.runID
	modelSwitchOrdinal, nextTurn := *c.modelSwitchOrdinal, *c.nextTurn
	forcedChoice := *c.forcedChoice
	turnCallback, responseCallback := c.turnCallback, c.responseCallback
	compaction, sendDone := c.compaction, c.sendDone
	compaction.req = &req
	task, checkpointErr, baseMessageCount := c.task, c.checkpointErr, c.baseMessageCount
	toolCalls := c.toolCalls
	textBuilder, reasoningBuilder := c.textBuilder, c.reasoningBuilder
	reasoningSummaryParts, reasoningItemID := c.reasoningSummaryParts, c.reasoningItemID
	reasoningEncryptedContent, reasoningKind := c.reasoningEncryptedContent, c.reasoningKind
	providerReplayParts := c.providerReplayParts
	turnMetrics := c.turnMetrics
	finish := c.finish
	defer func() {
		*c.req = req
		*c.modelSwitchOrdinal = modelSwitchOrdinal
		*c.nextTurn = nextTurn
		*c.forcedChoice = forcedChoice
		compaction.req = c.req
	}()

	toolCalls = ensureToolCallIDs(toolCalls)
	toolCalls = dedupeToolCalls(toolCalls)

	batch := e.splitAsyncTools(ctx, &req, toolCalls)
	historyCalls := batch.local
	if batch.clientHandoff {
		historyCalls = toolCalls // retain the outstanding client calls in model order
	}
	assistantMsg := buildAssistantMessageWithReasoningMetadata(
		textBuilder.String(),
		e.withToolPreview(historyCalls),
		reasoningBuilder.String(),
		reasoningSummaryParts,
		reasoningItemID,
		reasoningEncryptedContent,
		reasoningKind,
	)
	assistantMsg = attachProviderReplayParts(assistantMsg, providerReplayParts)
	if len(batch.local) > 0 || (req.Persistent == nil && len(assistantMsg.Parts) > 0) {
		compaction.maybeAfterResponse([]core.Message{assistantMsg})
	}

	if len(batch.local) == 0 {
		// Client passthrough: no tool execution or response callback follows.
		if turnCallback != nil && len(assistantMsg.Parts) > 0 {
			cbCtx, cancel := callbackContext(ctx)
			_ = turnCallback(cbCtx, attempt, []core.Message{assistantMsg}, turnMetrics)
			cancel()
		}
		continued, err := e.continueWithSteering(ctx, send, &req, turnCallback, attempt, assistantMsg, attempt < maxTurns-1, attempt < maxTurns-2, c.stallGuard)
		if err != nil {
			return err
		}
		if continued {
			if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
				return err
			}
			return errEngineTurnAdvance
		}
		return sendDone()
	}

	// Execute tools even on the last allotted turn. The assistant call and all
	// tool results must be persisted together before reporting turn_limit;
	// otherwise replay sanitization would discard an orphaned final call.
	e.rejectFinalTurnSteering(attempt, maxTurns)

	// Call responseCallback BEFORE tool execution to persist assistant message
	// This ensures the message is saved even if tool execution fails/crashes
	responseHandled := callResponseCompletedCallback(ctx, responseCallback, attempt, assistantMsg, turnMetrics)
	suspend := task.Pending() && *checkpointErr == nil && (responseHandled || responseCallback == nil)
	registered, failures, err := e.prepareAsyncTools(c, batch, suspend)
	if err != nil {
		return err
	}
	if suspend && len(registered) > 0 {
		// Only registered tools can be resumed. Journal any already answered
		// calls before checkpointing the undispatched part of the batch.
		req.Messages = append(req.Messages, assistantMsg)
		req.Messages = append(req.Messages, failures...)
		c.stallGuard.observeToolResults(failures...)
		if len(failures) > 0 && turnCallback != nil {
			cbCtx, cancel := callbackContext(ctx)
			messages := turnMessagesAfterResponseCallback(responseHandled, assistantMsg, failures)
			err := turnCallback(cbCtx, attempt, messages, core.TurnMetrics{ToolCalls: len(failures)})
			cancel()
			if err != nil {
				return err
			}
		}
		return e.suspend(ctx, req, attempt, registered, false, baseMessageCount, turnMetrics)
	}

	transcriptForApproval := buildApprovalTranscript(req.ApprovalTranscriptPrefix, req.Messages, assistantMsg)
	toolResults, batchFinish, err := e.executeToolCalls(ctx, registered, req.ParallelToolCalls, send, req.Debug, req.DebugRaw, transcriptForApproval)
	if err != nil {
		return err
	}
	toolResults = batch.results(toolResults, failures)
	c.stallGuard.observeToolResults(toolResults...)
	finish = max(finish, batchFinish)

	// Keep server names for execution and guard evidence only.
	if len(req.ToolMap) > 0 {
		for i, msg := range toolResults {
			for _, part := range msg.Parts {
				if part.ToolResult != nil {
					part.ToolResult.Name = batch.local[i].Name
				}
			}
		}
	}
	req.Messages = append(req.Messages, assistantMsg)
	req.Messages = append(req.Messages, toolResults...)
	nextTurn = attempt + 1

	// Call turn completed callback with tool results for incremental persistence
	if turnCallback != nil {
		turnMetrics.ToolCalls = len(batch.local)
		turnMessages := turnMessagesAfterResponseCallback(responseHandled, assistantMsg, toolResults)
		cbCtx, cancel := callbackContext(ctx)
		_ = turnCallback(cbCtx, attempt, turnMessages, turnMetrics)
		cancel()
	}

	// Exit promptly if caller cancelled while tools were executing.
	// Check after the turn callback so in-progress tool results are persisted
	// before we abandon the loop.
	if err := ctx.Err(); err != nil {
		return err
	}

	if finish == finishAccepted || batch.clientHandoff {
		return sendDone()
	}
	if attempt == maxTurns-1 {
		return turnsExhausted(send, maxTurns)
	}
	if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
		return err
	}

	// Check for user steering queued during this turn.
	if steering := e.drainSteeringForNextTurn(attempt < maxTurns-2); len(steering) > 0 {
		if err := appendTurnSteering(ctx, send, &req, turnCallback, attempt, steering, c.stallGuard); err != nil {
			return err
		}
		if err := e.applyPendingRequestModelSwitch(ctx, &req, send, runID, &modelSwitchOrdinal, attempt+1); err != nil {
			return err
		}
	}
	return errEngineTurnAdvance
}

// forcedChoiceState tracks a named (forced) tool_choice across turns of one run.
type forcedChoiceState uint8

const (
	// forcedChoiceUnspent: no tool has been used yet; an ignored force earns one retry.
	forcedChoiceUnspent forcedChoiceState = iota
	// forcedChoiceRetryNext: the force was ignored; the next turn re-applies it.
	forcedChoiceRetryNext
	// forcedChoiceSpent: a tool was used or the retry was made; later turns run auto.
	forcedChoiceSpent
)

func partsContainDiscoveryCall(parts []core.Part) bool {
	for _, part := range parts {
		if part.Type == core.PartDiscoveryCall && part.DiscoveryCall != nil {
			return true
		}
	}
	return false
}
