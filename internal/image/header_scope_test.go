package image

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

func TestXAIImageOutputDoesNotReceiveGatewayCredentials(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/images/generations":
			if r.Header.Get("X-Gateway") != "private" || r.Header.Get("Authorization") != "Bearer key" {
				t.Error("missing gateway or provider auth on generation")
			}
			fmt.Fprintf(w, `{"data":[{"url":"http://%s/gateway/output?sig=fixture"}]}`, r.Host)
		case "/gateway/output":
			if r.Header.Get("X-Gateway") != "" || r.Header.Get("Authorization") != "" {
				t.Error("returned output URL received gateway credentials")
			}
			fmt.Fprint(w, "image")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"xai": {
		BaseURL: s.URL + "/gateway", Headers: map[string]string{"X-Gateway": "private"},
	}}}
	cfg.Image.XAI.APIKey = "key"
	p, err := NewImageProvider(cfg, "xai")
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Generate(context.Background(), GenerateRequest{Prompt: "image"})
	if err != nil || string(result.Data) != "image" {
		t.Fatalf("result = %v, error = %v", result, err)
	}
}
