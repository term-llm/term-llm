package factory

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestCompatFactorySendsConfiguredHeaders(t *testing.T) {
	for _, kind := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		t.Run(string(kind), func(t *testing.T) {
			seen := make(chan http.Header, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Clone()
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()
			cfg := &config.ProviderConfig{
				Type:           kind,
				URL:            server.URL + "/v1/chat/completions",
				Model:          "test-model",
				ResolvedAPIKey: "test-key",
				Headers: map[string]string{
					"X-Discourse-AI-Site": " keegan ",
					"X-Blank":             "",
					"Authorization":       "Bearer override",
					"content-type":        "text/plain",
				},
			}
			provider, err := Create(string(kind), cfg, Options{})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stream, err := provider.Stream(ctx, core.Request{Messages: []core.Message{core.UserText("hello")}})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = stream.Recv()
			stream.Close()
			var got http.Header
			select {
			case got = <-seen:
			case <-ctx.Done():
				t.Fatal("no request reached configured endpoint")
			}
			if v := got.Get("X-Discourse-AI-Site"); v != "keegan" {
				t.Errorf("X-Discourse-AI-Site = %q, want %q", v, "keegan")
			}
			if _, ok := got["X-Blank"]; ok {
				t.Errorf("blank header was sent")
			}
			if v := got.Get("Authorization"); v != "Bearer test-key" {
				t.Errorf("Authorization = %q, want the API key", v)
			}
			if v := got.Get("Content-Type"); v != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", v)
			}
		})
	}
}
