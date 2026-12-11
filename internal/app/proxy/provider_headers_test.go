package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// Provider client-config headers are injected upstream by the proxy, lose to
// route substitutions, and are never advertised through client discovery.
func TestProviderClientHeadersInjectedUpstreamNotAdvertised(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.Header.Get("X-Discourse-AI-Site"); got != "sam" {
			t.Errorf("provider header = %q, want sam", got)
		}
		if got := r.Header.Get("X-Upstream-Key"); got != "Real one" {
			t.Errorf("route substitution = %q, want route value to win", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()

	s := testService(t)
	r := route("frontier", "/frontier/", up.URL+"/v1/", "X-Caller-Key", "one")
	client := proxyprofile.ClientProviderConfig{Model: "CDCK/MoM", Headers: map[string]string{
		"X-Discourse-AI-Site": "sam",
		"X-Upstream-Key":      "provider-loses",
	}}
	configure(t, s, Config{
		Routes:    []Route{r},
		Providers: map[string]Provider{"frontier": {Label: "Frontier", Client: &client}},
	}, map[string]material{"one": {Value: "one"}})
	token := caller(t, s, "frontier")

	// A caller-supplied value must not override the proxy's literal.
	req := httptest.NewRequest("POST", "/frontier/chat/completions", strings.NewReader("{}"))
	req.Header.Set("X-Caller-Key", "Local "+token)
	req.Header.Set("X-Discourse-AI-Site", "spoofed")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent || hits.Load() != 1 {
		t.Fatalf("forward = %d hits %d: %s", rr.Code, hits.Load(), rr.Body)
	}

	c, _, err := s.store.createCaller("discovery", []string{"frontier"}, s.snap)
	if err != nil {
		t.Fatal(err)
	}
	disc := httptest.NewRecorder()
	s.clientProviders(disc, c, false, false)
	body := disc.Body.String()
	if !strings.Contains(body, "CDCK/MoM") || strings.Contains(body, "X-Discourse-AI-Site") || strings.Contains(body, `"headers"`) {
		t.Fatalf("discovery leaked or lost config: %s", body)
	}
}

func TestProviderClientHeadersOnlyAdvertisedConfigIsDropped(t *testing.T) {
	cfg := &proxyprofile.ClientProviderConfig{Headers: map[string]string{"X-Site": "a"}}
	if got := cfg.Advertised(); got != nil {
		t.Fatalf("headers-only config advertised as %+v", got)
	}
	if len(cfg.Headers) != 1 {
		t.Fatal("Advertised mutated stored config")
	}
}
