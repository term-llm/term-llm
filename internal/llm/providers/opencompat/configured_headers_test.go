package opencompat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompatibleConfiguredHeadersKeepAttributionAndScope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/outside" {
			t.Error("followed a redirect outside the compatible API root")
			return
		}
		for key, want := range map[string]string{"Authorization": "Bearer native", "HTTP-Referer": "https://app.example", "X-Title": "App", "X-Extra": "gateway", "X-Session": "request"} {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s %s = %q, want %q", r.URL.Path, key, got, want)
			}
		}
		switch r.URL.Path {
		case "/api/models":
			fmt.Fprint(w, `{"data":[{"id":"gateway-model"}]}`)
		case "/api/chat/completions":
			http.Redirect(w, r, "/outside", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	p := NewOpenRouterProvider("native", "gateway-model", "https://app.example", "App")
	p.SetBaseURL(server.URL + "/api")
	p.SetRequestHeaders(func(context.Context) map[string]string { return map[string]string{"X-Session": "request"} })
	extras := map[string]string{"authorization": "fake", "http-referer": "fake", "x-title": "fake", "x-session": "fake", "x-extra": "gateway"}
	if err := p.SetConfiguredHeaders(extras); err != nil {
		t.Fatal(err)
	}
	extras["x-extra"] = "mutated"
	if models, err := p.ListModels(context.Background()); err != nil || len(models) != 1 {
		t.Fatalf("ListModels = %v, %v", models, err)
	}
	resp, err := p.MakeChatRequest(context.Background(), OAIChatRequest{Model: "gateway-model"})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want refusal to follow 307", resp.StatusCode)
	}
}

func TestCompatibleScopedHTTPErrorParsesBeforeRedacting(t *testing.T) {
	const wireBody = `{"error":{"message":"rejected message"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Gateway"); got != "message" {
			t.Errorf("X-Gateway = %q, want message", got)
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, wireBody)
	}))
	defer server.Close()
	p := NewOpenAICompatProviderFull(server.URL, "", "native", "model", "compatible", nil)
	if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "message"}); err != nil {
		t.Fatal(err)
	}
	resp, err := p.MakeChatRequest(context.Background(), OAIChatRequest{Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	status := newOpenAICompatStatusErrorFromResponse("compatible", resp)
	if got, want := status.Error(), "compatible API error (status 400): rejected [redacted]"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if got := status.ProtocolBody(); got != wireBody {
		t.Errorf("protocol body = %q, want %q", got, wireBody)
	}
}

func TestXAIConfiguredHeadersReachEachDataPlaneRoute(t *testing.T) {
	seen := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer native" || r.Header.Get("X-Extra") != "gateway" {
			t.Errorf("missing native auth or configured extras on %s", r.URL.Path)
		}
		seen <- r.URL.Path
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	p := NewXAIProvider("native", "grok-test")
	p.SetBaseURL(server.URL + "/api")
	if err := p.SetConfiguredHeaders(map[string]string{"Authorization": "fake", "X-Extra": "gateway"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"chat/completions", "responses"} {
		resp, err := p.makeHTTPRequest(context.Background(), p.baseURL+"/"+path, []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for _, want := range []string{"/api/models", "/api/chat/completions", "/api/responses"} {
		if got := <-seen; got != want {
			t.Fatalf("path = %s, want %s", got, want)
		}
	}
}

func TestCompatibleExactChatURLUsesHeadersButHasNoCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/exact" || r.URL.RawQuery != "route=one" {
			t.Errorf("unexpected request to %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Gateway") != "extra" {
			t.Error("exact endpoint did not receive configured header")
		}
		http.Redirect(w, r, "/exact?route=other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	p := NewOpenAICompatProviderFull("", server.URL+"/exact?route=one", "native", "model", "compatible", nil)
	if err := p.SetConfiguredHeaders(map[string]string{"X-Gateway": "extra"}); err != nil {
		t.Fatal(err)
	}
	resp, err := p.MakeChatRequest(context.Background(), OAIChatRequest{Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want a blocked redirect", resp.StatusCode)
	}
	if models, err := p.ListModels(context.Background()); err == nil || models != nil {
		t.Fatalf("ListModels = %v, %v, want no catalog without base_url", models, err)
	}
}
