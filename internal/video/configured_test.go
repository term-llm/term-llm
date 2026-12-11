package video

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/venice"
)

func TestConfiguredProviderRequests(t *testing.T) {
	retrievals := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Gateway") != "feature" || r.Header.Get("X-Shared") != "shared" || r.Header.Get("X-Suppressed") != "" {
			t.Error("video gateway headers did not honor inheritance and feature overrides")
		}
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("provider-managed auth or encoding changed")
		}
		switch r.URL.Path {
		case "/proxy/video/quote":
			fmt.Fprint(w, `{"quote":1}`)
		case "/proxy/video/queue":
			fmt.Fprint(w, `{"model":"synthetic","queue_id":"job"}`)
		case "/proxy/video/retrieve":
			retrievals++
			if retrievals == 1 {
				fmt.Fprint(w, `{"status":"PROCESSING"}`)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			fmt.Fprint(w, "video")
		case "/proxy/video/complete":
			fmt.Fprint(w, `{"success":true}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"venice": {
		BaseURL: s.URL + "/proxy", Headers: map[string]string{"X-Gateway": "shared", "X-Shared": "shared", "X-Suppressed": "shared"},
	}}}
	cfg.Image.Venice.BaseURL = s.URL + "/proxy/"
	cfg.Image.Venice.Headers = map[string]string{"x-gateway": "feature", "x-suppressed": "", "Authorization": "spoof", "Content-Type": "spoof"}
	p, err := NewConfiguredVeniceProvider(cfg, "key")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := Request{Model: "synthetic", Prompt: "test"}
	if _, err := p.Quote(ctx, req); err != nil {
		t.Fatal(err)
	}
	job, err := p.Queue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := p.Retrieve(ctx, *job, false, false); err != nil || r.Done || r.Status != "PROCESSING" {
		t.Fatalf("pending retrieval = %v, error = %v", r, err)
	}
	if r, err := p.Retrieve(ctx, *job, false, false); err != nil || !r.Done || string(r.Data) != "video" {
		t.Fatalf("completed retrieval = %v, error = %v", r, err)
	}
	if err := p.Complete(ctx, *job); err != nil {
		t.Fatal(err)
	}
}

func TestVeniceVideoCatalogSeparatesHeaderSelectedTenants(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/models?type=video" || r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Gateway") != "first" {
			t.Error("catalog did not use the authenticated media endpoint")
		}
		fmt.Fprint(w, `{"data":[{"id":"synthetic","type":"video","model_spec":{"constraints":{"durations":["6s"]}}}]}`)
	}))
	defer s.Close()
	cfg := &config.Config{}
	cfg.Image.Venice.BaseURL = s.URL
	cfg.Image.Venice.Headers = map[string]string{"X-Gateway": "first"}
	endpoint, err := cfg.ResolveFeatureEndpoint("venice", "image.venice.base_url", cfg.Image.Venice.BaseURL, venice.BaseURL, cfg.Image.Venice.Headers)
	if err != nil {
		t.Fatal(err)
	}
	models, err := venice.FetchMediaModels(context.Background(), endpoint.Client(s.Client()), "key", endpoint.BaseURL, "video")
	if err != nil {
		t.Fatal(err)
	}
	if err := venice.StoreMediaModels(venice.CatalogScope(endpoint, "key"), "video", models); err != nil {
		t.Fatal(err)
	}
	p, err := NewConfiguredVeniceProvider(cfg, "key")
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Model: "synthetic", Duration: "5s"}
	if err := p.ValidateRequest(req); err == nil || !strings.Contains(err.Error(), "cached constraints") {
		t.Fatalf("expected matching cache to reject duration, got %v", err)
	}
	cfg.Image.Venice.Headers["X-Gateway"] = "second"
	p, err = NewConfiguredVeniceProvider(cfg, "key")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateRequest(req); err != nil {
		t.Fatalf("another tenant's cache rejected duration: %v", err)
	}
}
