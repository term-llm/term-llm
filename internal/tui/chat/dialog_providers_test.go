package chat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

func TestGetAvailableProviders_FiltersProviderAllowedModels(t *testing.T) {
	previous := providerHasLocalCredentials
	providerHasLocalCredentials = func(string) bool { return false }
	t.Cleanup(func() { providerHasLocalCredentials = previous })
	llm.RegisterConfigReasoningEfforts([]llm.ConfigModelReasoningEfforts{
		{Provider: "corp", Model: "upstream/model", Efforts: []string{"low", "high"}},
		{Provider: "corp", Model: "friendly", Efforts: []string{"low", "high"}},
	})
	t.Cleanup(func() { llm.RegisterConfigReasoningEfforts(nil) })

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"corp": {
		Type:          config.ProviderTypeOpenAICompat,
		Model:         "friendly",
		Models:        []string{"friendly", "blocked"},
		AllowedModels: []string{"upstream/model-high"},
		ModelConfigs: []config.ProviderModelConfig{{
			ID: "upstream/model", Alias: "friendly", ReasoningEfforts: []string{"low", "high"},
		}},
	}}}
	providers := GetAvailableProviders(cfg)
	if len(providers) != 1 || providers[0].Name != "corp" {
		t.Fatalf("GetAvailableProviders() = %+v, want only corp", providers)
	}
	if want := []string{"friendly-high"}; !slices.Equal(providers[0].Models, want) {
		t.Fatalf("corp models = %v, want %v", providers[0].Models, want)
	}
}

func TestGetAvailableProviders_ListsOnlyConfiguredProviders(t *testing.T) {
	t.Setenv("XAI_API_KEY", "xai-test")
	previous := providerHasLocalCredentials
	providerHasLocalCredentials = func(name string) bool { return name == "copilot" || name == "claude-bin" }
	t.Cleanup(func() { providerHasLocalCredentials = previous })

	enabled, disabled := true, false
	cfg := &config.Config{
		DefaultProvider: "chatgpt",
		Providers: map[string]config.ProviderConfig{
			"openai":    {Enabled: &enabled},
			"anthropic": {Model: "claude-sonnet-4-6", FromDefaults: true}, // schema default only
			"copilot":   {Enabled: &disabled},                             // signed in, but disabled
			"corp-llm":  {Type: config.ProviderTypeOpenAICompat, Models: []string{"m1"}},
			"old-llm":   {Type: config.ProviderTypeOpenAICompat, Models: []string{"m2"}, Enabled: &disabled},
		},
	}

	var got []string
	for _, p := range GetAvailableProviders(cfg) {
		got = append(got, p.Name)
	}
	slices.Sort(got)
	want := []string{"chatgpt", "claude-bin", "corp-llm", "openai", "xai"}
	if !slices.Equal(got, want) {
		t.Fatalf("GetAvailableProviders = %v, want %v", got, want)
	}
}

func TestModelPickerPrimesColdGeminiAlias(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/cold/models" {
			t.Errorf("unexpected picker request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"models":[{"name":"models/live-only","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer server.Close()
	route := func(name string) config.ProviderConfig {
		return config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: server.URL + "/" + name, APIKey: "fixture-key"}
	}
	off, pinned := route("off"), route("pinned")
	disabled := false
	off.Enabled, pinned.Models = &disabled, []string{"only"}
	m := newTestChatModel(false)
	m.config = &config.Config{ProviderDiscovery: "config", Providers: map[string]config.ProviderConfig{
		"cold": route("cold"), "off": off, "pinned": pinned,
	}}
	_, cmd := m.cmdModel(nil)
	if cmd == nil || calls.Load() != 0 || m.dialog.Type() != DialogModelPicker {
		t.Fatal("expected immediate cached picker and async refresh")
	}
	m.dialog.SetQuery("only")
	if rows := m.dialog.filtered; len(rows) != 1 || rows[0].ID != "pinned:only" {
		t.Fatalf("initial picker matches = %v, want just pinned:only", rows)
	}
	msg := cmd()
	m.Update(msg)
	if selected := m.dialog.Selected(); calls.Load() != 1 || m.dialog.query != "only" || selected == nil || selected.ID != "pinned:only" {
		t.Fatalf("calls=%d query=%q selected=%v", calls.Load(), m.dialog.query, selected)
	}
	if !slices.ContainsFunc(m.dialog.filtered, func(item DialogItem) bool { return item.ID == "cold:live-only" }) {
		t.Fatal("refreshed model missing from open picker")
	}
	m.dialog.Close()
	m.Update(msg)
	if m.dialog.IsOpen() {
		t.Fatal("late refresh reopened picker")
	}

	m.openModelPicker()
	// A result from the previous opening must not rebuild this catalog.
	delete(m.config.Providers, "pinned")
	m.Update(msg)
	if !slices.ContainsFunc(m.dialog.filtered, func(item DialogItem) bool { return item.ID == "pinned:only" }) {
		t.Fatal("old refresh rebuilt newly opened picker")
	}
}
