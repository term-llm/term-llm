package bootstrap_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

func TestNamedGeminiCatalogEfforts(t *testing.T) {
	const provider = "team-lab" // normalized from the YAML key below
	const model = "gemini-4-carbon"
	const unknown = "future-high"
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	dir := filepath.Join(home, "term-llm")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	yaml := fmt.Sprintf(`provider_discovery: config
default_provider: Team-lab
providers:
  Team-lab:
    type: gemini
    model: %s
    models: [%s, %s-medium, %s]
`, model, model, model, unknown)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := bootstrap.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bootstrap.RegisterModelLimits(&config.Config{}) })
	if cfg.Providers[provider].Type != config.ProviderTypeGemini {
		t.Fatalf("missing configured Gemini provider %q", provider)
	}
	want := []string{"low", "medium", "high"}
	t.Run("mention", func(t *testing.T) {
		opts := llm.LocalMentionModelOptions(cfg, provider)
		if len(opts) != 2 || opts[0].ID != model || !slices.Equal(opts[0].Efforts, want) || opts[1].ID != unknown || len(opts[1].Efforts) != 0 {
			t.Errorf("unexpected mention options: %+v", opts)
		}
	})
	t.Run("completion", func(t *testing.T) {
		base := provider + ":" + model
		literal := provider + ":" + unknown
		for prefix, want := range map[string][]string{
			base:                   {base, base + "-low", base + "-medium", base + "-high"},
			literal:                {literal},
			provider + ":gemini-4": {base},
		} {
			if got := llm.GetProviderCompletions(prefix, false, cfg); !slices.Equal(got, want) {
				t.Errorf("completion(%q) = %v, want %v", prefix, got, want)
			}
		}
	})
}
