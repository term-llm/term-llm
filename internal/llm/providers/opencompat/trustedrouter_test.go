package opencompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewTrustedRouterProviderNormalizesAPIKey(t *testing.T) {
	for _, raw := range []string{"  test-key\n", "  Bearer test-key\n"} {
		provider := NewTrustedRouterProvider(raw, "")
		if provider.apiKey != "test-key" {
			t.Fatalf("apiKey from %q = %q, want %q", raw, provider.apiKey, "test-key")
		}
	}
}

func TestNewTrustedRouterProviderDefaultsModel(t *testing.T) {
	provider := NewTrustedRouterProvider("k", "")
	if provider.model != "z-ai/glm-5.3" {
		t.Fatalf("model = %q, want z-ai/glm-5.3", provider.model)
	}
	if provider.baseURL != "https://api.trustedrouter.com/v1" {
		t.Fatalf("baseURL = %q, want https://api.trustedrouter.com/v1", provider.baseURL)
	}
}

func TestTrustedRouterProviderCapabilities(t *testing.T) {
	caps := NewTrustedRouterProvider("key", "").Capabilities()
	if caps.NativeWebSearch || caps.NativeWebFetch {
		t.Fatalf("expected no native web tools, got %+v", caps)
	}
	if !caps.ToolCalls || !caps.SupportsToolChoice {
		t.Fatalf("expected tool calls with tool_choice, got %+v", caps)
	}
}

func TestTrustedRouterListModelsReadsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"example/model-a","name":"Example: Model A","created":0,"context_length":131072,"pricing":{"prompt":"0.0000002","completion":"0.0000008"}}]}`))
	}))
	defer srv.Close()

	provider := &TrustedRouterProvider{OpenAICompatProvider: NewOpenAICompatProvider(srv.URL, "key", "", "TrustedRouter")}
	models, err := provider.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("got %d models, want 1", len(models))
	}
	if m := models[0]; m.ID != "example/model-a" || m.InputLimit != 131072 {
		t.Fatalf("model = %+v, want example/model-a with 131072 input limit", m)
	}
}
