package responsesproviders

import (
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/openaiapi"
)

func (*ChatGPTProvider) PersistentLocalClock() bool { return true }
func (*OpenAIProvider) PersistentLocalClock() bool  { return false }

func validatePersistentSelection(req Request, effort string, opts ResponsesOptions) error {
	if req.Persistent != nil {
		if err := core.ValidatePersistentRequest(req); err != nil {
			return err
		}
		return core.ValidatePersistentResponsesOptions(opts)
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "persistent", "disabled":
		return fmt.Errorf("reasoning effort %q is not selectable; persistent reasoning requires an explicit root-turn opt-in", effort)
	}
	return nil
}

func (p *OpenAIProvider) validatePublicPersistent(req Request, model string) error {
	if req.Persistent == nil {
		return nil
	}
	if model != Astra63 || p.endpoint.BaseURL != openaiapi.DefaultBaseURL {
		return fmt.Errorf("persistent reasoning requires %s on the public OpenAI Responses API", Astra63)
	}
	if p.disableEncryptedReasoning {
		return fmt.Errorf("persistent reasoning requires encrypted reasoning replay on the public OpenAI Responses API")
	}
	return nil
}

func configureChatGPTReasoning(dst *ResponsesRequest, req Request, effort string) string {
	if req.Persistent == nil {
		dst.Reasoning = &ResponsesReasoning{Effort: effort, Summary: "auto"}
		return effort
	}
	dst.Persistent = req.Persistent
	dst.Reasoning = &ResponsesReasoning{Effort: "disabled", Summary: "auto"}
	dst.MaxOutputTokens = ClampOutputTokens(req.MaxOutputTokens, dst.Model)
	dst.Messages = withPersistentInstructions(dst.Messages, req.Persistent, core.PersistentClockName)
	return "" // Never persist the wire sentinel as the selected fixed effort.
}

func configureOpenAIPersistent(dst *ResponsesRequest, turn *core.PersistentTurn) {
	dst.Tools = append(dst.Tools, struct {
		Type string `json:"type"`
	}{"clock"})
	dst.Persistent = turn
	dst.Store = boolPtr(false)
	dst.Reasoning = &ResponsesReasoning{Experimental: &responses.ResponsesReasoningExperimental{
		Persistent: &responses.ResponsesPersistentReasoning{Deadline: "24h"},
	}}
	dst.Messages = withPersistentInstructions(dst.Messages, turn, "clock")
}

func withPersistentInstructions(messages []Message, turn *core.PersistentTurn, clock string) []Message {
	// Keep the cutoff stable across the original dispatch, steering, tool
	// results, and compaction. This developer message is request-only.
	text := fmt.Sprintf(
		"Persistent reasoning is active only for the current task. The local hard deadline is %s UTC. Use %s to check the time as needed. Finish as soon as you have the requested result, and provide the best available answer before the deadline. Existing tool, turn and token limits still apply.",
		turn.Deadline().Format(time.RFC3339), clock)
	instruction := Message{Role: core.RoleDeveloper, Parts: []Part{{Type: core.PartText, Text: text}}}
	insertAt := 0
	for insertAt < len(messages) && messages[insertAt].Role == RoleSystem {
		insertAt++
	}
	out := make([]Message, 0, len(messages)+1)
	out = append(out, messages[:insertAt]...)
	out = append(out, instruction)
	return append(out, messages[insertAt:]...)
}

func (p *OpenAIProvider) openAIRequestSelection(req Request) (string, string, ResponsesOptions, error) {
	// Effort precedence: req.ReasoningEffort wins over model suffix, which wins over provider-level effort.
	reqModel, reqEffort := parseOpenAIModelEffort(p.providerName, req.Model)
	model := chooseModel(reqModel, p.model)
	effort := p.effort
	if reqEffort != "" {
		effort = reqEffort
	}
	if v := strings.TrimSpace(req.ReasoningEffort); v != "" {
		effort = v
	}

	responsesOptions := mergeResponsesOptions(p.responsesOptions, req.Responses, req.Ephemeral)
	if err := validatePersistentSelection(req, effort, responsesOptions); err != nil {
		return "", "", ResponsesOptions{}, err
	}
	if err := p.validatePublicPersistent(req, model); err != nil {
		return "", "", ResponsesOptions{}, err
	}
	responsesOptions, err := validateResponsesOptions("openai", model, &responsesOptions, req.Tools)
	return model, effort, responsesOptions, err
}

func configureOpenAIReasoning(responsesReq *ResponsesRequest, req Request, effort string, responsesOptions ResponsesOptions) string {
	if req.Persistent != nil {
		configureOpenAIPersistent(responsesReq, req.Persistent)
		return ""
	}
	responsesReq.Reasoning = &ResponsesReasoning{}
	if !responsesOptions.MultiAgent.Enabled {
		responsesReq.Reasoning.Summary = "auto"
	}
	if effort != "" {
		responsesReq.Reasoning.Effort = effort
	}
	responsesReq.Reasoning.Mode = responsesOptions.ReasoningMode
	responsesReq.Reasoning.Context = responsesOptions.ReasoningContext
	if responsesOptions.MultiAgent.Enabled {
		responsesReq.MultiAgent = &ResponsesMultiAgent{
			Enabled:                true,
			MaxConcurrentSubagents: responsesOptions.MultiAgent.MaxConcurrentSubagents,
		}
		// Multi-agent WebSocket streams require response.inject support. Until
		// that bidirectional protocol is implemented, use the fully supported
		// HTTP/SSE transport for these requests even when WebSocket is configured.
		responsesReq.ForceHTTP = true
		responsesReq.ExtraHeaders = map[string]string{"OpenAI-Beta": "responses_multi_agent=v1"}
	}
	if responsesOptions.PromptCache.Mode != "" || responsesOptions.PromptCache.TTL != "" {
		responsesReq.PromptCacheOptions = &ResponsesPromptCacheOptions{Mode: responsesOptions.PromptCache.Mode, TTL: responsesOptions.PromptCache.TTL}
	}
	if responsesReq.Reasoning.Effort == "" && responsesReq.Reasoning.Summary == "" && responsesReq.Reasoning.Mode == "" && responsesReq.Reasoning.Context == "" {
		responsesReq.Reasoning = nil
	}
	return effort
}
