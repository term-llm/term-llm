package gemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/providerhttp"
)

func catalogResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestListModelsPages(t *testing.T) {
	calls := 0
	p := NewWithOptions("test-key", "", Options{BaseURL: "https://gateway.invalid/v1beta/models?tenant=a", ExtraHeaders: func(context.Context) map[string]string { return map[string]string{"X-Gateway": "test"} }, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Path != "/v1beta/models" || r.URL.Query().Get("tenant") != "a" || r.URL.Query().Has("key") || r.Header.Get("x-goog-api-key") != "test-key" || r.Header.Get("X-Gateway") != "test" || r.Header.Get("X-Extra") != "configured" {
			t.Fatalf("unexpected catalog request: %v %v", r.URL, r.Header)
		}
		switch calls {
		case 1:
			if r.URL.Query().Has("pageToken") {
				t.Fatal("unexpected initial token")
			}
			return catalogResponse(200, `{"models":[{"name":"models/gemini-4-neon","displayName":"Gemini 4 Neon","inputTokenLimit":1000,"outputTokenLimit":50,"supportedGenerationMethods":["countTokens","generateContent"]},{"name":"models/embed","supportedGenerationMethods":["embedContent"]},{"name":"models/lyria-3.5","supportedGenerationMethods":["generateContent"]},{"name":"models/","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"a+b/c="}`), nil
		case 2:
			if r.URL.Query().Get("pageToken") != "a+b/c=" {
				t.Fatalf("bad token %v", r.URL)
			}
			return catalogResponse(200, `{"models":[{"name":"models/gemini-4-neon","supportedGenerationMethods":["generateContent"]},{"name":"models/gemma-b","supportedGenerationMethods":["generateContent"]}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected extra page")
		}
	})}})
	if err := p.SetConfiguredHeaders(map[string]string{"X-Extra": "configured", "X-Gateway": "fake", "X-Goog-Api-Key": "fake"}); err != nil {
		t.Fatal(err)
	}
	got, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(got) != 2 || got[0].ID != "gemini-4-neon" || got[0].DisplayName != "Gemini 4 Neon" || got[0].InputLimit != 1000 || got[0].OutputLimit != 50 || !slices.Equal(got[0].ReasoningEfforts, []string{"low", "medium", "high", "xhigh"}) || got[1].ID != "gemma-b" || len(got[1].ReasoningEfforts) != 0 {
		t.Fatalf("got %+v in %d requests", got, calls)
	}
}

func TestListModelsRejectsIncompleteCatalog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{{"unauthorized", 401, `{}`}, {"malformed", 200, `{"models":`}, {"cycle", 200, `{"nextPageToken":"again"}`}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			p := NewWithOptions("test-key", "", Options{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return catalogResponse(200, `{"models":[{"name":"models/a","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"again"}`), nil
				}
				if calls > 2 {
					t.Fatal("retried invalid page")
				}
				return catalogResponse(tc.status, tc.body), nil
			})}})
			got, err := p.ListModels(context.Background())
			if err == nil || got != nil {
				t.Fatalf("got %+v, err %v", got, err)
			}
			var statusErr *providerhttp.StatusError
			if tc.status != 200 && (!errors.As(err, &statusErr) || statusErr.StatusCode != tc.status) {
				t.Fatalf("err = %T %v, want StatusError(%d)", err, err, tc.status)
			}
		})
	}
}

func TestListModelsRejectsCrossOriginRedirect(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("discovery contacted the redirect destination")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	defer destination.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-key" || r.Header.Get("X-Gateway") != "test-gateway" {
			t.Error("missing credentials on initial request")
		}
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	p := NewWithOptions("test-key", "", Options{BaseURL: origin.URL + "/v1beta/models", Client: origin.Client(), ExtraHeaders: func(context.Context) map[string]string { return map[string]string{"X-Gateway": "test-gateway"} }})
	var statusErr *providerhttp.StatusError
	if _, err := p.ListModels(context.Background()); !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("err = %T %v, want StatusError(307)", err, err)
	}
}
