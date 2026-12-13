package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestDefaultToolRegistryExaMCPSearchKeepsDefaultJinaReader(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "exa_mcp"
	cfg.Search.FetchProvider = "jina"

	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get(core.ReadURLToolName)
	if !ok {
		t.Fatalf("read_url tool not registered")
	}
	readURLTool, ok := tool.(*llm.ReadURLTool)
	if !ok {
		t.Fatalf("read_url tool is %T, want *llm.ReadURLTool", tool)
	}
	if readURLToolHasFetcher(readURLTool) {
		t.Fatalf("read_url unexpectedly has a custom fetcher; want default Jina reader")
	}
}

func TestDefaultToolRegistryCanUseExaMCPForFetch(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "duckduckgo"
	cfg.Search.FetchProvider = "exa_mcp"

	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get(core.ReadURLToolName)
	if !ok {
		t.Fatalf("read_url tool not registered")
	}
	readURLTool, ok := tool.(*llm.ReadURLTool)
	if !ok {
		t.Fatalf("read_url tool is %T, want *llm.ReadURLTool", tool)
	}
	if !readURLToolHasFetcher(readURLTool) {
		t.Fatalf("read_url does not have a custom fetcher; want Exa MCP fetcher")
	}
}

func TestDefaultToolRegistryCanDisableFetch(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "duckduckgo"
	cfg.Search.FetchProvider = "none"

	registry := DefaultToolRegistry(cfg)
	if _, ok := registry.Get(core.ReadURLToolName); ok {
		t.Fatalf("read_url tool registered with fetch_provider none")
	}
}

func readURLToolHasFetcher(tool *llm.ReadURLTool) bool {
	v := reflect.ValueOf(tool).Elem().FieldByName("fetcher")
	return !v.IsNil()
}

func TestDefaultToolRegistrySearchFallbackOnlyForAbsentCredentials(t *testing.T) {
	t.Setenv("BRAVE_API_KEY", "")
	cfg := &config.Config{}
	cfg.Search.Provider = "brave"
	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get("web_search")
	if !ok {
		t.Fatal("search tool absent")
	}
	// Match the existing reader wiring tests without issuing a real search.
	searcher := reflect.ValueOf(tool).Elem().FieldByName("searcher")
	if got := searcher.Elem().Type().String(); got != "*search.DuckDuckGoLite" {
		t.Fatalf("unconfigured searcher = %s", got)
	}
	cfg.Search.Brave.APIKey = "file://" + filepath.Join(t.TempDir(), "missing")
	registry = DefaultToolRegistry(cfg)
	tool, _ = registry.Get("web_search")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"query":""}`)); err == nil || !strings.Contains(err.Error(), "search.brave.api_key") {
		t.Fatalf("configured credential failure must not fall back: %v", err)
	}
}

func TestNewEngineConfiguresStallGuardForFactoryProvider(t *testing.T) {
	cfg := &config.Config{StallGuard: config.StallGuardConfig{Provider: "not-configured", TimeoutMS: 2000, Threshold: 0.2, MaxNudges: 1, Shadow: true}}
	cfg.Search.Provider = "duckduckgo"
	cfg.Providers = map[string]config.ProviderConfig{
		"ollama": {Model: "fixture", ModelConfigs: []config.ProviderModelConfig{
			{ID: "fixture", StallGuard: &config.StallGuardOverride{Enabled: new(true), MaxNudges: new(2)}},
		}},
		"openai": {ModelConfigs: []config.ProviderModelConfig{
			{ID: "gpt-5.2", StallGuard: &config.StallGuardOverride{Enabled: new(true), MaxNudges: new(3)}},
		}},
	}
	provider, err := llm.NewProviderByName(cfg, "ollama", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	keyed, ok := provider.(core.ConfiguredProvider)
	if !ok || keyed.ConfiguredProviderKey() != "ollama" || provider.Name() == "ollama" {
		t.Fatalf("expected factory key separate from provider display name, got %q (%T)", provider.Name(), provider)
	}
	got := NewEngine(provider, cfg).StallGuard()
	if got.Gate != nil || got.Policy == nil || got.Policy(keyed.ConfiguredProviderKey(), "fixture").MaxNudges != 2 || got.Policy(keyed.ConfiguredProviderKey(), "other").MaxNudges != 0 {
		t.Fatal("missing per-model policy, or a gate was wired for an unknown classifier")
	}
	if !got.Policy("ollama", "fixture").Shadow {
		t.Error("lost shared shadow setting")
	}
	if got := got.Policy("openai", "gpt-5.2-high").MaxNudges; got != 3 {
		t.Fatalf("built-in effort variant missed its base model entry: max_nudges=%d", got)
	}
	if defaultOptions := NewEngine(provider, &config.Config{Search: cfg.Search}).StallGuard(); defaultOptions.Policy != nil || defaultOptions.Gate != nil {
		t.Fatal("stall guard enabled by default")
	}
}
