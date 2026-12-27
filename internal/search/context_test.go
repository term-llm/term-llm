package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

func TestContextNativeFactoryHighlights(t *testing.T) {
	t.Setenv("CONTEXT_DEV_API_KEY", "synthetic-context-key")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodPost || r.URL.Path != "/gateway/web/search" || r.Header.Get("Authorization") != "Bearer synthetic-context-key" {
			t.Error("incorrect request contract")
		}
		var body struct {
			Query             string
			NumResults        int
			HighlightsOptions struct{ Enabled bool }
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Query != "query" || body.NumResults != 20 || !body.HighlightsOptions.Enabled {
			t.Error("incorrect search options")
		}
		fmt.Fprint(w, `{"results":[{"title":"Title","url":"https://example.com/","description":"Description","highlights":{"code":"SUCCESS","highlights":["First","Second"]}}]}`)
	}))
	defer server.Close()
	cfg := &config.Config{}
	cfg.Search.Provider = "context"
	cfg.Search.Context.BaseURL = server.URL + "/gateway"
	if err := Available(cfg); err != nil {
		t.Fatal(err)
	}
	searcher, err := NewSearcher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := searcher.Search(context.Background(), "query", 99)
	if err != nil || len(rows) != 1 || rows[0].Snippet != "First\nSecond" || requests != 1 {
		t.Fatalf("native search result: %v / %v", rows, err)
	}
}

func TestContextResponseAndPrivacy(t *testing.T) {
	key := `synthetic-"\-context-key`
	status, response := 200, `{"results":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(status)
		fmt.Fprint(w, response)
	}))
	defer server.Close()
	s := NewContextSearcher(key, nil)
	s.baseURL = server.URL
	cases := []struct {
		name, body, snippet string
		bad                 bool
	}{
		{"empty", `{"results":[]}`, "", false},
		{"description", `{"results":[{"title":"T","url":"https://example.com","description":"Description","highlights":{"code":"FAILED","message":"untrusted diagnostic"}}]}`, "Description", false},
		{"empty-passages", `{"results":[{"title":"T","url":"https://example.com","description":"Description","highlights":{"code":"SUCCESS","highlights":[]}}]}`, "Description", false},
		{"missing", `{}`, "", true},
		{"null", `{"results":null}`, "", true},
		{"malformed", `{"results":1}`, "", true},
		{"partial", `{"results":[],"partial":true}`, "", true},
		{"trailing", `{"results":[]} trailing`, "", true},
		{"nullrow", `{"results":[null]}`, "", true},
		{"nullpassage", `{"results":[{"title":"T","url":"https://example.com","highlights":{"code":"SUCCESS","highlights":[null]}}]}`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response = tc.body
			rows, err := s.Search(context.Background(), "query", 1)
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v", err)
			}
			if tc.snippet != "" && (len(rows) != 1 || rows[0].Snippet != tc.snippet) {
				t.Fatalf("rows = %v", rows)
			}
		})
	}
	for _, code := range []int{301, 400, 401, 402, 403, 429, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			status, response = code, fmt.Sprintf("untrusted %s", key)
			_, err := s.Search(context.Background(), "query", 1)
			var typed *providerhttp.StatusError
			if err == nil || !errors.As(err, &typed) || typed.HTTPStatusCode() != code || strings.Contains(fmt.Sprintf("%+v", err), key) || strings.Contains(err.Error(), "untrusted") {
				t.Fatalf("unsafe or untyped error: %v", err)
			}
		})
	}
}

func TestContextPreflightAndRedirect(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.Redirect(w, r, "/leak", 302) }))
	defer server.Close()
	s := NewContextSearcher("synthetic-context-key", nil)
	s.baseURL = server.URL
	for _, q := range []string{"", "  ", strings.Repeat("é", 501), string([]byte{0xff})} {
		if _, err := s.Search(context.Background(), q, 1); err == nil {
			t.Fatal("invalid query accepted")
		}
	}
	if requests != 0 {
		t.Fatal("invalid input sent to provider")
	}
	if _, err := s.Search(context.Background(), "query", 1); err == nil || requests != 1 {
		t.Fatal("redirect followed")
	}
}
