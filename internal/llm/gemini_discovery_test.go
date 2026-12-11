package llm

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
)

func TestGeminiDiscoveryCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("GEMINI_API_KEY", "env-key")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			http.Error(w, "offline", 503)
			return
		}
		if r.URL.Path != "/nested/v1/models" || r.Header.Get("x-goog-api-key") != "env-key" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		w.Write([]byte(`{"models":[{"name":"models/live-only","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer server.Close()
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: server.URL + "/nested/v1///", APIKey: "${GEMINI_API_KEY}", Model: "pinned"}
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}
	assertIDs := func(want ...string) {
		t.Helper()
		if got := ModelIDsForConfiguredProvider(cfg, "work"); !slices.Equal(got, want) {
			t.Errorf("picker: got %v want %v", got, want)
		}
	}
	assertIDs("pinned")
	for range 2 {
		if err := RefreshGeminiModelsIfStale(t.Context(), pc); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("fresh cache requested %d times", calls.Load())
	}
	assertIDs("pinned", "live-only")
	if got := GetProviderCompletions("work:live-", false, cfg); !slices.Equal(got, []string{"work:live-only"}) {
		t.Fatalf("completion: %v", got)
	}
	// Seed an expired entry using the cache API at synctest's historical time;
	// run the network refresh with the real clock, not inside the fake-time bubble.
	_, key, err := GeminiDiscoveryScope(pc)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		if err := cache.WriteModelCache(key, []string{"stale"}); err != nil {
			t.Fatal(err)
		}
	})
	if err := RefreshGeminiModelsIfStale(t.Context(), pc); err == nil || calls.Load() != 2 {
		t.Fatalf("stale refresh: calls=%d err=%v", calls.Load(), err)
	}
	assertIDs("pinned", "stale")
	for _, other := range []config.ProviderConfig{{Type: pc.Type, Model: pc.Model, BaseURL: pc.BaseURL, APIKey: "different"}, {Type: pc.Type, Model: pc.Model, BaseURL: server.URL + "/other"}} {
		cfg.Providers["work"] = other
		assertIDs("pinned")
	}
	pc.Models = []string{"configured"}
	cfg.Providers["work"] = pc
	assertIDs("pinned", "configured")
}

func TestGeminiDiscoveryCustomKeyScope(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "fake-ambient")
	t.Setenv("CUSTOM_GEMINI_TEST_KEY", "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-goog-api-key") != "fake-ambient" {
			t.Error("unexpected test key")
		}
		w.Write([]byte(`{"models":[{"name":"models/test","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, raw      string
		resolve, allow bool
	}{
		{"implicit", "", false, false},
		{"pre-resolved implicit", "", true, false},
		{"empty explicit reference", "${CUSTOM_GEMINI_TEST_KEY}", false, false},
		{"pre-resolved fallback", "${CUSTOM_GEMINI_TEST_KEY}", true, false},
		{"opt-in to same env", "${GEMINI_API_KEY}", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {Type: config.ProviderTypeGemini, BaseURL: server.URL, APIKey: tc.raw}}}
			if tc.resolve {
				if err := cfg.ResolveProviderCredentials("work"); err != nil {
					t.Fatal(err)
				}
			}
			before := calls.Load()
			err := RefreshGeminiModelsIfStale(t.Context(), cfg.Providers["work"])
			wantCalls := int32(0)
			if tc.allow {
				wantCalls = 1
			}
			if (err == nil) != tc.allow || calls.Load()-before != wantCalls {
				t.Fatalf("requests=%d err=%v, allow=%v", calls.Load()-before, err, tc.allow)
			}
		})
	}
	if _, _, err := GeminiDiscoveryScope(config.ProviderConfig{}); err != nil {
		t.Errorf("default endpoint: %v", err)
	}
}

// Passive lookups must never execute credential/endpoint commands or resolve deferred routes.
func TestGeminiDiscoveryDeferred(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "unexpected-lookup")
	cmd := " $(touch " + marker + ") "
	for _, pc := range []config.ProviderConfig{{APIKey: cmd}, {APIKey: "fixture", BaseURL: cmd}, {APIKey: "fixture", BaseURL: "file://" + marker}} {
		if _, _, err := GeminiDiscoveryScope(pc); err == nil {
			t.Fatal("accepted deferred lookup")
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ran a deferred command")
	}
}

func TestGeminiDiscoveryBoundToken(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "fake-ambient")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "fake-bound" {
			t.Error("expected bound key")
		}
		w.Write([]byte(`{"models":[{"name":"models/test","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer srv.Close()
	pc := config.ProviderConfig{BaseURL: srv.URL, ProxyBinding: srv.URL, APIKey: "fake-bound", ResolvedAPIKey: "fake-bound"}
	if err := RefreshGeminiModelsIfStale(t.Context(), pc); err != nil {
		t.Fatal(err)
	}
	pc.ProxyBinding += "/other"
	if _, _, err := GeminiDiscoveryScope(pc); err == nil {
		t.Error("accepted mismatched proxy root")
	}
}

func TestGeminiDiscoveryHeadersScopeEveryPage(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Goog-Api-Key") != "shared-key" || r.Header.Get("X-Tenant") != "one" {
			t.Error("catalog page is missing credential or tenant header")
		}
		if r.URL.Query().Get("pageToken") == "" {
			w.Write([]byte(`{"nextPageToken":"next","models":[{"name":"models/first","supportedGenerationMethods":["generateContent"]}]}`))
			return
		}
		w.Write([]byte(`{"models":[{"name":"models/second","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer server.Close()
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: server.URL, APIKey: "shared-key",
		Headers: map[string]string{"X-Tenant": "one", "X-Goog-Api-Key": "ignored"}}
	if err := RefreshGeminiModelsIfStale(t.Context(), pc); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 pages", got)
	}
	assert := func(headers map[string]string, want []string) {
		t.Helper()
		pc.Headers = headers
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}
		if got := ModelIDsForConfiguredProvider(cfg, "work"); !slices.Equal(got, want) {
			t.Fatalf("offline IDs = %v, want %v", got, want)
		}
	}
	assert(map[string]string{"x-tenant": " one "}, []string{"first", "second"})
	assert(map[string]string{"X-Tenant": "two"}, nil)
	marker := filepath.Join(t.TempDir(), "unexpected-lookup")
	assert(map[string]string{"X-Tenant": "$(touch " + marker + ")"}, nil)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("offline lookup evaluated a header reference: %v", err)
	}
}
