package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/providers/ollama"
)

func TestShellCompletionSkipsInheritedPprofServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("TERM_LLM_PPROF", fmt.Sprint(listener.Addr().(*net.TCPAddr).Port))

	oldOut := rootCmd.OutOrStdout()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	defer func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(oldOut)
	}()

	if err := executeWithArgs([]string{cobra.ShellCompRequestCmd, "chat", ""}); err != nil {
		t.Fatalf("shell completion with occupied inherited pprof port: %v", err)
	}
	if output := strings.TrimSpace(out.String()); !strings.HasSuffix(output, ":0") {
		t.Fatalf("shell completion produced no trailing default directive: %q", out.String())
	}
}

func TestShellCompletionOffersEffortsForNamedAnthropicProvider(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Cleanup(func() { registerModelLimits(&config.Config{}) })
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const yaml = `providers:
  anthropic-work:
    type: anthropic
    api_key: sk-test
    model: claude-haiku-5-5
    models: [claude-haiku-5-5]
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	oldOut := rootCmd.OutOrStdout()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(oldOut)
	})

	const model = "anthropic-work:claude-haiku-5-5"
	if err := executeWithArgs([]string{cobra.ShellCompRequestCmd, "ask", "-p", model}); err != nil {
		t.Fatal(err)
	}
	want := []string{model, model + "-low", model + "-medium", model + "-high", model + "-xhigh", model + "-max", ":6"}
	if got := strings.Fields(out.String()); !slices.Equal(got, want) {
		t.Fatalf("completion = %v, want %v", got, want)
	}
}

func TestRefreshAgyBinCompletionCache(t *testing.T) {
	original := refreshAgyBinModelsForCompletion
	t.Cleanup(func() { refreshAgyBinModelsForCompletion = original })

	var calls int
	var gotModel string
	var gotEnv map[string]string
	var gotRoot string
	refreshAgyBinModelsForCompletion = func(ctx context.Context, pc config.ProviderConfig) error {
		calls++
		gotModel, gotEnv, gotRoot = pc.Model, pc.Env, pc.ProxyBinding
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	legacy := false
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"my-agy": {
			Type:  config.ProviderTypeAgyBin,
			Safe:  &legacy,
			Model: "gemini-3.8-flash-high",
			Env:   map[string]string{"AGY_TEST": "value"},
		},
		"proxy-agy": {
			Type:         config.ProviderTypeAgyBin,
			ProxyBinding: "https://proxy.example.test/agy",
			Model:        "gemini-3.8-flash-high",
		},
		"pinned-agy": {
			Type:   config.ProviderTypeAgyBin,
			Safe:   &legacy,
			Models: []string{"gemini-custom"},
		},
	}}

	refreshAgyBinCompletionCache("my-agy:gem", cfg)
	if calls != 1 || gotModel != "gemini-3.8-flash-high" || gotEnv["AGY_TEST"] != "value" {
		t.Fatalf("refresh calls/model/env = %d/%q/%v", calls, gotModel, gotEnv)
	}

	// Preserve the binding even without an environment marker.
	refreshAgyBinCompletionCache("proxy-agy:", cfg)
	if calls != 2 || gotRoot != cfg.Providers["proxy-agy"].ProxyBinding {
		t.Fatalf("proxy-bound agy-bin refresh calls = %d, want 2", calls)
	}

	refreshAgyBinCompletionCache("my-agy", cfg)
	refreshAgyBinCompletionCache("pinned-agy:", cfg)
	refreshAgyBinCompletionCache("openai:gpt", cfg)
	if calls != 2 {
		t.Fatalf("inapplicable completion unexpectedly refreshed: calls = %d", calls)
	}
}

func TestRefreshClaudeBinCompletionCache(t *testing.T) {
	original := refreshClaudeBinModelsForCompletion
	t.Cleanup(func() { refreshClaudeBinModelsForCompletion = original })

	var calls int
	var gotModel string
	refreshClaudeBinModelsForCompletion = func(ctx context.Context, model string, env map[string]string) error {
		calls++
		gotModel = model
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"my-claude":     {Type: config.ProviderTypeClaudeBin, Model: "opus-max"},
		"pinned-claude": {Type: config.ProviderTypeClaudeBin, Models: []string{"opus"}},
	}}

	refreshClaudeBinCompletionCache("my-claude:op", cfg)
	if calls != 1 || gotModel != "opus-max" {
		t.Fatalf("refresh calls/model = %d/%q, want 1/opus-max", calls, gotModel)
	}
	refreshClaudeBinCompletionCache("claude-bin:", nil)
	if calls != 2 || gotModel != "" {
		t.Fatalf("built-in refresh calls/model = %d/%q, want 2/\"\"", calls, gotModel)
	}

	refreshClaudeBinCompletionCache("my-claude", cfg)
	refreshClaudeBinCompletionCache("pinned-claude:", cfg)
	refreshClaudeBinCompletionCache("grok-bin:gro", cfg)
	if calls != 2 {
		t.Fatalf("inapplicable completion unexpectedly refreshed: calls = %d", calls)
	}
}

func TestRefreshGrokBinCompletionCache(t *testing.T) {
	original := refreshGrokBinModelsForCompletion
	t.Cleanup(func() { refreshGrokBinModelsForCompletion = original })

	var calls int
	var gotModel string
	var gotEnv map[string]string
	refreshGrokBinModelsForCompletion = func(ctx context.Context, model string, env map[string]string) error {
		calls++
		gotModel = model
		gotEnv = env
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"my-grok": {
			Type:  config.ProviderTypeGrokBin,
			Model: "grok-4.6",
			Env:   map[string]string{"GROK_AUTH_PATH": "/tmp/auth.json"},
		},
		"pinned-grok": {
			Type:   config.ProviderTypeGrokBin,
			Models: []string{"grok-custom"},
		},
	}}

	refreshGrokBinCompletionCache("my-grok:gro", cfg)
	if calls != 1 || gotModel != "grok-4.6" || gotEnv["GROK_AUTH_PATH"] != "/tmp/auth.json" {
		t.Fatalf("refresh calls/model/env = %d/%q/%v", calls, gotModel, gotEnv)
	}

	refreshGrokBinCompletionCache("grok-bin:", nil)
	if calls != 2 {
		t.Fatalf("built-in grok-bin refresh calls = %d, want 2", calls)
	}

	refreshGrokBinCompletionCache("my-grok", cfg)
	refreshGrokBinCompletionCache("pinned-grok:", cfg)
	refreshGrokBinCompletionCache("openai:gpt", cfg)
	if calls != 2 {
		t.Fatalf("inapplicable completion unexpectedly refreshed: calls = %d", calls)
	}

	// provider_discovery: config never probes a provider it does not enable.
	cfg.ProviderDiscovery = config.ProviderDiscoveryConfig
	refreshProviderCompletionCaches("grok-bin:", cfg)
	if calls != 2 {
		t.Fatalf("refreshed grok-bin, which provider_discovery does not enable: calls = %d", calls)
	}
	refreshProviderCompletionCaches("my-grok:gro", cfg)
	if calls != 3 {
		t.Fatalf("declared my-grok refresh calls = %d, want 3", calls)
	}
}

func TestRefreshZenCompletionCache(t *testing.T) {
	original := refreshZenModelsForCompletion
	t.Cleanup(func() { refreshZenModelsForCompletion = original })

	var calls int
	var gotAPIKey, gotModel string
	refreshZenModelsForCompletion = func(ctx context.Context, apiKey, model string) error {
		calls++
		gotAPIKey = apiKey
		gotModel = model
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"work-zen": {
			Type:   config.ProviderTypeZen,
			APIKey: "paid-key",
			Model:  "paid-model",
		},
		"pinned-zen": {
			Type:   config.ProviderTypeZen,
			Models: []string{"fixed-model"},
		},
	}}

	refreshZenCompletionCache("work-zen:paid", cfg)
	if calls != 1 || gotAPIKey != "paid-key" || gotModel != "paid-model" {
		t.Fatalf("refresh calls/key/model = %d/%q/%q", calls, gotAPIKey, gotModel)
	}

	refreshZenCompletionCache("zen:", nil)
	if calls != 2 {
		t.Fatalf("built-in Zen refresh calls = %d, want 2", calls)
	}

	refreshZenCompletionCache("work-zen", cfg)
	refreshZenCompletionCache("pinned-zen:", cfg)
	refreshZenCompletionCache("openai:gpt", cfg)
	if calls != 2 {
		t.Fatalf("inapplicable completion unexpectedly refreshed: calls = %d", calls)
	}
}

func TestRefreshEndpointCompletionCache(t *testing.T) {
	original := refreshEndpointModelsForCompletion
	t.Cleanup(func() { refreshEndpointModelsForCompletion = original })

	var calls int
	var got config.ProviderConfig
	refreshEndpointModelsForCompletion = func(ctx context.Context, provider string, providerCfg config.ProviderConfig) error {
		if provider != "muse" {
			t.Errorf("refresh selected %q, want muse", provider)
		}
		calls++
		got = providerCfg
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"muse": {
			Type:    config.ProviderTypeOpenAI,
			BaseURL: "https://api.meta.ai/v1",
			APIKey:  "muse-key",
			Model:   "muse-wonder-full-1.0-contributor",
		},
		"pinned-muse": {
			Type:    config.ProviderTypeOpenAI,
			BaseURL: "https://api.meta.ai/v1",
			Models:  []string{"fixed-model"},
		},
		"openai": {Model: "gpt-5.4"},
	}}

	refreshEndpointCompletionCache("muse:muse-", cfg)
	if calls != 1 || got.BaseURL != "https://api.meta.ai/v1" || got.APIKey != "muse-key" || got.Model != "muse-wonder-full-1.0-contributor" {
		t.Fatalf("refresh calls/cfg = %d/%+v", calls, got)
	}

	// Provider-name stage, pinned model lists, and the public OpenAI
	// catalog never trigger an endpoint fetch.
	for _, toComplete := range []string{"muse", "pinned-muse:", "openai:gpt", "muse-other:"} {
		refreshEndpointCompletionCache(toComplete, cfg)
	}
	if calls != 1 {
		t.Fatalf("unexpected endpoint refreshes: %d", calls)
	}
}

func TestEndpointCompletionUsesLiveEndpointModels(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("OPENAI_ORG_ID", "test-org")
	t.Setenv("OPENAI_PROJECT_ID", "ambient-project")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("requested path = %q, want /v1/models", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Tenant") != "team" ||
			r.Header.Get("OpenAI-Organization") != "test-org" || r.Header.Get("OpenAI-Project") != "configured-project" {
			t.Error("catalog request missing Platform auth or scoped headers")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"muse-live-1"},{"id":"muse-live-2"}]}`)
	}))
	defer server.Close()

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"muse": {
			Type:    config.ProviderTypeOpenAI,
			BaseURL: server.URL + "/v1",
			APIKey:  "test-key",
			Headers: map[string]string{"X-Tenant": "team", "OpenAI-Project": "configured-project", "Authorization": "not-the-key"},
			Model:   "muse-configured",
		},
	}}

	refreshEndpointCompletionCache("muse:", cfg)
	got := llm.GetProviderCompletions("muse:", false, cfg)
	want := []string{"muse:muse-configured", "muse:muse-live-1", "muse:muse-live-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("provider completions = %v, want %v", got, want)
	}
	if got := llm.GetProviderCompletions("muse:gpt", false, cfg); len(got) != 0 {
		t.Fatalf("curated OpenAI models bled into custom endpoint provider: %v", got)
	}
}

func TestOllamaModelCompletionsUseLiveEndpoint(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gateway-key" || r.Header.Get("X-Tenant") != "team" {
			t.Error("Ollama catalog or model detail request missing scoped auth")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"remote-only:latest"},{"name":"remote-vision:latest"}]}`)
		case "/api/show":
			var req struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode show request: %v", err)
				return
			}
			if req.Model == "remote-only:latest" {
				fmt.Fprint(w, `{"capabilities":["completion","thinking"]}`)
			} else {
				fmt.Fprint(w, `{"capabilities":["completion"]}`)
			}
		default:
			t.Errorf("requested unexpected path %q", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"remote": {
			Type:    config.ProviderTypeOllama,
			BaseURL: server.URL,
			APIKey:  "gateway-key",
			Headers: map[string]string{"X-Tenant": "team", "Authorization": "not-the-key"},
			Model:   "remote-only:latest",
		},
	}}

	refreshOllamaCompletionCache("remote:remote-", cfg)
	got := llm.GetProviderCompletions("remote:remote-", false, cfg)
	want := []string{
		"remote:remote-only:latest",
		"remote:remote-only:latest-low",
		"remote:remote-only:latest-medium",
		"remote:remote-only:latest-high",
		"remote:remote-only:latest-xhigh",
		"remote:remote-vision:latest",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("provider completions = %v, want %v", got, want)
	}
	if slices.Contains(got, "remote:qwen2.5-coder:7b") {
		t.Fatalf("provider completions unexpectedly contain static fallback: %v", got)
	}

	wantModels := []string{
		"remote-only:latest",
		"remote-only:latest-low",
		"remote-only:latest-medium",
		"remote-only:latest-high",
		"remote-only:latest-xhigh",
		"remote-vision:latest",
	}
	if gotModels := ollamaModelCompletions("remote", cfg); !slices.Equal(gotModels, wantModels) {
		t.Fatalf("config model completions = %v, want %v", gotModels, wantModels)
	}
	wantProviderEfforts := []string{"remote-high", "remote-low", "remote-medium", "remote-xhigh"}
	if gotProviders := llm.GetProviderCompletions("remote-", false, cfg); !slices.Equal(gotProviders, wantProviderEfforts) {
		t.Fatalf("provider effort completions = %v, want %v", gotProviders, wantProviderEfforts)
	}
	other := cfg.Providers["remote"]
	other.Headers = map[string]string{"X-Tenant": "other-team"}
	cfg.Providers["remote"] = other
	if got := llm.GetProviderCompletions("remote:", false, cfg); !slices.Equal(got, []string{"remote:remote-only:latest"}) {
		t.Fatalf("completion for another tenant leaked model IDs or efforts: %v", got)
	}
}

func TestRefreshOllamaCompletionCacheUsesLongestProviderPrefix(t *testing.T) {
	original := refreshOllamaModelsForCompletion
	t.Cleanup(func() { refreshOllamaModelsForCompletion = original })

	var gotBaseURL string
	refreshOllamaModelsForCompletion = func(_ context.Context, baseURL, _ string, _ ollama.Options) error {
		gotBaseURL = baseURL
		return nil
	}
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"ollama":        {Type: config.ProviderTypeOllama, BaseURL: "http://short.example"},
		"ollama-remote": {Type: config.ProviderTypeOllama, BaseURL: "http://long.example"},
	}}
	refreshOllamaCompletionCache("ollama-remote-high", cfg)
	if gotBaseURL != "http://long.example" {
		t.Fatalf("refreshed base URL = %q, want longest matching provider", gotBaseURL)
	}
}

func TestUsageProviderFlagCompletionIncludesGrok(t *testing.T) {
	completions, directive := UsageProviderFlagCompletion(nil, nil, "gr")
	if !slices.Contains(completions, "grok") {
		t.Fatalf("usage provider completions = %v, want grok", completions)
	}
	if directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("directive = %v, want NoFileComp", directive)
	}
}

func TestProviderFlagCompletionDirectiveFinishesConfiguredEffortProfile(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"cdck_deepseek": {
			Model: "deepseek-ai/DeepSeek-V4-Flash",
			ModelConfigs: []config.ProviderModelConfig{{
				ID:               "deepseek-ai/DeepSeek-V4-Flash",
				ReasoningEfforts: []string{"none", "low", "high", "max"},
			}},
		},
		"claude": {
			Model: "vendor/model",
			ModelConfigs: []config.ProviderModelConfig{{
				ID:               "vendor/model",
				ReasoningEfforts: []string{"bin", "high"},
			}},
		},
	}}

	if got := providerFlagCompletionDirective(cfg, "cdck_deepseek-"); got != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("effort profile directive = %v, want NoFileComp", got)
	}
	wantBare := cobra.ShellCompDirectiveNoFileComp | cobra.ShellCompDirectiveNoSpace
	if got := providerFlagCompletionDirective(cfg, "cdck_deepseek"); got != wantBare {
		t.Fatalf("bare provider directive = %v, want %v", got, wantBare)
	}
	if got := providerFlagCompletionDirective(cfg, "claude-bin"); got != wantBare {
		t.Fatalf("built-in provider collision directive = %v, want %v", got, wantBare)
	}
	if got := providerFlagCompletionDirective(cfg, "cdck_deepseek-unexpected"); got != wantBare {
		t.Fatalf("invalid effort prefix directive = %v, want %v", got, wantBare)
	}
}

func TestProviderFlagCompletionProgressiveSpacing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := refreshClaudeBinModelsForCompletion
	t.Cleanup(func() { refreshClaudeBinModelsForCompletion = original })
	refreshClaudeBinModelsForCompletion = func(context.Context, string, map[string]string) error { return nil }
	for _, tc := range []struct {
		prefix  string
		noSpace bool
	}{
		{"claude-bin:", true},
		{"claude-bin:op", true},
		{"claude-bin:opus", true},
		{"claude-bin:opus-l", false},
		{"claude-bin:opus-low", false},
		{"claude-bin:haiku", false},
		{"openai:gpt-5.4", true},
		{"openai:gpt-5.4-low", false},
	} {
		_, directive := ProviderFlagCompletion(nil, nil, tc.prefix)
		if got := directive&cobra.ShellCompDirectiveNoSpace != 0; got != tc.noSpace {
			t.Errorf("%s: no-space = %v, want %v", tc.prefix, got, tc.noSpace)
		}
	}
}

func TestImageCompletionLoadsNamedProviderConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	text := "default_provider: debug\nimage:\n  provider: janus\nproviders:\n  janus:\n    type: openai_compatible\n    base_url: http://127.0.0.1:8080/v1\n    model: Janus-Pro-1B\n"
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	got, _ := ImageProviderFlagCompletion(nil, nil, "janus")
	if !slices.Contains(got, "janus") {
		t.Fatalf("provider completion = %v", got)
	}
	got, _ = ImageProviderFlagCompletion(nil, nil, "janus:")
	if !slices.Contains(got, "janus:Janus-Pro-1B") {
		t.Fatalf("model completion = %v", got)
	}
	if got := configValueCompletions("image.provider", "janus"); !slices.Contains(got, "janus") {
		t.Fatalf("config completion = %v", got)
	}
}

func TestRefreshAnthropicCompletionCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	original := refreshAnthropicModelsForCompletion
	t.Cleanup(func() { refreshAnthropicModelsForCompletion = original })

	var calls int
	var got config.ProviderConfig
	refreshAnthropicModelsForCompletion = func(ctx context.Context, providerCfg config.ProviderConfig) error {
		calls++
		got = providerCfg
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("completion refresh context has no deadline")
		}
		return nil
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"anthropic":     {APIKey: "sk-test"},
		"gateway":       {Type: config.ProviderTypeAnthropic, BaseURL: "https://gateway.example.com"},
		"pinned-claude": {Type: config.ProviderTypeAnthropic, Models: []string{"fixed"}},
	}}

	refreshAnthropicCompletionCache("anthropic:claude-", cfg)
	if calls != 1 || got.ResolvedAPIKey != "sk-test" {
		t.Fatalf("refresh calls=%d key=%q headers=%v", calls, got.ResolvedAPIKey, got.Headers)
	}

	// A refresh that did not populate the cache is not retried immediately.
	refreshAnthropicCompletionCache("anthropic:claude-o", cfg)
	if calls != 1 {
		t.Fatalf("refresh retried within the retry interval: %d calls", calls)
	}

	// Provider-name stage, custom base URLs, pinned model lists, and other
	// providers never trigger a catalog fetch.
	for _, toComplete := range []string{"anthropic", "gateway:claude", "pinned-claude:", "openai:gpt"} {
		refreshAnthropicCompletionCache(toComplete, cfg)
	}
	if calls != 1 {
		t.Fatalf("unexpected refreshes: %d", calls)
	}

	// An ANTHROPIC_BASE_URL gateway is never refreshed (its catalog is not
	// cached, so a refresh would repeat on every keystroke).
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
	refreshAnthropicCompletionCache("anthropic:claude-", cfg)
	if calls != 1 {
		t.Fatalf("refreshed through ANTHROPIC_BASE_URL gateway: %d", calls)
	}
}

func TestUsageProviderFlagCompletionIncludesOpenRouter(t *testing.T) {
	completions, directive := UsageProviderFlagCompletion(nil, nil, "openr")
	if len(completions) != 1 || completions[0] != "openrouter" {
		t.Fatalf("completions = %v", completions)
	}
	if directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("directive = %v", directive)
	}
}

func TestGeminiCompletionPriming(t *testing.T) {
	old := refreshGeminiModelsForCompletion
	t.Cleanup(func() { refreshGeminiModelsForCompletion = old })
	var calls int
	refreshGeminiModelsForCompletion = func(ctx context.Context, pc config.ProviderConfig) error {
		calls++
		if _, ok := ctx.Deadline(); !ok || pc.BaseURL != "https://gateway.invalid" || pc.APIKey != "file://deferred" || pc.ResolvedAPIKey != "" {
			t.Fatalf("unexpected refresh config/deadline: %+v", pc)
		}
		return fmt.Errorf("offline")
	}
	disabled := false
	cfg := &config.Config{ProviderDiscovery: "config", Providers: map[string]config.ProviderConfig{
		"work":   {Type: config.ProviderTypeGemini, APIKey: "file://deferred", BaseURL: "https://gateway.invalid"},
		"pinned": {Type: config.ProviderTypeGemini, Models: []string{"only"}},
		"off":    {Type: config.ProviderTypeGemini, Enabled: &disabled},
		"other":  {Type: config.ProviderTypeOpenAICompat, Models: []string{"only"}},
	}}
	for _, s := range []string{"work", "work:g", "pinned:", "off:", "other:", "gemini:"} {
		refreshProviderCompletionCaches(s, cfg)
	}
	if calls != 1 {
		t.Fatalf("flag completion refreshed %d times", calls)
	}
	configModelCandidates("work", cfg)
	if calls != 2 {
		t.Fatalf("after config completion: %d refreshes", calls)
	}
}

func TestGeminiConfigCompletionScopesCustomEndpoint(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "ambient-fixture")
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("completion contacted custom endpoint without an explicit discovery key")
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"work": {Type: config.ProviderTypeGemini, BaseURL: server.URL, Model: "configured-model"},
	}}
	if err := cfg.ResolveProviderCredentials("work"); err != nil {
		t.Fatal(err)
	}
	if got := configModelCandidates("work", cfg); !slices.Equal(got, []string{"configured-model"}) {
		t.Fatalf("local completion = %v", got)
	}
}

func TestCompatibleExactURLDoesNotListOpenAIModels(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("exact chat endpoint unexpectedly triggered catalog request: %s", r.URL)
		http.NotFound(w, r)
	}))
	defer server.Close()
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	for _, kind := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {
			Type: kind, URL: server.URL + "/chat", APIKey: "private-key", Model: "pinned",
			Headers: map[string]string{"X-Tenant": "private"},
		}}}
		refreshEndpointCompletionCache("work:", cfg)
		if got := llm.GetProviderCompletions("work:", false, cfg); !slices.Equal(got, []string{"work:pinned"}) {
			t.Errorf("%s completion = %v", kind, got)
		}
	}
}
