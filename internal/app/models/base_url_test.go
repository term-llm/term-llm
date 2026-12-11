package models

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

func TestNativeModelListerBaseURL(t *testing.T) {
	for _, kind := range []config.ProviderType{config.ProviderTypeOpenRouter, config.ProviderTypeTrustedRouter, config.ProviderTypeXAI, config.ProviderTypeVenice, config.ProviderTypeSambaNova, config.ProviderTypeNearAI, config.ProviderTypeZen} {
		t.Run(string(kind), func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				want := "/proxy/v1/models"
				if kind == config.ProviderTypeNearAI {
					want = "/proxy/v1/model/list"
				}
				if r.Header.Get("X-Tenant") != "test-tenant" {
					t.Error("native model lister omitted the configured header")
				}
				if r.URL.Path != want {
					t.Errorf("path = %q", r.URL.Path)
				}
				fmt.Fprint(w, `{"data":[{"id":"example"}]}`)
			}))
			defer server.Close()
			cfg := config.ProviderConfig{Type: kind, BaseURL: server.URL + "/proxy/v1//", ResolvedAPIKey: "test", Headers: map[string]string{"X-Tenant": "test-tenant"}}
			lister, err := newModelLister(string(kind), kind, cfg, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lister.ListModels(context.Background()); err != nil {
				t.Fatal(err)
			}
			if requests == 0 {
				t.Fatal("no request reached configured endpoint")
			}
		})
	}
}

func TestCompatibleModelCommandSharesScopedCatalog(t *testing.T) {
	for _, kind := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		t.Run(string(kind), func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/gateway/v1/models" || r.Header.Get("Authorization") != "Bearer platform-key" || r.Header.Get("X-Tenant") != "test-tenant" {
					t.Errorf("unexpected model request: %s, wrong auth or tenant", r.URL)
				}
				fmt.Fprint(w, `{"data":[{"id":"private-model"}]}`)
			}))
			defer server.Close()
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {
				Type: kind, BaseURL: server.URL + "/gateway/v1/", APIKey: "platform-key",
				Headers: map[string]string{"X-Tenant": "test-tenant", "Authorization": "ignored"},
			}}}
			options := Options{Provider: "work", LoadConfig: func() (*config.Config, error) { return cfg, nil }}
			if err := options.Run(nil, nil); err != nil {
				t.Fatal(err)
			}
			if got := llm.GetProviderCompletions("work:", false, cfg); !slices.Equal(got, []string{"work:private-model"}) {
				t.Fatalf("completion did not reuse explicit catalog: %v", got)
			}
		})
	}
}

func TestCompatibleModelCommandRequiresCatalogRootBeforeResolvingSecrets(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "key-was-resolved")
	for _, kind := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"work": {
			Type: kind, URL: "https://gateway.example/v1/chat/completions", APIKey: "$(touch " + marker + ")",
		}}}
		options := Options{Provider: "work", LoadConfig: func() (*config.Config, error) { return cfg, nil }}
		if err := options.Run(nil, nil); err == nil || !strings.Contains(err.Error(), "requires base_url") {
			t.Errorf("%s error = %v, want requires base_url", kind, err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("listing attempted to resolve an unused key: %v", err)
	}
}
