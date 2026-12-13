package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// compactCached compacts messages during a run, preferring a brief written
// inside the live conversation (compactInline) and falling back to
// env.Compact's isolated summarizer when that fails.
func (c *runCompactionController) compactCached(messages []core.Message) (*CompactionResult, error) {
	return c.compactInlineOr(messages, func() (*CompactionResult, error) {
		return env.Compact(c.ctx, c.engine.provider, c.req.Model, c.systemPrompt, nonSystemMessages(messages), *c.config)
	})
}

func (c *runCompactionController) compactInlineOr(messages []core.Message, fallback func() (*CompactionResult, error)) (*CompactionResult, error) {
	// CLI providers can wait for local tool execution inside Stream. The
	// isolated summary does not expose the main turn's tools or resume state.
	if c.req.Persistent != nil || c.engine.provider.Capabilities().InlineToolLoop {
		return fallback()
	}
	result, inlineUsage, err := c.compactInline(messages)
	if err == nil {
		return result, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || c.ctx.Err() != nil {
		return nil, err
	}
	runtimeoutput.Debug("inline compaction failed; using the isolated summarizer", "error", err)
	result, err = fallback()
	if err != nil {
		return nil, err
	}
	if result != nil {
		result.Usage.Add(inlineUsage)
	}
	return result, nil
}

// rememberTurnRequest keeps the settings sent on the last live turn so a
// compaction between runs can match that request's cached prefix.
func (e *Engine) rememberTurnRequest(req core.Request) {
	if req.Ephemeral {
		return
	}
	req.Messages, req.ApprovalTranscriptPrefix, req.ProviderConversation = nil, nil, nil
	req.Resume, req.LastTurnToolChoice = nil, nil
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	if req.Persistent != nil {
		// A later manual compaction must not reuse a persistent request.
		e.lastTurnRequest = nil
		return
	}
	e.lastTurnRequest = &req
}

// CompactConversation compacts a conversation between runs, as manual
// /compact does. req supplies the session, cache routing ID and the messages
// exactly as the next turn would send them. When this engine's last provider
// request used the same session and cache route, the summary is asked for as
// one more turn on that request's model and settings (tools, tool_choice,
// effort, options), which are what the provider has cached. The provider
// conversation is then reset. Otherwise, or when that brief fails, fallback
// runs. The caller must serialize compaction with normal turns.
func (e *Engine) CompactConversation(ctx context.Context, req core.Request, config CompactionConfig, fallback func() (*CompactionResult, error)) (*CompactionResult, error) {
	e.callbackMu.RLock()
	last := e.lastTurnRequest
	e.callbackMu.RUnlock()
	sessionID := strings.TrimSpace(req.SessionID)
	if last == nil || sessionID == "" || strings.TrimSpace(last.SessionID) != sessionID || last.CacheRoutingID != req.CacheRoutingID {
		return fallback()
	}
	turn := *last
	turn.Messages = req.Messages
	c := &runCompactionController{engine: e, ctx: ctx, req: &turn, cachedTurn: true, config: &config, systemPrompt: firstSystemText(req.Messages)}
	result, err := c.compactInlineOr(req.Messages, fallback)
	if err == nil {
		resetProviderConversation(e.provider)
	}
	return result, err
}

func firstSystemText(messages []core.Message) string {
	for _, msg := range messages {
		if msg.Role == core.RoleSystem {
			return core.CollectTextParts(msg.Parts)
		}
	}
	return ""
}

// compactInline asks for the continuation brief as one more request in the
// live conversation: the same provider, model and cache route, with the brief
// prompt appended. Preserve the scoped tools but strip retrieved passages:
// a brief gets neither authority to call recall nor its full result bodies.
// The isolated summarizer instead drops the tools and routing entirely.
// The returned usage is what a failed attempt still cost.
func (c *runCompactionController) compactInline(messages []core.Message) (*CompactionResult, core.Usage, error) {
	req := *c.req
	req.Resume = nil
	req.Messages = append(append([]core.Message(nil), messages...), core.UserText(CompactionPrompt))
	req.ToolChoice = briefToolChoice(req.ToolChoice)
	req.LastTurnToolChoice = nil
	briefCtx, cancel := context.WithCancel(withoutRecallAdmission(c.ctx))
	defer cancel()
	var projected core.Request
	if c.cachedTurn {
		// Only the schemas actually sent were remembered, not the host placeholders.
		cue := req.ToolChoice.Mode != core.ToolChoiceNone && hasToolNamed(req.Tools, core.SessionSearchToolName) &&
			slices.ContainsFunc(req.Tools, func(s core.ToolSpec) bool {
				return s.Name == core.SessionReadToolName && recallReadHasToolsView(s)
			})
		projected = c.engine.prepareRecallBrief(req, cue)
	} else {
		projected = c.engine.prepareRunProviderRequest(c.ctx, req, c.recall, true)
	}
	stream, err := c.engine.provider.Stream(briefCtx, projected)
	if err != nil {
		resetProviderConversation(c.engine.provider)
		return nil, core.Usage{}, fmt.Errorf("inline compaction stream: %w", err)
	}
	sawToolCall := false
	collected, err := core.CollectTextStream(stream, func(event core.Event) error {
		if event.Type == core.EventAttemptDiscard {
			sawToolCall = false
		}
		if isCompactionToolEvent(event) {
			sawToolCall = true
			if event.ToolResponse != nil {
				// The provider cannot finish until that channel is answered.
				// Abort and close the stream rather than executing the tool.
				return errCompactionBriefUnusable
			}
		}
		return nil
	})
	if err != nil {
		cancel() // Unblock producers waiting on a synchronous tool before closing.
	}
	_ = stream.Close()
	// Whatever happens next, the provider's conversation state must not
	// continue from the brief exchange: apply resets it on success.
	if err != nil {
		resetProviderConversation(c.engine.provider)
		return nil, collected.Usage, fmt.Errorf("inline compaction recv: %w", err)
	}
	brief := continuationBriefFromTextAndReasoning(collected.Text, collected.ReasoningSummary)
	if brief == "" || sawToolCall {
		resetProviderConversation(c.engine.provider)
		return nil, collected.Usage, errCompactionBriefUnusable
	}
	nonSystem := core.SanitizeToolHistory(nonSystemMessages(messages))
	config := *c.config
	if config.InputLimit <= 0 {
		config.InputLimit = env.inputLimitForModel(req.Model)
	}
	prepared := env.PrepareCompactionContext(nonSystem, config, "")
	result := env.CompactionResultFromBriefPrepared(c.systemPrompt, brief, prepared, len(nonSystem), config)
	result.Model = strings.TrimSpace(req.Model)
	result.Usage = collected.Usage
	return result, collected.Usage, nil
}

func isCompactionToolEvent(event core.Event) bool {
	switch event.Type {
	case core.EventToolCall, core.EventDiscoveryCall, core.EventToolExecStart, core.EventToolExecEnd, core.EventToolActivity:
		return true
	}
	return false
}

// briefToolChoice keeps the conversation's tool_choice for a brief request.
// The ChatGPT backend renders tool_choice into the prompt prefix, so "none"
// (or dropping the tools) turns the whole history into a cache miss. A brief
// that attempts a tool call falls back to the isolated summary. Only a forced
// choice is relaxed, since it leaves no room for text.
func briefToolChoice(choice core.ToolChoice) core.ToolChoice {
	switch choice.Mode {
	case core.ToolChoiceRequired, core.ToolChoiceName:
		return core.ToolChoice{Mode: core.ToolChoiceAuto}
	}
	return choice
}
