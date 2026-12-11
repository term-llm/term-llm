package serve

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
)

func TestServeOpenRouterGatewaySkipsPublicCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if err := cache.WriteModelInfoCache("openrouter", []cache.CachedModel{{ID: "public-only"}}); err != nil {
		t.Fatal(err)
	}
	for _, configuredRoot := range []bool{true, false} {
		t.Run(fmt.Sprintf("configured-root=%t", configuredRoot), func(t *testing.T) {
			var called atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Store(true)
				if r.URL.Path != "/nested/v1/models" || r.Header.Get("X-Tenant") != "private" || r.Header.Get("X-Title") != "configured-app" {
					t.Errorf("unexpected catalog request %s or missing headers", r.URL)
				}
				fmt.Fprint(w, `{"data":[{"id":"gateway-only"}]}`)
			}))
			defer api.Close()
			pc := config.ProviderConfig{Type: config.ProviderTypeOpenRouter, ResolvedAPIKey: "fake", Model: "gateway-only",
				AppTitle: "configured-app", Headers: map[string]string{"X-Tenant": "private"}}
			if configuredRoot {
				pc.BaseURL = api.URL + "/nested/v1"
			}
			// Route the injected instance to the fixture even when the config
			// selects its default OpenRouter root.
			p := opencompat.NewOpenRouterProvider("fake", "gateway-only", "", pc.AppTitle)
			p.SetBaseURL(api.URL + "/nested/v1")
			if err := p.SetConfiguredHeaders(pc.Headers); err != nil {
				t.Fatal(err)
			}
			srv := &serveServer{cfgRef: &config.Config{DefaultProvider: "openrouter", Providers: map[string]config.ProviderConfig{"openrouter": pc}}, modelsProviders: map[string]core.Provider{"openrouter": p}}
			rr := httptest.NewRecorder()
			srv.handleModels(rr, httptest.NewRequest(http.MethodGet, "/v1/models?provider=openrouter", nil))
			if rr.Code != 200 || !called.Load() || !strings.Contains(rr.Body.String(), "gateway-only") || strings.Contains(rr.Body.String(), "public-only") {
				t.Fatalf("code=%d called=%v body=%s", rr.Code, called.Load(), rr.Body)
			}
		})
	}
}
