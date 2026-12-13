package opencompat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompatTerminationReason(t *testing.T) {
	providers := []struct {
		name        string
		newProvider func(string) Provider
	}{
		{"compat", func(url string) Provider { return NewOpenAICompatProvider(url, "key", "model", "test") }},
		{"xai", func(url string) Provider { return &XAIProvider{baseURL: url, apiKey: "key", model: "model"} }},
		{"venice", func(url string) Provider {
			return &VeniceProvider{OpenAICompatProvider: NewOpenAICompatProvider(url, "key", "model", "Venice")}
		}},
	}
	cases := []struct {
		name       string
		reason     string
		wantReason string
		deltas     []string
		tool       bool
		text       string
		wantError  bool
		apiError   bool
	}{
		{name: "stop", reason: "stop", text: "hello"},
		{name: "split refusal then stop", reason: "stop", wantReason: "refusal", text: "I cannot help.",
			deltas: []string{`{"content":null,"refusal":"I cannot"}`, `{"refusal":" "}`, `{"refusal":"help."}`}},
		{name: "mirrored refusal", reason: "stop", wantReason: "refusal", text: "No.",
			deltas: []string{`{"content":"No.","refusal":"No."}`}},
		{name: "content and refusal", reason: "stop", wantReason: "refusal", text: "Sorry. No.",
			deltas: []string{`{"content":"Sorry. ","refusal":"No."}`}},
		{name: "refusal without finish reason", wantReason: "refusal", text: "Sorry. No.",
			deltas: []string{`{"content":"Sorry. "}`, `{"refusal":"No."}`}},
		{name: "null and empty refusal", reason: "stop", text: "hello",
			deltas: []string{`{"content":"hello","refusal":null}`, `{"refusal":""}`}},
		{name: "error after refusal", reason: "stop", text: "No.", apiError: true, wantError: true,
			deltas: []string{`{"refusal":"No."}`}},
		{name: "tool", reason: "tool_calls", tool: true},
		{name: "text limit", reason: "length", text: "hello"},
		{name: "tool limit", reason: "length", tool: true, wantError: true},
		{name: "empty limit", reason: "length", wantError: true},
		{name: "filtered", reason: "content_filter", text: "hello"},
		{name: "raw unknown", reason: " vendor_reason ", text: "hello"},
		{name: "missing", text: "hello"},
		{name: "error after reason", reason: " vendor_reason ", text: "hello", apiError: true, wantError: true},
	}
	for _, provider := range providers {
		for _, tc := range cases {
			t.Run(provider.name+"/"+tc.name, func(t *testing.T) {
				old := defaultHTTPClient
				t.Cleanup(func() { defaultHTTPClient = old })
				defaultHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "text/event-stream")
					deltas := tc.deltas
					if deltas == nil {
						deltas = []string{fmt.Sprintf(`{"content":%q}`, tc.text)}
					}
					for _, delta := range deltas {
						fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\n", delta)
					}
					if tc.tool {
						io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]}}]}\n\n")
					}
					fmt.Fprintf(w, "data: {\"choices\":[{\"finish_reason\":%q}]}\n\n", tc.reason)
					if tc.apiError {
						io.WriteString(w, "data: {\"error\":{\"message\":\"test failure\"}}\n\n")
					}
					io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
					return w.Result(), nil
				})}
				s, err := provider.newProvider("https://example.test/v1").Stream(context.Background(), Request{Messages: []Message{UserText("hi")}})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var done, errorEvents, tools int
				var text string
				for {
					ev, err := s.Recv()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					switch ev.Type {
					case EventDone:
						done++
						if want := cmp.Or(tc.wantReason, tc.reason); ev.TerminationReason != want {
							t.Errorf("reason = %q, want %q", ev.TerminationReason, want)
						}
					case EventError:
						errorEvents++
						if !tc.wantError {
							t.Fatalf("unexpected error: %v", ev.Err)
						}
						if tc.apiError {
							if !strings.Contains(ev.Err.Error(), "API error: test failure") {
								t.Fatalf("unexpected API error: %v", ev.Err)
							}
						} else {
							var limit *OutputLimitError
							if !errors.As(ev.Err, &limit) || limit.DebugFields()["termination_reason"] != tc.reason {
								t.Fatalf("expected output limit with raw reason: %v", ev.Err)
							}
						}
						var fields interface{ DebugFields() map[string]any }
						if !errors.As(ev.Err, &fields) || fields.DebugFields()["termination_reason"] != tc.reason {
							t.Fatalf("missing raw reason on error: %v", ev.Err)
						}
					case EventToolCall:
						tools++
					case EventTextDelta:
						text += ev.Text
					}
				}
				wantDone, wantErrors, wantTools := 1, 0, 0
				if tc.wantError {
					wantDone, wantErrors = 0, 1
				} else if tc.tool {
					wantTools = 1
				}
				if done != wantDone || errorEvents != wantErrors || tools != wantTools || text != tc.text {
					t.Fatalf("done/errors/tools/text = %d/%d/%d/%q, want %d/%d/%d/%q", done, errorEvents, tools, text, wantDone, wantErrors, wantTools, tc.text)
				}
			})
		}
	}
}
