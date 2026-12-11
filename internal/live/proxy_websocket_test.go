package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestScopedGeminiLiveUsesHeaderNotQueryCredential(t *testing.T) {
	checked := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.Header.Get("x-goog-api-key") != "scoped-live-token" || r.Header.Get("X-Term-LLM-Proxy-App") != "term-llm" {
			t.Errorf("scoped credential/attribution handshake was wrong")
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		if err = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}}); err != nil {
			return
		}
		checked <- true
		for {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	root := server.URL + "/gemini-live/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Token: "scoped-live-token"}}); err != nil {
		t.Fatal(err)
	}
	cfg := config.LiveConfig{Provider: config.LiveProviderGemini}
	cfg.Gemini.APIKey = "scoped-live-token"
	cfg.Gemini.BaseURL = "ws://" + strings.TrimPrefix(root, "http://")
	cfg.Gemini.Headers = map[string]string{"X-Gateway": "$(exit 7)"}
	session, err := NewGeminiProvider(cfg).Start(context.Background(), "", SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	<-checked
	if err := session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAILiveClearsExtraHeadersAtDelegatedOperations(t *testing.T) {
	t.Setenv("OPENAI_ORG_ID", "direct-organization")
	t.Setenv("OPENAI_PROJECT_ID", "direct-project")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer proxy-key" || r.Header.Get("X-Term-LLM-Proxy-App") != "term-llm" {
			t.Errorf("wrong scoped identity on %s: %v", r.URL.Path, r.Header)
		}
		if r.Header.Get("X-Gateway") != "" || r.Header.Get("OpenAI-Organization") != "" || r.Header.Get("OpenAI-Project") != "" {
			t.Errorf("client extras reached delegated operation %s: %v", r.URL.Path, r.Header)
		}
		if r.URL.Path == "/nested/realtime/calls" {
			w.Header().Set("Location", "/nested/realtime/calls/rtc_delegated")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "v=0\r\n")
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	root := server.URL + "/nested"
	// Deliberately register the operation subtree rather than the configured
	// API base; the call and sideband use HTTP and WebSocket counterparts.
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root + "/realtime", Kind: "openai", Token: "proxy-key"}}); err != nil {
		t.Fatal(err)
	}
	cfg := config.LiveConfig{Provider: config.LiveProviderOpenAI}
	cfg.OpenAI.APIKey = "proxy-key"
	cfg.OpenAI.Model = "my-realtime-model"
	cfg.OpenAI.BaseURL = root
	cfg.OpenAI.Headers = map[string]string{"X-Gateway": "$(exit 7)"}
	session, err := NewOpenAIProvider(cfg, server.Client()).Start(context.Background(), "v=0\r\n", SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
}
