package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

const specStreamFixture = `{"data":{"answer":{"value":"Hello is a greeting.","page":"https://example.com/1","sources":["https://example.com/1"],"seen_at":null},"sources":[{"url":"https://example.com/1","title":"Result 1","site":"example.com","snippet":"Snippet 1","published":null,"modified":null,"cited":true,"highlights":["Passage one.","Passage two."]},{"url":"","title":"No URL","snippet":"dropped"},{"url":"https://example.com/2","title":"Result 2","site":"example.com","snippet":"Snippet fallback","cited":false}],"passages":[{"url":"https://example.com/1","title":"Result 1","text":"Passage one."}]}}`

func newSpecStreamTestServer(t *testing.T, check func(r *http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("method = %s, want GET", r.Method)
		}
		check(r)
		fmt.Fprint(w, specStreamFixture)
	}))
}

func TestSpecStreamSearcherSearch(t *testing.T) {
	var gotURL string
	ts := newSpecStreamTestServer(t, func(r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Fatalf("Authorization = %q, want Bearer test-key", got)
		}
	})
	defer ts.Close()

	searcher := NewSpecStreamSearcher(" test-key ", ts.Client())
	searcher.client.Transport = recordingRewriteTransport{base: ts.Client().Transport, target: ts.URL, gotURL: &gotURL}

	results, err := searcher.Search(context.Background(), "hello", 3)
	if err != nil {
		t.Fatalf("Search error = %v", err)
	}
	if want := specStreamBaseURL + "/web-search?num=3&q=hello&speed=fast"; gotURL != want {
		t.Fatalf("url = %q, want %q", gotURL, want)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2 (entry without URL dropped)", len(results))
	}
	if results[0].Title != "Result 1" || results[0].URL != "https://example.com/1" || results[0].Snippet != "Passage one.\nPassage two." {
		t.Fatalf("results[0] = %+v", results[0])
	}
	if results[1].Snippet != "Snippet fallback" {
		t.Fatalf("results[1].Snippet = %q, want snippet fallback", results[1].Snippet)
	}
}

func TestSpecStreamSearcherMaxResults(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, 10}, {50, 20}, {1, 1}} {
		ts := newSpecStreamTestServer(t, func(r *http.Request) {
			if r.URL.Path != "/web-search" {
				t.Fatalf("path = %s, want /web-search", r.URL.Path)
			}
			if got := r.URL.Query().Get("num"); got != strconv.Itoa(tc.want) {
				t.Fatalf("num for %d = %s, want %d", tc.in, got, tc.want)
			}
		})
		searcher := NewSpecStreamSearcher("test-key", ts.Client())
		searcher.baseURL = ts.URL
		results, err := searcher.Search(context.Background(), "hello", tc.in)
		ts.Close()
		if err != nil {
			t.Fatalf("Search error = %v", err)
		}
		if tc.in == 1 && len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
	}
}

func TestSpecStreamSearcherStatusError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		fmt.Fprint(w, `{"error":{"code":"insufficient_credit","message":"insufficient credit","details":null}}`)
	}))
	defer ts.Close()

	searcher := NewSpecStreamSearcher("test-key", ts.Client())
	searcher.client.Transport = rewriteTransport{base: ts.Client().Transport, target: ts.URL}

	_, err := searcher.Search(context.Background(), "hello", 5)
	var statusErr *providerhttp.StatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("Search error = %T %v, want 402 *providerhttp.StatusError", err, err)
	}
	if !strings.Contains(err.Error(), "insufficient credit") {
		t.Fatalf("Search error = %q, want the API message", err)
	}
}

func TestSpecStreamSearcherMalformedSuccessResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"sources":`)
	}))
	defer ts.Close()

	searcher := NewSpecStreamSearcher("test-key", ts.Client())
	searcher.client.Transport = rewriteTransport{base: ts.Client().Transport, target: ts.URL}
	if _, err := searcher.Search(context.Background(), "hello", 2); err == nil || !strings.Contains(err.Error(), "parse response") {
		t.Fatalf("Search error = %v, want parse response error", err)
	}
}

func TestSpecStreamSearcherEmptyQuery(t *testing.T) {
	if _, err := NewSpecStreamSearcher("test-key", nil).Search(context.Background(), "  ", 5); err == nil {
		t.Fatal("expected error for empty query")
	}
}

func TestSpecStreamFactoryRequiresKey(t *testing.T) {
	t.Setenv("SPECSTREAM_API_KEY", "")
	cfg := &config.Config{}
	cfg.Search.Provider = "specstream"
	if err := Available(cfg); err == nil || !strings.Contains(err.Error(), "SPECSTREAM_API_KEY") {
		t.Fatalf("Available() = %v, want SPECSTREAM_API_KEY error", err)
	}
	if _, err := NewSearcher(cfg); err == nil || !strings.Contains(err.Error(), "SPECSTREAM_API_KEY") {
		t.Fatalf("NewSearcher() = %v, want SPECSTREAM_API_KEY error", err)
	}
}

func TestSpecStreamFactoryCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, configured, env, want string
	}{
		{name: "environment", env: "env-key", want: "env-key"},
		{name: "configured", configured: "config-key", env: "env-key", want: "config-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SPECSTREAM_API_KEY", tc.env)
			cfg := &config.Config{}
			cfg.Search.Provider = "specstream"
			cfg.Search.SpecStream.APIKey = tc.configured
			if err := Available(cfg); err != nil {
				t.Fatalf("Available() = %v", err)
			}
			s, err := NewSearcher(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.(*SpecStreamSearcher).apiKey; got != tc.want {
				t.Fatalf("apiKey = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSpecStreamFactoryCredentialError(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "specstream"
	cfg.Search.SpecStream.APIKey = "file://" + t.TempDir() + "/missing-key"
	if err := Available(cfg); err != nil {
		t.Fatalf("Available must not resolve credentials: %v", err)
	}
	if _, err := NewSearcher(cfg); err == nil || !strings.Contains(err.Error(), "search.specstream.api_key") {
		t.Fatalf("NewSearcher error = %v, want credential resolution error", err)
	}
}
