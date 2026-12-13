package llm

import (
	"strings"

	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// Public API models with 1,050,000 total tokens minus 128,000 output = 922,000 input.
func currentOpenAIModelEntries() []ModelEntry {
	astra := rp.OpenAIAstra63()
	return []ModelEntry{
		{ID: astra.ID, InputLimit: astra.InputLimit, OutputLimit: astra.OutputLimit, ReasoningEfforts: astra.ReasoningEfforts},
		{ID: "gpt-6.1-sol", InputLimit: 922_000, OutputLimit: 128_000, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "gpt-6-luna", InputLimit: 922_000, OutputLimit: 128_000, ReasoningEfforts: []string{"none", "low", "medium", "high", "xhigh", "max"}},
	}
}

// PersistentModel is the bare model admitted for one Persistent turn.
const PersistentModel = rp.Astra63

// SupportsPersistentReasoning checks the model family for explicit user requests.
// The ChatGPT adapter also requires a fresh grant from its own account catalog.
// This is not reasoning.mode=pro and must not enable other Responses controls.
func SupportsPersistentReasoning(provider, model string) bool {
	switch resolveProviderType(strings.ToLower(strings.TrimSpace(provider))) {
	case "chatgpt":
		model = strings.TrimSuffix(model, "-fast")
	case "openai":
	default:
		return false
	}
	base, _ := BaseModelAndEffortForProvider(provider, model)
	return base == PersistentModel
}
