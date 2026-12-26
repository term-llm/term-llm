package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSupportedModelListProviderTypesIncludesCLIProviders(t *testing.T) {
	t.Parallel()
	got := SupportedModelListProviderTypes()
	for _, want := range []string{"agy-bin", "claude-bin", "cursor-bin", "grok-bin", "vibe-bin"} {
		if !slices.Contains(got, want) {
			t.Fatalf("supported provider types %v missing %q", got, want)
		}
	}
	if !slices.IsSorted(got) {
		t.Fatalf("supported provider types are not sorted: %v", got)
	}
}

func TestClaudeBinModelListerFallsBackToCuratedList(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	lister := liveCLIBinModelLister{providerName: "claude-bin", list: func(context.Context) ([]core.ModelInfo, error) {
		return nil, errors.New("claude not installed")
	}}
	models, err := lister.ListModels(context.Background())
	must.NoErr(t, err, "ListModels")
	var opus *core.ModelInfo
	for i := range models {
		if models[i].ID == "opus-max" {
			t.Fatal("fallback should collapse effort variants into their base model")
		}
		if models[i].ID == "opus" {
			opus = &models[i]
		}
	}
	if opus == nil || !slices.Contains(opus.ReasoningEfforts, "max") {
		t.Fatalf("fallback opus entry = %+v, want efforts including max", opus)
	}
}

func TestClaudeBinModelListerKeepsFailedProxyListingScoped(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	clibin.RefreshClaudeBinCacheSync([]core.ModelInfo{{ID: "claude-local-only"}})
	failure := errors.New("proxy unavailable")
	lister := liveCLIBinModelLister{providerName: "claude-bin", list: func(context.Context) ([]core.ModelInfo, error) {
		return nil, failure
	}, cached: func() []core.ModelInfo { return nil }}
	if models, err := lister.ListModels(t.Context()); models != nil || !errors.Is(err, failure) {
		t.Fatalf("cold proxy catalog unexpectedly fell back outside its scope: %v, %v", models, err)
	}
	lister.cached = func() []core.ModelInfo { return []core.ModelInfo{{ID: "claude-scoped-only"}} }
	if models, err := lister.ListModels(t.Context()); err != nil || len(models) != 1 || models[0].ID != "claude-scoped-only" {
		t.Fatalf("expected scoped cached catalog: %v, %v", models, err)
	}
}

func TestVibeBinModelListerFallsBackToCuratedList(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	lister := liveCLIBinModelLister{providerName: "vibe-bin", list: func(context.Context) ([]core.ModelInfo, error) {
		return nil, errors.New("vibe-acp not installed")
	}}
	models, err := lister.ListModels(context.Background())
	must.NoErr(t, err, "ListModels")
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	for _, want := range []string{"mistral-large-4-0", "zai-glm-5-3-flash"} {
		if !slices.Contains(ids, want) {
			t.Fatalf("fallback models %v missing %q", ids, want)
		}
	}
}

func TestModelListSupportedTypesIncludesObscurify(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(providerspec.TypeObscurify) {
		t.Fatal("Obscurify.ai should be wired for dynamic model listing")
	}
}

func TestModelListSupportedTypesIncludesSambaNova(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeSambaNova) {
		t.Fatal("SambaNova should be wired for dynamic model listing")
	}
}

func TestModelListSupportedTypesIncludesNearAI(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeNearAI) {
		t.Fatal("NEAR AI should be wired for dynamic model listing")
	}
}

func TestModelListSupportedTypesIncludesOllama(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeOllama) {
		t.Fatal("Ollama should be wired for dynamic model listing")
	}
}

func TestRunModelsQueriesAgyCLIAndCachesCatalog(t *testing.T) {

	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf '%b\n' \
    'gemini-3.8-flash-high\tGemini 3.8 Flash (High)' \
    'gemini-3.8-flash-medium\tGemini 3.8 Flash (Medium)' \
    'gemini-3.8-flash-low\tGemini 3.8 Flash (Low)' \
    'claude-sonnet-4-6\tClaude Sonnet 4.6 (Thinking)' \
    'gpt-oss-120b-medium\tGPT-OSS 120B (Medium)'
  exit 0
fi
exit 1
`
	must.NoErr(t, os.WriteFile(filepath.Join(binDir, "agy"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TERM_LLM_AGY_PROXY_ROOT", "")
	t.Setenv("TERM_LLM_CLI_WIRE_TRACE", "")

	opts := Options{LoadConfig: config.Load}
	oldProvider, oldJSON := opts.Provider, opts.JSON
	opts.Provider, opts.JSON = "agy-bin", true
	t.Cleanup(func() {
		opts.Provider, opts.JSON = oldProvider, oldJSON
	})

	readOut, writeOut, err := os.Pipe()
	must.NoErr(t, err)
	oldStdout := os.Stdout
	os.Stdout = writeOut
	err = opts.Run(nil, nil)
	_ = writeOut.Close()
	os.Stdout = oldStdout
	must.NoErr(t, err, "runModels")
	defer readOut.Close()

	var models []core.ModelInfo
	must.NoErr(t, json.NewDecoder(readOut).Decode(&models), "decode output")
	got := make([]string, 0, len(models))
	for _, model := range models {
		got = append(got, model.ID)
	}
	want := []string{
		"gemini-3.8-flash",
		"claude-sonnet-4-6",
		"gpt-oss-120b",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("listed models = %v, want %v", got, want)
	}
	if !slices.Equal(models[0].ReasoningEfforts, []string{"low", "medium", "high"}) {
		t.Fatalf("gemini-3.8-flash efforts = %v, want [low medium high]", models[0].ReasoningEfforts)
	}
	if len(models[1].ReasoningEfforts) != 0 {
		t.Fatalf("claude-sonnet-4-6 efforts = %v, want none", models[1].ReasoningEfforts)
	}
	if !slices.Equal(models[2].ReasoningEfforts, []string{"medium"}) {
		t.Fatalf("gpt-oss-120b efforts = %v, want [medium]", models[2].ReasoningEfforts)
	}
	cachedInfos := agyacp.CachedModels()
	cached := make([]string, 0, len(cachedInfos))
	for _, model := range cachedInfos {
		cached = append(cached, model.ID)
	}
	if !slices.Equal(cached, want) {
		t.Fatalf("cached safe models = %v, want %v", cached, want)
	}
}

func TestRunModelsQueriesConfiguredOllamaEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ollama-key" || r.Header.Get("X-Gateway-Tenant") != "tenant" {
			http.Error(w, "missing gateway identity", http.StatusUnauthorized)
			t.Errorf("Ollama model request %s lacked the configured gateway identity", r.URL.Path)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"remote-only:latest"},{"name":"embedding:4b"}]}`)
		case "/api/show":
			fmt.Fprint(w, `{"capabilities":["completion"]}`)
		default:
			t.Errorf("requested unexpected path %q", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	configHome := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	configDir := filepath.Join(configHome, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0o755))
	configYAML := fmt.Sprintf("default_provider: ollama\nproviders:\n  ollama:\n    type: ollama\n    base_url: %s\n    api_key: ollama-key\n    headers:\n      X-Gateway-Tenant: tenant\n    model: remote-only:latest\n", server.URL)
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0o600))

	opts := Options{LoadConfig: config.Load}
	oldProvider, oldJSON := opts.Provider, opts.JSON
	opts.Provider, opts.JSON = "ollama", true
	t.Cleanup(func() {
		opts.Provider, opts.JSON = oldProvider, oldJSON
	})

	readOut, writeOut, err := os.Pipe()
	must.NoErr(t, err)
	oldStdout := os.Stdout
	os.Stdout = writeOut
	err = opts.Run(nil, nil)
	_ = writeOut.Close()
	os.Stdout = oldStdout
	must.NoErr(t, err, "runModels")
	var models []core.ModelInfo
	must.NoErr(t, json.NewDecoder(readOut).Decode(&models), "decode output")
	_ = readOut.Close()

	got := make([]string, 0, len(models))
	for _, model := range models {
		got = append(got, model.ID)
	}
	want := []string{"remote-only:latest", "embedding:4b"}
	if !slices.Equal(got, want) {
		t.Fatalf("listed models = %v, want %v", got, want)
	}
	if slices.Contains(got, "qwen2.5-coder:7b") {
		t.Fatalf("listed models unexpectedly contain static fallback: %v", got)
	}
}

func TestWriteModelsEmptyCatalog(t *testing.T) {
	for _, tt := range []struct {
		name   string
		json   bool
		models []core.ModelInfo
		want   string
	}{
		{name: "json", json: true, models: []core.ModelInfo{}, want: "[]"},
		{name: "json nil slice", json: true, want: "[]"},
		{name: "text", want: "No models found."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			readOut, writeOut, err := os.Pipe()
			must.NoErr(t, err)
			defer readOut.Close()

			oldStdout := os.Stdout
			os.Stdout = writeOut
			t.Cleanup(func() {
				os.Stdout = oldStdout
				_ = writeOut.Close()
			})
			opts := Options{JSON: tt.json}
			must.NoErr(t, opts.writeModels(&config.Config{}, "ollama", config.ProviderTypeOllama, tt.models))
			must.NoErr(t, writeOut.Close())

			out, err := io.ReadAll(readOut)
			must.NoErr(t, err)
			if got := strings.TrimSpace(string(out)); got != tt.want {
				t.Fatalf("stdout = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestModelListSupportedTypesIncludesChatGPT(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeChatGPT) {
		t.Fatal("chatgpt should be wired for authenticated dynamic model listing")
	}
}

func TestBuiltinProviderRegistryDescribesListingProviders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		credential config.ProviderCredential
		apiKeyEnv  string
	}{
		{"chatgpt", config.CredentialOAuth, ""},
		{"grok", config.CredentialOAuth, ""},
		{"grok-bin", config.CredentialOAuth, ""},
		{"cursor-bin", config.CredentialOAuth, "CURSOR_API_KEY"},
		{"sambanova", config.CredentialAPIKey, "SAMBANOVA_API_KEY"},
		{"nearai", config.CredentialAPIKey, "NEARAI_API_KEY"},
		{"obscurify", config.CredentialAPIKey, "OBSCURIFY_API_KEY"},
	} {
		spec, ok := config.BuiltinProvider(tc.name)
		if !ok {
			t.Fatalf("%s missing from the provider registry", tc.name)
		}
		if spec.Credential != tc.credential || spec.APIKeyEnv != tc.apiKeyEnv || !spec.ListModels {
			t.Errorf("%s registry entry = %+v, want %s credential, env %q, model listing", tc.name, spec, tc.credential, tc.apiKeyEnv)
		}
	}
}

func TestModelListSupportedTypesIncludesGrok(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeGrok) {
		t.Fatal("grok should be wired for authenticated dynamic model listing")
	}
}

func TestModelListSupportedTypesIncludesGrokBin(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeGrokBin) {
		t.Fatal("grok-bin should be wired for dynamic model listing")
	}
}

func TestModelListSupportedTypesIncludesCursorBin(t *testing.T) {
	t.Parallel()
	if !supportsModelListing(config.ProviderTypeCursorBin) {
		t.Fatal("cursor-bin should be wired for dynamic model listing")
	}
}

func TestChatGPTContextSummary(t *testing.T) {
	t.Parallel()
	got := chatGPTContextSummary(core.ModelInfo{RecommendedContext: 372000, MaxContext: 872000, ConfiguredContext: 600000, InputLimit: 580000})
	want := "[context: 600K selected, 372K recommended, 872K max]"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := chatGPTContextSummary(core.ModelInfo{}); got != "[context: unknown selected, unknown recommended, unknown max]" {
		t.Fatal(got)
	}
}

func TestChatGPTContextReserveSummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		selected, input int
		want            string
	}{
		{"default", 372000, 372000, ""},
		{"unknown", 0, 0, ""},
		{"reserve", 600000, 580000, "Input budget: 580K · Output reserve: 20K"},
		{"capped", 872000, 852000, "Input budget: 852K · Output reserve: 20K"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chatGPTContextReserveSummary(core.ModelInfo{ConfiguredContext: tc.selected, InputLimit: tc.input}); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func runWorkModels(cfg *config.Config) error {
	opts := Options{Provider: "work", LoadConfig: func() (*config.Config, error) { return cfg, nil }}
	return opts.Run(nil, nil)
}

func TestRunGeminiModelsCachesNativeAliasList(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "env-key")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "temporarily offline", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/native/v1beta/models" || r.Header.Get("x-goog-api-key") != "configured-key" || r.Header.Get("Authorization") != "" {
			t.Error("expected native models endpoint with configured Gemini key")
		}
		fmt.Fprint(w, `{"models":[{"name":"models/live-only","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {Type: config.ProviderTypeGemini, BaseURL: server.URL + "/native/v1beta//", APIKey: "configured-key"}}}
	// Passive refreshes share a cooldown, but the explicit models command must
	// still contact the provider and populate the offline catalog.
	if err := llm.RefreshGeminiModelsIfStale(t.Context(), cfg.Providers["work"]); err == nil || calls.Load() != 1 {
		t.Fatalf("automatic refresh: calls=%d err=%v", calls.Load(), err)
	}
	must.NoErr(t, runWorkModels(cfg))
	if got := llm.ModelIDsForConfiguredProvider(cfg, "work"); !slices.Contains(got, "live-only") {
		t.Fatalf("alias offline catalog = %v, missing live-only", got)
	}
}

func TestGeminiModelListerRequiresKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	if _, err := newModelLister("gemini", config.ProviderTypeGemini, config.ProviderConfig{}, false); err == nil || !strings.Contains(err.Error(), "GEMINI_API_KEY") {
		t.Fatalf("missing key error = %v", err)
	}
}

func TestRunGeminiModelsSnapshotsCredential(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "key")
	setKey := func(key string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(key), 0600); err != nil {
			t.Error(err)
		}
	}
	setKey("first")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "first" {
			t.Error("wrong request credential")
		}
		setKey("second")
		fmt.Fprint(w, `{"models":[{"name":"models/first-only","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {Type: config.ProviderTypeGemini, BaseURL: server.URL, APIKey: "file://" + path}}}
	must.NoErr(t, runWorkModels(cfg))
	if got := llm.ModelIDsForConfiguredProvider(cfg, "work"); len(got) != 0 {
		t.Errorf("rotated credential got previous catalog: %v", got)
	}
	// An offline lookup must use a known credential, not reread the file.
	pc := cfg.Providers["work"]
	pc.ResolvedAPIKey = "first"
	cfg.Providers["work"] = pc
	if got := llm.ModelIDsForConfiguredProvider(cfg, "work"); !slices.Equal(got, []string{"first-only"}) {
		t.Errorf("request credential catalog = %v", got)
	}
}

func TestRunGeminiModelsCustomEndpointCredentials(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "fake-ambient")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "fake-explicit" {
			t.Error("wrong key")
		}
		fmt.Fprint(w, `{"models":[{"name":"models/from-file","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "endpoint")
	must.NoErr(t, os.WriteFile(path, []byte(srv.URL), 0600))
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: srv.URL}
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}
	if err := runWorkModels(cfg); err == nil {
		t.Fatal("custom endpoint accepted ambient key")
	}
	pc.BaseURL, pc.APIKey = "file://"+path, "$(printf fake-explicit)"
	cfg.Providers["work"] = pc
	must.NoErr(t, runWorkModels(cfg))
}
