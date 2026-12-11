package providerhttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestNormalizeHeaders(t *testing.T) {
	got, err := NormalizeHeaders(map[string]string{
		" x-gateway ": " route ", "X-Blank": " ", "authorization": "ignored", "X-Internal-Identity": "ignored", "Sec-WebSocket-Protocol": "ignored",
	}, "x-internal-identity")
	if err != nil || len(got) != 1 || got["X-Gateway"] != "route" {
		t.Fatalf("NormalizeHeaders = %v, %v", got, err)
	}
	for _, raw := range []map[string]string{
		{"X-Gate": "same", "x-gate": "other"},
		{"X-Thing": "redact-me\r\nX-Other: foo"},
		{"Bad\nName": "redact-me"},
	} {
		if _, err := NormalizeHeaders(raw); err == nil || strings.Contains(err.Error(), "redact-me") {
			t.Fatalf("expected a redacted validation error, got %v", err)
		}
	}
}

func TestScopedHTTPHeaders(t *testing.T) {
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("out-of-scope redirect was followed")
	}))
	defer foreign.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/inside", "/api/allowed", "/api/redirect", "/api/path-redirect":
			if r.Header.Get("X-Gateway") != "secret" || r.Header.Get("X-Owned") != "protocol" {
				t.Error("expected scoped extra and adapter-owned value")
			}
		default:
			if r.Header.Get("X-Gateway") != "" {
				t.Error("out-of-scope request received extra header")
			}
		}
		switch r.URL.Path {
		case "/api/allowed":
			http.Redirect(w, r, "/api/inside", http.StatusTemporaryRedirect)
		case "/api/redirect":
			http.Redirect(w, r, foreign.URL, http.StatusTemporaryRedirect)
		case "/api/path-redirect":
			http.Redirect(w, r, "/api-other", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	values := map[string]string{"X-Gateway": "secret", "X-Owned": "config"}
	client := WithHeaders(server.Client(), server.URL+"/api", false, values)
	values["X-Gateway"] = "changed"
	for _, tc := range []struct {
		path string
		code int
	}{{"/api/inside", 200}, {"/api/allowed", 200}, {"/api-other", 200}, {"/api/redirect", 307}, {"/api/path-redirect", 307}, {"/api/%2e%2e/other", 200}} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Owned", "protocol")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.code || req.Header.Get("X-Gateway") != "" {
			t.Errorf("%s returned %d or modified the caller request", tc.path, resp.StatusCode)
		}
	}
}

func TestScopedHTTPHeadersDoNotFollowNewDelegation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/start" {
			t.Error("redirect entered a separate delegated API root")
			return
		}
		http.Redirect(w, r, "/api/delegated/models", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if err := proxyclient.Register([]proxyclient.Binding{{Root: srv.URL + "/api/delegated", Token: "proxy-fixture"}}); err != nil {
		t.Fatal(err)
	}
	client := WithHeaders(srv.Client(), srv.URL+"/api", false, map[string]string{"X-Gateway": "direct-only"})
	resp, err := client.Get(srv.URL + "/api/start")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("unexpected redirect status %d", resp.StatusCode)
	}
}

func TestScopedHeadersRedactReflectedErrors(t *testing.T) {
	const secret = "gateway-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Reflection", r.Header.Get("X-Gateway"))
		w.Header().Set("Retry-After-Ms", "1500")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"code":401,"message":"rejected: `+r.Header.Get("X-Gateway")+`"}`)
	}))
	defer srv.Close()
	for _, timeout := range []time.Duration{0, time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			client := WithHeaders(&http.Client{Timeout: timeout}, srv.URL, false, map[string]string{"X-Gateway": secret, "X-Enable": "1"})
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(body), `"code":401`) || resp.Header.Get("Retry-After-Ms") != "1500" || resp.Header.Get("X-Reflection") != secret {
				t.Fatal("redaction changed protocol metadata or raw response bytes")
			}
			status := NewStatusError("gateway", resp, body)
			if strings.Contains(status.Error(), secret) || strings.Contains(status.Body, secret) || status.ProtocolBody() != string(body) || DiagnosticHeaders(resp).Get("X-Reflection") != "[redacted]" {
				t.Fatal("expected redacted diagnostics and intact protocol payload")
			}
			if delay, ok := status.RetryAfterDelay(); !ok || delay.Milliseconds() != 1500 {
				t.Fatalf("retry delay = %v, %v", delay, ok)
			}
			if resp.Request.Header.Get("X-Gateway") != "" {
				t.Fatal("response request exposed the outbound secret header")
			}
		})
	}
}

func TestScopeFingerprint(t *testing.T) {
	parts := []string{"provider", "endpoint", "key"}
	first := ScopeFingerprint(parts, map[string]string{"x-gateway": "one", "X-Other": "two"})
	if first != ScopeFingerprint(parts, map[string]string{"x-other": "two", "X-Gateway": "one"}) {
		t.Fatal("header identity was not canonical")
	}
	if first == ScopeFingerprint(parts, map[string]string{"x-gateway": "two", "X-Other": "two"}) {
		t.Fatal("different gateway tenant reused identity")
	}
}
