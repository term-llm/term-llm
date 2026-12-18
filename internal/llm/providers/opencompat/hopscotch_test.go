package opencompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewHopscotchProviderNormalizesAPIKey(t *testing.T) {
	for _, raw := range []string{"  test-key\n", "  Bearer test-key\n"} {
		provider := NewHopscotchProvider(raw, "")
		if provider.apiKey != "test-key" {
			t.Fatalf("apiKey from %q = %q, want %q", raw, provider.apiKey, "test-key")
		}
	}
}

func TestNewHopscotchProviderDefaultsModel(t *testing.T) {
	provider := NewHopscotchProvider("k", "")
	if provider.model != "z-ai/glm-5.3" {
		t.Fatalf("model = %q, want z-ai/glm-5.3", provider.model)
	}
	if provider.baseURL != "https://api.hopscotchlabs.ai/v1" {
		t.Fatalf("baseURL = %q, want https://api.hopscotchlabs.ai/v1", provider.baseURL)
	}
}

func TestHopscotchProviderCapabilities(t *testing.T) {
	caps := NewHopscotchProvider("key", "").Capabilities()
	if caps.NativeWebSearch || caps.NativeWebFetch {
		t.Fatalf("expected no native web tools, got %+v", caps)
	}
	if !caps.ToolCalls || !caps.SupportsToolChoice {
		t.Fatalf("expected tool calls with tool_choice, got %+v", caps)
	}
}

func TestHopscotchListModelsSendsKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"z-ai/glm-5.3","object":"model","owned_by":"z-ai"}]}`))
	}))
	defer srv.Close()

	provider := &HopscotchProvider{OpenAICompatProvider: NewOpenAICompatProvider(srv.URL, "key", "", "Hopscotch")}
	models, err := provider.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "z-ai/glm-5.3" {
		t.Fatalf("models = %+v, want one z-ai/glm-5.3", models)
	}
}
