package embedding

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestFactoryConfiguredBaseURLs(t *testing.T) {
	for _, provider := range []string{"gemini", "jina", "voyage", "openai", "ollama", "venice"} {
		t.Run(provider, func(t *testing.T) {
			var gotPath string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if got := r.Header.Get("X-Shared"); (provider == "venice" && got != "shared") || (provider != "venice" && got != "") {
					t.Errorf("X-Shared = %q", got)
				}
				if got := r.Header.Get("X-Feature"); provider != "venice" && got != "feature" {
					t.Errorf("X-Feature = %q", got)
				}
				if got := r.Header.Get("Authorization"); got == "bad" {
					t.Error("configured Authorization was sent")
				}
				switch provider {
				case "gemini":
					_, _ = w.Write([]byte(`{"embeddings":[{"values":[1]}]}`))
				case "ollama":
					_, _ = w.Write([]byte(`{"embeddings":[[1]]}`))
				default:
					_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1]}]}`))
				}
			}))
			defer server.Close()
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{provider: {BaseURL: server.URL + "/shared/", APIKey: "test-key", Headers: map[string]string{"X-Shared": "shared"}}}}
			root := server.URL + "/nested/v1/"
			headers := map[string]string{"X-Feature": "feature", "Authorization": "bad"}
			switch provider {
			case "gemini":
				cfg.Embed.Gemini.APIKey = "test-key"
				cfg.Embed.Gemini.BaseURL = root
				cfg.Embed.Gemini.Headers = headers
			case "jina":
				cfg.Embed.Jina.APIKey = "test-key"
				cfg.Embed.Jina.BaseURL = root
				cfg.Embed.Jina.Headers = headers
			case "voyage":
				cfg.Embed.Voyage.APIKey = "test-key"
				cfg.Embed.Voyage.BaseURL = root
				cfg.Embed.Voyage.Headers = headers
			case "openai":
				cfg.Embed.OpenAI.APIKey = "test-key"
				cfg.Embed.OpenAI.BaseURL = root
				cfg.Embed.OpenAI.Headers = headers
			case "ollama":
				cfg.Embed.Ollama.BaseURL = root
				cfg.Embed.Ollama.Headers = headers
			case "venice":
				root = server.URL + "/shared/"
			}
			p, err := NewEmbeddingProvider(cfg, provider)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}, Model: "test-model"}); err != nil {
				t.Fatal(err)
			}
			want := "/nested/v1/embeddings"
			if provider == "gemini" {
				want = "/nested/v1/models/test-model:batchEmbedContents"
			}
			if provider == "ollama" {
				want = "/nested/v1/api/embed"
			}
			if provider == "venice" {
				want = "/shared/embeddings"
			}
			if gotPath != want {
				t.Fatalf("path = %q, want %q", gotPath, want)
			}
		})
	}
}

func TestOpenAIFactoryFeatureRootSkipsSharedDeferredRoot(t *testing.T) {
	t.Setenv("OPENAI_PROJECT_ID", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feature/embeddings" || r.Header.Get("OpenAI-Project") != "" || r.Header.Get("X-Feature") != "feature" {
			t.Errorf("request = %s, headers = %v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1]}]}`))
	}))
	defer server.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"openai": {BaseURL: "file://" + t.TempDir() + "/missing", Headers: map[string]string{"OpenAI-Project": "$(exit 7)"}}}}
	cfg.Embed.OpenAI.APIKey = "key"
	cfg.Embed.OpenAI.BaseURL = server.URL + "/feature/"
	cfg.Embed.OpenAI.Headers = map[string]string{"X-Feature": "feature"}
	p, err := NewEmbeddingProvider(cfg, "openai")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err != nil {
		t.Fatal(err)
	}
}

func TestFactoryGeminiEscapesModelSegment(t *testing.T) {
	const model = "special?query#fragment/segment%"
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.EscapedPath() != "/nested/models/"+url.PathEscape(model)+":batchEmbedContents" || r.URL.RawQuery != "" {
			t.Errorf("URL=%s", r.URL)
		}
		http.Error(w, "test", 400)
	}))
	defer server.Close()
	cfg := &config.Config{}
	cfg.Embed.Gemini.APIKey = "key"
	cfg.Embed.Gemini.BaseURL = server.URL + "/nested/"
	p, err := NewEmbeddingProvider(cfg, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}, Model: model}); err == nil {
		t.Fatal("expected HTTP error")
	}
	if !called {
		t.Fatal("missing request")
	}
}

func TestVeniceEmbeddingRejectsForeignProviderCredentials(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"venice": {
		Type: config.ProviderTypeOpenAICompat, APIKey: "gateway-secret", BaseURL: "https://private.example/v1",
	}}}
	if _, err := NewEmbeddingProvider(cfg, "venice"); err == nil || !strings.Contains(err.Error(), "native providers.venice") {
		t.Fatalf("error=%v", err)
	}
}

func TestEmbeddingSameRootOverridesAndSuppressesHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models/test:batchEmbedContents" || r.Header.Get("X-Inherited") != "inherited" || r.Header.Get("X-Replaced") != "feature" || r.Header.Get("X-Suppressed") != "" || r.Header.Get("X-Goog-Api-Key") != "real-key" {
			t.Errorf("unexpected Gemini request: %s, %v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[1]}]}`))
	}))
	defer srv.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"gemini": {
		BaseURL: srv.URL + "/v1/", Headers: map[string]string{"X-Inherited": "inherited", "X-Replaced": "$(exit 7)", "X-Suppressed": "$(exit 8)"},
	}}}
	cfg.Embed.Gemini.APIKey = "real-key"
	cfg.Embed.Gemini.BaseURL = srv.URL + "/v1"
	cfg.Embed.Gemini.Headers = map[string]string{"x-replaced": "feature", "x-suppressed": "", "x-goog-api-key": "fake"}
	p, err := NewEmbeddingProvider(cfg, "gemini:test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err != nil {
		t.Fatal(err)
	}
}

func TestEmbeddingHeadersNeverFollowSameHostDifferentRootRedirect(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/embeddings":
			if got := r.Header.Get("X-Gateway"); got != "sent-to-api" {
				t.Errorf("gateway header = %q", got)
			}
			http.Redirect(w, r, "/different/embeddings", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected redirect request to %s", r.URL.Path)
		}
	}))
	defer gateway.Close()
	cfg := &config.Config{}
	cfg.Embed.OpenAI.APIKey = "key"
	cfg.Embed.OpenAI.BaseURL = gateway.URL + "/api"
	cfg.Embed.OpenAI.Headers = map[string]string{"X-Gateway": "sent-to-api"}
	p, err := NewEmbeddingProvider(cfg, "openai")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err == nil {
		t.Fatal("expected redirect to be rejected")
	}
}

func TestOllamaEmbeddingInheritsNativeHeadersAndKeyAtExplicitMatchingRoot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/native/api/embed" || r.Header.Get("X-Route") != "ollama-tenant" || r.Header.Get("Authorization") != "Bearer native-key" {
			t.Errorf("unexpected Ollama embedding request: %s %v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte(`{"embeddings":[[1]]}`))
	}))
	defer srv.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"ollama": {
		BaseURL: srv.URL + "/native", APIKey: "$(printf native-key)", Headers: map[string]string{"X-Route": "ollama-tenant"},
	}}}
	cfg.Embed.Ollama.BaseURL = srv.URL + "/native/"
	p, err := NewEmbeddingProvider(cfg, "ollama")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err != nil {
		t.Fatal(err)
	}
}

func TestVeniceEmbeddingOverrideUsesOnlyItsOwnKeyAndHeaders(t *testing.T) {
	t.Setenv("VENICE_API_KEY", "shared-env-key")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feature/embeddings" || r.Header.Get("X-Route") != "feature" || r.Header.Get("X-Native") != "" || r.Header.Get("Authorization") != "Bearer feature-key" {
			t.Errorf("unexpected Venice embedding request: %s %v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1]}]}`))
	}))
	defer srv.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"venice": {
		BaseURL: "$(exit 7)", APIKey: "$(exit 8)", Headers: map[string]string{"X-Native": "$(exit 9)"},
	}}}
	cfg.Embed.Venice.BaseURL = srv.URL + "/feature"
	cfg.Embed.Venice.APIKey = "feature-key"
	cfg.Embed.Venice.Headers = map[string]string{"X-Route": "feature", "Authorization": "bad"}
	p, err := NewEmbeddingProvider(cfg, "venice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hello"}}); err != nil {
		t.Fatal(err)
	}
	cfg.Embed.Venice.APIKey = ""
	if _, err := NewEmbeddingProvider(cfg, "venice"); err == nil || !strings.Contains(err.Error(), "API key not configured") {
		t.Fatalf("independent root with no feature key: %v", err)
	}
}
