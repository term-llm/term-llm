package llm

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestProfileCompletionExactNamePrecedence(t *testing.T) {
	const name = "gemini-proxy-high"
	for _, enabled := range []bool{true, false} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{
			"gemini-proxy": {Type: config.ProviderTypeGemini, Model: "gemini-4-carbon"},
			name:           {Type: config.ProviderTypeGemini, Model: "literal", Enabled: &enabled},
		}}
		got := GetProviderCompletions(name, false, cfg)
		var want []string
		if enabled {
			want = []string{name}
		}
		if !slices.Equal(got, want) {
			t.Errorf("enabled=%t: got %v, want %v", enabled, got, want)
		}
	}
}
