package llm

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestGeminiModelEffortSelection(t *testing.T) {
	for _, tt := range []struct{ id, base, effort string }{
		{"gemini-4-neon-high", "gemini-4-neon", "high"}, {"gemini-4-hydrogen-low", "gemini-4-hydrogen", "low"}, {"gemini-4-neon-xhigh", "gemini-4-neon", "xhigh"}, {"gemini-4-argon-xhigh", "gemini-4-argon-xhigh", ""}, {"future-model-high", "future-model-high", ""},
	} {
		base, effort := BaseModelAndEffortForProvider("gemini", tt.id)
		if base != tt.base || effort != tt.effort {
			t.Errorf("%s -> %s/%s; want %s/%s", tt.id, base, effort, tt.base, tt.effort)
		}
	}
	ids := ExpandWithEffortVariantsForProvider("gemini", []string{"gemini-4-neon", "gemini-4-carbon"})
	if !slices.Contains(ids, "gemini-4-neon-xhigh") || !slices.Contains(ids, "gemini-4-carbon-medium") || slices.Contains(ids, "gemini-4-carbon-xhigh") {
		t.Errorf("expanded IDs: %v", ids)
	}
}

func TestDefaultGeminiProfileEffortCompletion(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {Type: config.ProviderTypeGemini}}}
	if got := GetProviderCompletions("work-h", false, cfg); !slices.Contains(got, "work-high") {
		t.Fatalf("default profile: completions = %v", got)
	}
}
