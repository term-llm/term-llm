package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// The fake's only model identifies both the route and the credential it saw.
func geminiHandlerEndpoint(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		route := map[string]string{"/first/models": "first", "/second/models": "second"}[r.URL.Path]
		if route == "" {
			http.NotFound(w, r)
			return
		}
		id := route + "-" + r.Header.Get("x-goog-api-key")
		fmt.Fprintf(w, `{"models":[{"name":%q,"supportedGenerationMethods":["generateContent"]}]}`, "models/"+id)
	}))
	t.Cleanup(api.Close)
	return api.URL, &calls
}

func geminiHandlerServer(t *testing.T, name string, pc config.ProviderConfig) *serveServer {
	t.Helper()
	clearProviderCredentialEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return &serveServer{cfgRef: &config.Config{DefaultProvider: name, Providers: map[string]config.ProviderConfig{name: pc}}}
}

func checkGeminiHandlerModels(t *testing.T, s *serveServer, name string, want ...string) {
	t.Helper()
	rr := httptest.NewRecorder()
	s.handleModels(rr, httptest.NewRequest(http.MethodGet, "/v1/models?provider="+name, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET models: status %d: %s", rr.Code, rr.Body)
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range result.Data {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Errorf("GET models: ids = %v, want %v", ids, want)
	}
}

func TestHandleModelsGeminiExplicitCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, provider   string
		warm, restricted bool
	}{
		{"builtin-live", "gemini", false, false}, {"alias-cache", "work", true, false}, {"alias-allowed", "work", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, calls := geminiHandlerEndpoint(t)
			pc := config.ProviderConfig{BaseURL: root + "/first", APIKey: "test-key"}
			if tc.provider != "gemini" {
				pc.Type = config.ProviderTypeGemini
			}
			srv := geminiHandlerServer(t, tc.provider, pc)
			if tc.warm {
				checkGeminiHandlerModels(t, srv, tc.provider, "first-test-key")
			}
			before := calls.Load()
			pc.Model = "pinned"
			pc.Models = []string{"configured", "blocked"}
			want := []string{"pinned", "configured", "blocked"}
			if tc.restricted {
				pc.AllowedModels = []string{"configured"}
				want = []string{"configured"}
			}
			srv.cfgRef.Providers[tc.provider] = pc
			checkGeminiHandlerModels(t, srv, tc.provider, want...)
			if n := calls.Load() - before; n != 0 {
				t.Errorf("explicit catalog made %d upstream lookups, want none", n)
			}
		})
	}
}

func TestHandleModelsGeminiExplicitWithoutCredential(t *testing.T) {
	root, _ := geminiHandlerEndpoint(t)
	pc := config.ProviderConfig{BaseURL: root + "/first", APIKey: "file://" + filepath.Join(t.TempDir(), "absent"), Models: []string{"configured"}}
	checkGeminiHandlerModels(t, geminiHandlerServer(t, "gemini", pc), "gemini", "configured")
}

func TestHandleModelsGeminiScopeBeforeTTL(t *testing.T) {
	for _, change := range []string{"file-key", "endpoint"} {
		t.Run(change, func(t *testing.T) {
			root, _ := geminiHandlerEndpoint(t)
			key := filepath.Join(t.TempDir(), "credentials.yaml")
			writeKey := func(value string) {
				t.Helper()
				if err := os.WriteFile(key, []byte("google:\n  key: "+value+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeKey("alpha")
			pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: root + "/first", APIKey: "file://" + key + "#google.key"}
			srv := geminiHandlerServer(t, "work", pc)
			checkGeminiHandlerModels(t, srv, "work", "first-alpha")
			// Keep the same handler, provider name, and unexpired cache; vary one input only.
			if change == "file-key" {
				writeKey("beta")
				checkGeminiHandlerModels(t, srv, "work", "first-beta")
				return
			}
			pc.BaseURL = root + "/second"
			srv.cfgRef.Providers["work"] = pc
			checkGeminiHandlerModels(t, srv, "work", "second-alpha")
		})
	}
}

func TestHandleModelsGeminiAmbientKeyIsLocalOnly(t *testing.T) {
	root, calls := geminiHandlerEndpoint(t)
	s := geminiHandlerServer(t, "work", config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: root + "/first", Model: "pinned"})
	s.setCachedModelsForProvider("work", []core.ModelInfo{{ID: "name-keyed"}})
	t.Setenv("GEMINI_API_KEY", "fake-ambient")
	if err := s.cfgRef.ResolveProviderCredentials("work"); err != nil {
		t.Fatal(err)
	}
	checkGeminiHandlerModels(t, s, "work", "pinned")
	if opts, pending := s.mentionSearch.ModelOptions(s, "work", true, time.Now()); pending || len(opts) != 1 || opts[0].ID != "pinned" {
		t.Errorf("mention opts=%v pending=%v", opts, pending)
	}
	if calls.Load() != 0 {
		t.Error("custom endpoint contacted")
	}
}

func TestHandleModelsGeminiUnavailableProxyRoute(t *testing.T) {
	root, calls := geminiHandlerEndpoint(t)
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: root + "/first", APIKey: "test-key", ProxyBinding: "gated:gemini", Models: []string{"pinned"}}
	s := geminiHandlerServer(t, "route", pc)
	rr := httptest.NewRecorder()
	s.handleModels(rr, httptest.NewRequest(http.MethodGet, "/v1/models?provider=route", nil))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("GET models: status %d, want %d: %s", rr.Code, http.StatusBadRequest, rr.Body)
	}
	if opts, pending := s.mentionSearch.ModelOptions(s, "route", true, time.Now()); pending || len(opts) != 0 {
		t.Errorf("mention opts=%v pending=%v", opts, pending)
	}
	if calls.Load() != 0 {
		t.Error("unavailable route contacted")
	}
}

// Aliases with the same endpoint and credential share only the raw listing,
// not the result of applying a named provider's allowlist.
func TestHandleModelsGeminiSharesRawRowsNotPolicy(t *testing.T) {
	root, calls := geminiHandlerEndpoint(t)
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: root + "/first", APIKey: "test-key"}
	s := geminiHandlerServer(t, "work", pc)
	pc.AllowedModels = []string{"pinned"}
	s.cfgRef.Providers["restricted"] = pc
	checkGeminiHandlerModels(t, s, "restricted", "pinned")
	checkGeminiHandlerModels(t, s, "", "first-test-key")
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want one shared raw listing", got)
	}
}
