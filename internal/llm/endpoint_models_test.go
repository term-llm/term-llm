package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestUsesEndpointModelCatalog(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.ProviderConfig
		want bool
	}{
		{"openai", config.ProviderConfig{}, false},
		{"openai", config.ProviderConfig{BaseURL: "https://api.openai.com/v1"}, false},
		{"openai", config.ProviderConfig{BaseURL: "https://api.openai.com/v1/"}, false},
		{"muse", config.ProviderConfig{Type: config.ProviderTypeOpenAI, BaseURL: "https://api.meta.ai/v1"}, true},
		{"my-server", config.ProviderConfig{Type: config.ProviderTypeOpenAICompat, BaseURL: "http://127.0.0.1:8080/v1"}, true},
		{"my-vllm", config.ProviderConfig{Type: config.ProviderTypeVLLM, BaseURL: "http://127.0.0.1:8000/v1"}, true},
		{"opencode-go", config.ProviderConfig{Type: config.ProviderTypeOpenCodeGo}, false},
		{"opencode-go", config.ProviderConfig{Type: config.ProviderTypeOpenCodeGo, BaseURL: "https://direct.example.test/go"}, false},
		{"team-go", config.ProviderConfig{Type: config.ProviderTypeOpenCodeGo, BaseURL: "https://proxy.example.test/go", ProxyBinding: "https://proxy.example.test/go"}, true},
		{"gateway", config.ProviderConfig{Type: config.ProviderTypeAnthropic, BaseURL: "https://gateway.example.com"}, true},
	} {
		if got := UsesEndpointModelCatalog(tc.name, tc.cfg); got != tc.want {
			t.Errorf("UsesEndpointModelCatalog(%q, %+v) = %v, want %v", tc.name, tc.cfg, got, tc.want)
		}
	}
}

// A custom-named provider of type openai pointed at another vendor's API
// must not be offered OpenAI's curated models, and its configured model
// must always complete.
func TestGetProviderCompletionsCustomOpenAIEndpointDoesNotBleedCuratedModels(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"muse": {
			Type:    config.ProviderTypeOpenAI,
			BaseURL: "https://api.meta.ai/v1",
			APIKey:  "muse-key",
			Model:   "muse-wonder-full-1.0-contributor",
		},
	}}

	want := []string{"muse:muse-wonder-full-1.0-contributor"}
	for _, prefix := range []string{"muse:", "muse:muse", "muse:muse-wonder-full-1.0-contributor"} {
		if got := GetProviderCompletions(prefix, false, cfg); !equalSlice(got, want) {
			t.Fatalf("GetProviderCompletions(%q) = %v, want %v", prefix, got, want)
		}
	}
	if got := GetProviderCompletions("muse:gpt", false, cfg); len(got) != 0 {
		t.Fatalf("curated OpenAI models bled into custom endpoint provider: %v", got)
	}
}

func TestEndpointModelCacheIsScopedToEndpointAndCredential(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	base := config.ProviderConfig{
		Type:    config.ProviderTypeOpenAI,
		BaseURL: "https://api.meta.ai/v1",
		Model:   "configured",
	}
	keyA := base
	keyA.APIKey = "key-a"
	keyB := base
	keyB.APIKey = "key-b"
	otherEndpoint := base
	otherEndpoint.APIKey = "key-a"
	otherEndpoint.BaseURL = "https://other.example.com/v1"

	RefreshEndpointCacheSync(keyA, []core.ModelInfo{{ID: "a-model"}})
	RefreshEndpointCacheSync(keyB, []core.ModelInfo{{ID: "b-model"}})
	RefreshEndpointCacheSync(otherEndpoint, []core.ModelInfo{{ID: "other-model"}})

	if got := GetCachedEndpointModels(keyA); !equalSlice(got, []string{"a-model"}) {
		t.Fatalf("cached models for key-a = %v, want [a-model]", got)
	}
	if got := GetCachedEndpointModels(keyB); !equalSlice(got, []string{"b-model"}) {
		t.Fatalf("cached models for key-b = %v, want [b-model]", got)
	}
	if got := GetCachedEndpointModels(otherEndpoint); !equalSlice(got, []string{"other-model"}) {
		t.Fatalf("cached models for other endpoint = %v, want [other-model]", got)
	}

	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"muse": keyA}}
	want := []string{"muse:configured", "muse:a-model"}
	if got := GetProviderCompletions("muse:", false, cfg); !equalSlice(got, want) {
		t.Fatalf("completions = %v, want %v", got, want)
	}
}

func TestRefreshEndpointModelsIfStaleFetchesAndCaches(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/models" {
			t.Errorf("requested path = %q, want /v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"muse-live-1"},{"id":"muse-live-2"}]}`)
	}))
	defer server.Close()

	providerCfg := config.ProviderConfig{
		Type:           config.ProviderTypeOpenAI,
		BaseURL:        server.URL + "/v1",
		ResolvedAPIKey: "test-key",
		Model:          "configured",
	}
	for range 2 {
		if err := RefreshEndpointModelsIfStale(context.Background(), providerCfg); err != nil {
			t.Fatalf("RefreshEndpointModelsIfStale: %v", err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("model requests = %d, want 1 (fresh cache reused)", got)
	}
	want := []string{"muse-live-1", "muse-live-2"}
	if got := GetCachedEndpointModels(providerCfg); !equalSlice(got, want) {
		t.Fatalf("cached models = %v, want %v", got, want)
	}
}

// The configured model stays available alongside the type's curated list
// for providers that do use their type's public catalog.
func TestGetProviderCompletionsIncludesConfiguredModelWithCuratedList(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"openai": {Model: "my-finetune"},
	}}
	got := GetProviderCompletions("openai:my-", false, cfg)
	if !equalSlice(got, []string{"openai:my-finetune"}) {
		t.Fatalf("completions = %v, want [openai:my-finetune]", got)
	}
}

func TestRefreshCompatibleCatalogIgnoresUnneededChatURL(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	marker := filepath.Join(t.TempDir(), "ran-command")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("X-Tenant") != "tenant" {
			t.Errorf("unexpected catalog request %s", r.URL)
		}
		fmt.Fprint(w, `{"data":[{"id":"scoped"}]}`)
	}))
	defer server.Close()
	pc := config.ProviderConfig{
		Type: config.ProviderTypeOpenAICompat, BaseURL: server.URL + "/v1",
		URL: "$(touch " + marker + ")", Headers: map[string]string{"X-Tenant": "tenant"},
	}
	if err := pc.ResolveCredentials("work"); err != nil {
		t.Fatal(err)
	}
	if err := RefreshProviderEndpointModelsIfStale(t.Context(), "work", pc); err != nil {
		t.Fatal(err)
	}
	if got := GetCachedEndpointModels(pc); !equalSlice(got, []string{"scoped"}) {
		t.Fatalf("cache = %v", got)
	}
	pc.Headers = map[string]string{"X-Tenant": pc.URL}
	if got := GetCachedEndpointModels(pc); len(got) != 0 {
		t.Fatalf("unresolved header cache = %v", got)
	}
	if err := RefreshProviderEndpointModelsIfStale(t.Context(), "work", pc); err == nil {
		t.Fatal("refresh used an unresolved header")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a deferred chat URL or header was evaluated: %v", err)
	}
}

func TestEndpointCatalogScopeUsesEffectiveHeaders(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	pc := config.ProviderConfig{
		Type: config.ProviderTypeOpenAICompat, BaseURL: "https://gateway.example/v1", APIKey: "credential",
		Headers: map[string]string{"X-Tenant": "one", "X-Other": "value"},
	}
	RefreshEndpointCacheSync(pc, []core.ModelInfo{{ID: "tenant-one", InputLimit: 123}})
	pc.Headers = map[string]string{"x-other": "value", "x-tenant": " one ", "Authorization": "must-not-matter"}
	if got := CachedEndpointModelInfos("work", pc); len(got) != 1 || got[0].ID != "tenant-one" || got[0].InputLimit != 123 {
		t.Fatalf("equivalent effective headers read %v", got)
	}
	pc.Headers["x-tenant"] = "two"
	if got := ModelIDsForConfiguredProvider(&config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}, "work"); len(got) != 0 {
		t.Fatalf("tenant two read tenant one's IDs: %v", got)
	}
}

func TestPublicScopedCatalogsKeepBundledFallbackAndEfforts(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_ORG_ID", "test-org")
	t.Setenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com/")
	for _, tc := range []struct {
		kind  config.ProviderType
		model string
	}{
		{config.ProviderTypeOpenAI, "gpt-6.1-sol"},
		{config.ProviderTypeAnthropic, "claude-opus-4-7"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			if err := cache.WriteModelCache(string(tc.kind), []string{"foreign-catalog-model"}); err != nil {
				t.Fatal(err)
			}
			pc := config.ProviderConfig{Type: tc.kind, APIKey: "profile-key", Headers: map[string]string{"X-Tenant": "team"}}
			if UsesEndpointModelCatalog("work", pc) || !UsesScopedEndpointCatalog("work", pc) {
				t.Fatal("expected public root with scoped live cache")
			}
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}
			check := func() {
				t.Helper()
				if got := GetProviderCompletions("work:"+tc.model+"-h", false, cfg); !slices.Contains(got, "work:"+tc.model+"-high") {
					t.Errorf("missing curated effort: %v", got)
				}
				if got := GetProviderCompletions("work:foreign-", false, cfg); len(got) != 0 {
					t.Errorf("borrowed another connection's live catalog: %v", got)
				}
			}
			check() // cold scope: use bundled IDs and efforts
			RefreshEndpointCacheSync(pc, []core.ModelInfo{{ID: tc.model}})
			check() // own live scope: preserve bundled efforts when not returned
			pc.BaseURL = "https://example.test/custom"
			cfg.Providers["work"] = pc
			if got := GetProviderCompletions("work:"+tc.model, false, cfg); len(got) != 0 {
				t.Errorf("custom API root borrowed curated IDs: %v", got)
			}
		})
	}
}

func TestOpenRouterAttributionDoesNotMakePublicCatalogPrivate(t *testing.T) {
	pc := config.ProviderConfig{Type: config.ProviderTypeOpenRouter, APIKey: "test", AppURL: "https://example.test", AppTitle: "App"}
	if UsesEndpointModelCatalog("work", pc) || !UsesScopedEndpointCatalog("work", pc) {
		t.Fatal("attribution must scope live results without disabling public fallback")
	}
}

func TestEndpointModelListerDoesNotReevaluateResolvedHeaders(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	marker := filepath.Join(t.TempDir(), "executed")
	literal := "$(touch " + marker + ")"
	t.Setenv("CATALOG_TEST_TENANT", literal)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant") != literal {
			t.Error("request did not send the resolved header verbatim")
		}
		fmt.Fprint(w, `{"data":[{"id":"scoped"}]}`)
	}))
	defer server.Close()
	pc := config.ProviderConfig{Type: config.ProviderTypeOpenAICompat, BaseURL: server.URL, Headers: map[string]string{"X-Tenant": "${CATALOG_TEST_TENANT}"}}
	if err := pc.ResolveForInference(); err != nil {
		t.Fatal(err)
	}
	lister, err := NewEndpointModelLister("work", pc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lister.ListModels(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a resolved header was evaluated again: %v", err)
	}
}
