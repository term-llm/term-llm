package llm

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

func TestAstraModelProfiles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for provider, limit := range map[string]int{"chatgpt": 272000, "openai": 922000} {
		if got := InputLimitForProviderModel(provider, rp.Astra63); got != limit {
			t.Fatalf("%s: %d", provider, got)
		}
		if !SupportsPersistentReasoning(provider, rp.Astra63+"-high") || SupportsReasoningMode(provider, rp.Astra63) || SupportsPersistentReasoning(provider, "gpt-6.2-astra") {
			t.Fatalf("%s wrong mode eligibility", provider)
		}
		if base, effort := BaseModelAndEffortForProvider(provider, rp.Astra63+"-persistent"); base == rp.Astra63 || effort != "" {
			t.Fatal("persistent must not be an effort suffix")
		}
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{provider: {AllowedModels: []string{rp.Astra63}}}}
		models := DiscoveryModelCatalog(cfg, provider, []core.ModelInfo{rp.OpenAIAstra63()})
		if len(models) != 1 || !slices.Equal(models[0].ReasoningModes, []string{"persistent"}) || len(models[0].ReasoningEfforts) != 5 {
			t.Fatalf("lost modes: %+v", models)
		}
	}
	if SupportsPersistentReasoning("openai_compatible", rp.Astra63) || OutputLimitForModel(rp.Astra63) != 128000 {
		t.Fatal("wrong supported model or output limit")
	}
}

func TestAstraPersistentRequiresBaseGrant(t *testing.T) {
	for _, allowed := range []string{rp.Astra63, rp.Astra63 + "-low"} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"openai": {Model: rp.Astra63 + "-low", AllowedModels: []string{allowed}}}}
		p := wrapWithProviderModelPolicy(cfg, "openai", "", rp.NewOpenAIProvider("test", rp.Astra63+"-low"), DefaultRetryConfig()).(*RetryProvider)
		if err := p.checkModel(&core.Request{}); err != nil {
			t.Fatal(err)
		}
		if err := p.checkModel(&core.Request{Persistent: core.NewPersistentTurn()}); (err == nil) != (allowed == rp.Astra63) {
			t.Fatalf("allowlist %s: %v", allowed, err)
		}
	}
}
