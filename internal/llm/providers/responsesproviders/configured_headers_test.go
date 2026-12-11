package responsesproviders

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/providerspec"
)

func TestSubscriptionConfiguredHeadersOnInferenceAndModels(t *testing.T) {
	tests := []struct {
		name, model, catalog, modelIdentity, inferenceIdentity, identity string
	}{
		{"chatgpt", "gpt-5.2", `{"models":[{"slug":"gpt-5.2"}]}`, "ChatGPT-Account-ID", "ChatGPT-Account-ID", "native-account"},
		{"grok", "grok-4.6", `{"data":[{"model":"grok-4.6","api_backend":"responses"}]}`, "X-Userid", "X-Grok-User-Id", "native-account"},
		{"copilot", "gpt-5.2", `{"data":[{"id":"gpt-5.2"}]}`, "Copilot-Integration-Id", "Copilot-Integration-Id", copilotIntegrationID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer native" || r.Header.Get("X-Gateway") != "private" {
					t.Errorf("%s lost native auth or header extras", r.URL.Path)
				}
				switch r.URL.Path {
				case "/gateway/models":
					if r.Header.Get(tt.modelIdentity) != tt.identity {
						t.Error("model discovery lost native identity")
					}
					fmt.Fprint(w, tt.catalog)
				case "/gateway/responses":
					if r.Header.Get(tt.inferenceIdentity) != tt.identity {
						t.Error("inference lost native identity")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n")
				default:
					t.Errorf("unexpected request to %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			base := server.URL + "/gateway"
			expiry := time.Now().Add(time.Hour)
			var p interface {
				SetConfiguredHeaders(map[string]string) error
				ListModels(context.Context) ([]ModelInfo, error)
				Stream(context.Context, Request) (Stream, error)
			}
			switch tt.name {
			case "chatgpt":
				p = NewChatGPTProviderWithCredsAndOptions(&credentials.ChatGPTCredentials{AccessToken: "native", ExpiresAt: expiry.Unix(), AccountID: "native-account"}, tt.model, ChatGPTProviderOptions{BaseURL: base})
			case "grok":
				p = NewGrokProviderWithCredsAndOptions(&credentials.GrokCredentials{AccessToken: "native", ExpiresAt: expiry.Unix(), AccountID: "native-account"}, tt.model, GrokProviderOptions{BaseURL: base})
			case "copilot":
				c := NewCopilotProviderWithCreds(&credentials.CopilotCredentials{AccessToken: "unused-oauth"}, tt.model)
				c.SetBaseURL(base)
				c.sessionToken, c.sessionTokenExpiry = "native", expiry
				p = c
			}
			if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "private", "Authorization": "fake", tt.modelIdentity: "fake", tt.inferenceIdentity: "fake"}); err != nil {
				t.Fatal(err)
			}
			models, err := p.ListModels(context.Background())
			if err != nil || len(models) == 0 {
				t.Fatalf("ListModels = %v, %v", models, err)
			}
			s, err := p.Stream(context.Background(), Request{Model: tt.model, Messages: []Message{UserText("hi")}})
			if err != nil {
				t.Fatal(err)
			}
			drainOpenCodeGoStream(t, s)
		})
	}
}

func TestOAuthHeaderSelectedCatalogCachesStayPrivate(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const account = "native-account"
	expires := time.Now().Add(time.Hour).Unix()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := credentials.SaveChatGPTCredentials(&credentials.ChatGPTCredentials{AccessToken: "test", AccountID: account, ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	if err := credentials.SaveGrokCredentials(&credentials.GrokCredentials{AccessToken: "test", RefreshToken: "test-refresh", AccountID: account, ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		model := r.Header.Get("X-Gateway")
		if r.Header.Get("Origin") != "" {
			t.Error("configured Origin escaped the managed header policy")
		}
		if r.URL.Path == "/chatgpt/models" {
			fmt.Fprintf(w, `{"models":[{"slug":%q}]}`, model)
			return
		}
		fmt.Fprintf(w, `{"data":[{"model":%q,"api_backend":"responses"}]}`, model)
	}))
	defer server.Close()
	for _, kind := range []string{"chatgpt", "grok"} {
		for _, tenant := range []string{"first-tenant", "second-tenant", "first-tenant"} {
			var p interface {
				SetConfiguredHeaders(map[string]string) error
				ListModels(context.Context) ([]ModelInfo, error)
			}
			if kind == "chatgpt" {
				p = NewChatGPTProviderWithCredsAndOptions(&credentials.ChatGPTCredentials{AccessToken: "test", AccountID: account, ExpiresAt: expires}, "", ChatGPTProviderOptions{BaseURL: server.URL + "/chatgpt"})
			} else {
				p = NewGrokProviderWithCredsAndOptions(&credentials.GrokCredentials{AccessToken: "test", AccountID: account, ExpiresAt: expires}, "", GrokProviderOptions{BaseURL: server.URL + "/grok"})
			}
			if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": tenant, "Origin": "https://pretend.example"}); err != nil {
				t.Fatal(err)
			}
			models, err := p.ListModels(context.Background())
			if err != nil || len(models) != 1 || models[0].ID != tenant {
				t.Fatalf("%s models = %v, %v; want tenant %s", kind, models, err, tenant)
			}
		}
	}
	for _, kind := range []providerspec.Type{providerspec.TypeChatGPT, providerspec.TypeGrok} {
		root := server.URL + "/" + string(kind)
		for _, tenant := range []string{"first-tenant", "second-tenant"} {
			if models := CachedScopedOAuthModels(kind, string(kind), root, map[string]string{"X-Gateway": tenant}); len(models) != 1 || models[0].ID != tenant {
				t.Fatalf("%s cached models for %s = %v", kind, tenant, models)
			}
		}
		if got := CachedScopedOAuthModels(kind, string(kind), root, map[string]string{"X-Gateway": "unknown-tenant"}); len(got) != 0 {
			t.Fatalf("%s missing scope returned another tenant's catalog: %v", kind, got)
		}
	}
	if requests != 4 {
		t.Fatalf("catalog requests = %d, want a single fetch per provider and tenant", requests)
	}
	if _, err := loadChatGPTModelsCacheForAccount(chatGPTModelsClientVersion, account); err == nil {
		t.Error("private ChatGPT scope populated the public cache")
	}
	if _, err := loadGrokModelsCache(account); err == nil {
		t.Error("private Grok scope populated the public cache")
	}
}
