package ollama

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestOllamaGatewayHeadersAndCatalogScope(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	var tagsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Header.Get("X-Tenant")
		credential := r.Header.Get("Authorization")
		var model string
		switch {
		case tenant == "secret-tenant-a" && credential == "Bearer secret-key-a":
			model = "model-a"
		case tenant == "secret-tenant-b" && credential == "Bearer secret-key-a":
			model = "model-b"
		case tenant == "secret-tenant-a" && credential == "Bearer secret-key-b":
			model = "model-c"
		case tenant == "secret-tenant-a" && credential == "":
			model = "model-d"
		default:
			t.Errorf("unexpected gateway identity on %s", r.URL.Path)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		contentType := "application/json"
		if r.URL.Path == "/gateway/api/tags" {
			contentType = ""
		}
		if r.Header.Get("Content-Type") != contentType || r.Header.Get("Accept") != "" || r.Header.Get("X-Invalid") != "" {
			t.Errorf("unexpected protocol or invalid header on %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/gateway/api/tags":
			tagsCalls.Add(1)
			fmt.Fprintf(w, `{"models":[{"name":%q}]}`, model)
		case "/gateway/api/show":
			fmt.Fprint(w, `{"capabilities":["thinking"],"parameters":"num_ctx 8192","model_info":{"test.context_length":32768}}`)
		case "/gateway/api/chat":
			if model != "model-a" {
				t.Error("chat did not preserve its original identity")
			}
			fmt.Fprintln(w, `{"message":{"content":"ok"},"done":true,"done_reason":"stop"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	root := srv.URL + "/gateway/"
	for _, tc := range []struct{ tenant, key, model string }{
		{"secret-tenant-a", "secret-key-a", "model-a"},
		{"secret-tenant-b", "secret-key-a", "model-b"},
		{"secret-tenant-a", "secret-key-b", "model-c"},
		{"secret-tenant-a", "", "model-d"},
	} {
		opts := Options{APIKey: tc.key, Headers: map[string]string{
			"x-tenant": tc.tenant, "authorization": "forged", "content-type": "forged",
			"accept": "forged", "x-invalid": "bad\r\nvalue",
		}}
		if got := GetCachedOllamaModelInfos(root, opts); len(got) > 0 {
			t.Fatalf("catalog for %s mixed with another identity: %v", tc.model, got)
		}
		for range 2 {
			if err := RefreshOllamaModelsIfStale(ctx, root, tc.model, opts); err != nil {
				t.Fatalf("refresh for %s: %v", tc.model, err)
			}
		}
		infos := GetCachedOllamaModelInfos(strings.TrimSuffix(root, "/"), opts)
		if len(infos) != 1 || infos[0].ID != tc.model || infos[0].ConfiguredContext != 8192 || !slices.Equal(infos[0].ReasoningEfforts, ollamaReasoningEfforts) {
			t.Fatalf("wrong scoped metadata for %s: %v", tc.model, infos)
		}
		if tc.model == "model-a" {
			p := New(root, tc.model, opts)
			opts.Headers["x-tenant"] = "changed-after-construction"
			s, err := p.Stream(ctx, core.Request{Messages: []core.Message{core.UserText("hello")}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.Recv(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := tagsCalls.Load(); got != 4 {
		t.Fatalf("tags requests = %d, want exactly one per distinct scope", got)
	}
	if got := GetCachedOllamaModelInfos(root, Options{}); len(got) > 0 {
		t.Fatalf("public scope received private cache: %v", got)
	}

	entries, err := filepath.Glob(filepath.Join(cacheHome, "term-llm", "*-models.json"))
	if err != nil || len(entries) != 4 {
		t.Fatalf("expected four catalog files, got %d: %v", len(entries), err)
	}
	for _, entry := range entries {
		body, err := os.ReadFile(entry)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(filepath.Base(entry)+string(body), "secret-") {
			t.Fatal("catalog persisted connection secrets")
		}
	}
}

func TestOllamaConcurrentRefreshSeparatesGatewayScopes(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	tags := make(chan string, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			tenant := r.Header.Get("X-Tenant")
			tags <- tenant
			select {
			case <-release:
				fmt.Fprintf(w, `{"models":[{"name":%q}]}`, tenant)
			case <-r.Context().Done():
			}
		case "/api/show":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer cancel() // Unblock fixture handlers before closing the server on failure.

	results := make(chan error, 2)
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		go func() {
			results <- RefreshOllamaModelsIfStale(ctx, srv.URL, "", Options{Headers: map[string]string{"X-Tenant": tenant}})
		}()
	}
	seen := make(map[string]bool)
	for range 2 {
		select {
		case tenant := <-tags:
			seen[tenant] = true
		case <-ctx.Done():
			t.Fatal("different gateway identities did not get independent in-flight requests")
		}
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if !seen["tenant-a"] || !seen["tenant-b"] {
		t.Fatalf("unexpected gateway identities: %v", seen)
	}
}

func TestOllamaGatewayRedirectScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		path string
	}{
		{"header path escape", Options{Headers: map[string]string{"X-Tenant": "secret"}}, "/outside"},
		{"bearer origin escape", Options{APIKey: "secret"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("followed redirect to another origin")
			}))
			defer other.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/gateway/api/tags" {
					t.Error("followed redirect outside the gateway path")
					return
				}
				target := tc.path
				if target == "" {
					target = other.URL + "/gateway/api/tags"
				}
				http.Redirect(w, r, target, http.StatusTemporaryRedirect)
			}))
			defer srv.Close()
			if _, err := New(srv.URL+"/gateway", "", tc.opts).ListModels(context.Background()); err == nil {
				t.Fatal("expected redirect to be rejected")
			}
		})
	}
}

func TestOllamaDelegationUsesOnlyProxyCallerIdentity(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer proxy-caller" || r.Header.Get("X-Term-LLM-Proxy-App") != "term-llm" || r.Header.Get("X-Tenant") != "" {
			t.Error("request did not preserve the proxy identity boundary")
		}
		switch r.URL.Path {
		case "/delegated/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"delegated-model"}]}`)
		case "/delegated/api/show":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	root := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/delegated"
	preBindingKey := New(root, "", Options{}).cacheKey
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: "ollama", Token: "proxy-caller"}}); err != nil {
		t.Fatal(err)
	}
	p := New(root, "", Options{APIKey: "upstream-key", Headers: map[string]string{"X-Tenant": "upstream-secret"}})
	if p.BaseURL() != root || p.cacheKey == preBindingKey || p.cacheKey != New(root, "", Options{}).cacheKey {
		t.Fatal("delegated identity did not define the actual endpoint and cache scope")
	}
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := GetCachedOllamaModelInfos(root, Options{}); len(got) != 1 || got[0].ID != "delegated-model" {
		t.Fatalf("delegated catalog unavailable: %v", got)
	}
}
