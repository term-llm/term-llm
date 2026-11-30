package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
)

type geminiSwitchTransport func(*http.Request) (*http.Response, error)

func (f geminiSwitchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A model-only switch replaces the whole selection: the old XHIGH must not
// override a new suffix, fail on an incompatible model, or survive a reset.
// Conversely an effort explicitly queued for the target must not be discarded.
func TestEngineGeminiRuntimeSwitch(t *testing.T) {
	const initial = "gemini-4-neon"
	for _, tc := range []struct {
		name, target, effort, wireModel, level string
		reject                                 bool
	}{
		{"legacy thinking", "gemini-3-flash-preview-thinking", "", "gemini-3-flash-preview", "HIGH", false},
		{"portable suffix", "gemini-4-carbon-medium", "", "gemini-4-carbon", "MEDIUM", false},
		{"bare Carbon clears Neon xhigh", "gemini-4-carbon", "", "gemini-4-carbon", "", false},
		{"bare same-model reset", initial, "", initial, "", false},
		{"bare model without levels", "gemini-2.5-flash", "", "gemini-2.5-flash", "", false},
		{"explicit effort overrides target suffix", "gemini-4-carbon-medium", "low", "gemini-4-carbon", "LOW", false},
		{"explicit incompatible effort", "gemini-4-carbon", "xhigh", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []geminiSwitchWireRequest
			client := &http.Client{Transport: geminiSwitchTransport(func(r *http.Request) (*http.Response, error) {
				var req geminiSwitchWireRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				req.path = r.URL.Path
				requests = append(requests, req)
				part := `{"text":"ok"}`
				if len(requests) == 1 {
					part = `{"functionCall":{"id":"probe-1","name":"blocking_tool","args":{}}}`
				}
				body := fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"parts\":[%s]},\"finishReason\":\"STOP\"}]}\n\n", part)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			reg := NewToolRegistry()
			tool := newBlockingTool(1)
			reg.Register(tool)
			e := NewEngine(gemini.NewWithOptions("test", initial+"-xhigh", gemini.Options{BaseURL: "https://gemini.invalid/models", Client: client}), reg)
			stream, err := e.Stream(t.Context(), core.Request{Model: initial, ReasoningEffort: "xhigh", Messages: []core.Message{core.UserText("use probe")}, Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: 3})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			switches := 0
			var runErr error
			for {
				ev, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				switch ev.Type {
				case core.EventToolExecStart:
					if tc.effort == "" {
						e.QueueRequestModelSwitch(tc.target)
					} else {
						e.QueueRequestRuntimeSwitch(tc.target, tc.effort)
					}
					close(tool.release)
				case core.EventModelSwitch:
					switches++
					if ev.PreviousModel != initial || ev.Model != tc.target || ev.ReasoningEffort != tc.effort || ev.PreviousReasoningEffort != "xhigh" {
						t.Errorf("switch %s/%s -> %s/%s", ev.PreviousModel, ev.PreviousReasoningEffort, ev.Model, ev.ReasoningEffort)
					}
				case core.EventError:
					runErr = ev.Err
				}
			}
			if switches != 1 {
				t.Fatalf("got %d switches, want 1; run err: %v", switches, runErr)
			}
			if tc.reject {
				if runErr == nil || !strings.Contains(runErr.Error(), tc.target) || !strings.Contains(runErr.Error(), tc.effort) {
					t.Fatalf("want error naming incompatible target and effort, got %v", runErr)
				}
				if len(requests) != 1 {
					t.Fatalf("invalid selection reached HTTP: %d requests", len(requests))
				}
			} else {
				if runErr != nil || len(requests) != 2 {
					t.Fatalf("got %d requests, err=%v", len(requests), runErr)
				}
				requests[1].check(t, tc.wireModel, tc.level)
			}
			requests[0].check(t, initial, "XHIGH")
		})
	}
}

type geminiSwitchWireRequest struct {
	path             string
	Tools            []json.RawMessage
	GenerationConfig struct {
		ThinkingConfig *struct{ ThinkingLevel string }
	}
}

func (r geminiSwitchWireRequest) check(t *testing.T, model, level string) {
	t.Helper()
	if r.path != "/models/"+model+":streamGenerateContent" || len(r.Tools) == 0 {
		t.Errorf("path=%s tools=%d, want %s with tools", r.path, len(r.Tools), model)
	}
	cfg := r.GenerationConfig.ThinkingConfig
	if (cfg == nil) != (level == "") || (cfg != nil && cfg.ThinkingLevel != level) {
		t.Errorf("thinkingConfig=%+v, want level %q", cfg, level)
	}
}
