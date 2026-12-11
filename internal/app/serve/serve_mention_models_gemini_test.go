package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestGeminiMentionExplicitCatalogBypassesCaches(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := &serveServer{cfgRef: mentionTestConfig("work")}
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, Model: "local", BaseURL: "http://127.0.0.1:1", APIKey: "test-key"}
	s.cfgRef.Providers["work"] = pc
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.mentionSearch.CloseAndDrain(ctx, func() {}); err != nil {
			t.Error(err)
		}
	})
	catalog, _ := modelcatalog.ResolveGemini(s.cfgRef, "work")
	s.setCachedModelsForProvider("work", []core.ModelInfo{{ID: "wrong"}})
	s.setCachedModelsForProvider(catalog.RowsKey(), []core.ModelInfo{{ID: "scoped"}})
	check := func(want string) {
		t.Helper()
		got, pending := s.mentionSearch.ModelOptions(s, "work", true, time.Now())
		if pending || len(got) != 1 || got[0].ID != want {
			t.Fatalf("options = %+v, pending = %t, want only %q", got, pending, want)
		}
	}
	check("scoped") // fresh picker rows answer without another refresh
	pc.Models = []string{"local"}
	s.cfgRef.Providers["work"] = pc
	check("local")
}

func TestGeminiMentionDiscoveryRotatesInFlightScope(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "credential")
	rotate := func(key string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rotate("old")
	started, release := make(chan struct{}, 1), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-goog-api-key")
		switch key {
		case "old":
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		case "new":
		default:
			http.Error(w, "unexpected key", http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, `{"models":[{"name":"models/%s","supportedGenerationMethods":["generateContent"]}]}`, key)
	}))
	defer upstream.Close()
	s := &serveServer{cfgRef: mentionTestConfig("work")}
	s.cfgRef.Providers["work"] = config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: upstream.URL, APIKey: "file://" + path}
	drain := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.mentionSearch.CloseAndDrain(ctx, func() {}); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(drain)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s.setCachedModelsForProvider("work", []core.ModelInfo{{ID: "unscoped"}})
	if got, pending := s.mentionSearch.ModelOptions(s, "work", true, time.Now()); !pending || len(got) != 0 {
		t.Fatalf("first scope = %+v, pending = %t", got, pending)
	}
	waitMentionSignal(t, started)
	rotate("new")
	waitMentionCondition(t, func() bool {
		got, pending := s.mentionSearch.ModelOptions(s, "work", true, time.Now())
		if len(got) > 0 && (len(got) != 1 || got[0].ID != "new") {
			t.Fatalf("rotated scope leaked rows: %+v", got)
		}
		return !pending && len(got) == 1
	})

	// Wait for the old response to be processed, not merely written by the HTTP server.
	unblock()
	drain()
	if got, pending := s.mentionSearch.ModelOptions(s, "work", true, time.Now()); pending || len(got) != 1 || got[0].ID != "new" {
		t.Fatalf("after late response: options=%+v pending=%t; want only new", got, pending)
	}
	if got, pending := s.mentionSearch.ModelOptions(s, "work", false, time.Now()); pending || len(got) != 0 {
		t.Fatalf("offline discovery used a scope that requires reading a file: %v, pending=%t", got, pending)
	}
}
