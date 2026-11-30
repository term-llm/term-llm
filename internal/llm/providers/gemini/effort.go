package gemini

import (
	"fmt"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// ReasoningEfforts lists native thinkingLevel values for a base text model.
// Exact IDs from https://ai.google.dev/gemini-api/docs/thinking: names alone
// don't establish support (in particular, Flash generations differ on MINIMAL).
// Gemini 2.5 keeps its existing thinkingBudget path.
func ReasoningEfforts(model string) []string {
	switch model {
	case "gemini-4-neon", "gemini-4-hydrogen":
		return []string{"low", "medium", "high", "xhigh"}
	case "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "gemini-3.7-flash", "gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools":
		return []string{"low", "medium", "high"}
	case "gemini-3.6-flash", "gemini-3.5-flash", "gemini-3.5-flash-lite", "gemini-3.1-flash-lite", "gemini-3-flash-preview":
		return []string{"minimal", "low", "medium", "high"}
	case "gemini-3-pro-preview":
		return []string{"low", "high"}
	default:
		return nil
	}
}

// BaseModelAndEffort strips only a documented portable suffix for this base model.
// The legacy -thinking spelling is not a portable effort.
func BaseModelAndEffort(model string) (base, effort string) {
	if i := strings.LastIndexByte(model, '-'); i >= 0 && slices.Contains(ReasoningEfforts(model[:i]), model[i+1:]) {
		return model[:i], model[i+1:]
	}
	return model, ""
}

func (p *Provider) requestThinking(req core.Request) (model string, config *geminiThinkingAPIConfig, err error) {
	model = core.ChooseModel(req.Model, p.model)
	cfg := p.thinking
	allowTools := p.allowThinkingWithTools
	allowSearch := false
	// Gateway clones supply an authoritative wire level or token budget.
	if !p.fixedRequestConfig {
		if strings.TrimSpace(req.Model) != "" {
			model, cfg = parseGeminiModelThinking(model)
		}
		allowed := ReasoningEfforts(model)
		effort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort))
		if effort != "" {
			if len(allowed) == 0 {
				return model, nil, fmt.Errorf("Gemini provider has no supported reasoning effort levels for model %s (requested %q)", model, effort)
			}
			if !slices.Contains(allowed, effort) {
				return model, nil, fmt.Errorf("Gemini model %s does not support reasoning effort %q (supported: %s)", model, effort, strings.Join(allowed, ", "))
			}
			cfg = geminiThinkingConfig{explicit: true, level: geminiThinkingLevel(strings.ToUpper(effort))}
		}
		if cfg.explicit {
			// Legacy -thinking can select HIGH for uncatalogued Flash/Pro models
			// in text-only requests. Don't drop that selection to enable tools.
			if len(allowed) == 0 && (req.Search || (len(req.Tools) > 0 && !allowTools)) {
				return model, nil, fmt.Errorf("Gemini provider does not support explicit thinking level %s with tools or Google Search for model %s", cfg.level, model)
			}
			allowTools, allowSearch = true, true
		}
	}
	if (req.Search && !allowSearch) || (len(req.Tools) > 0 && !allowTools) || (cfg.level == "" && cfg.budget == nil) {
		return model, nil, nil
	}
	if cfg.level != "" {
		return model, &geminiThinkingAPIConfig{ThinkingLevel: cfg.level}, nil
	}
	return model, &geminiThinkingAPIConfig{ThinkingBudget: cfg.budget}, nil
}
