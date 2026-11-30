package gemini

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestNativeEffortWire(t *testing.T) {
	const neon, carbon = "gemini-4-neon", "gemini-4-carbon"
	zero := int32(0)
	for _, tc := range []struct {
		name, configured, requested, effort, model, level string
		budget                                            *int32
		tools, search                                     bool
	}{
		{"configured suffix", neon + "-xhigh", "", "", neon, "XHIGH", nil, true, false},
		{"override suffix", neon + "-xhigh", carbon + "-medium", "", carbon, "MEDIUM", nil, true, false},
		{"request wins", neon + "-xhigh", carbon + "-medium", " LOW ", carbon, "LOW", nil, true, false},
		{"new model clears suffix", neon + "-xhigh", carbon, "", carbon, "", nil, false, false},
		{"3.7 omits minimal default", "gemini-3.7-flash", "", "", "gemini-3.7-flash", "", nil, false, false},
		{"legacy flash thinking", "gemini-3-flash-preview-thinking", "", "", "gemini-3-flash-preview", "HIGH", nil, true, false},
		{"legacy pro thinking override", neon, "gemini-3-pro-preview-thinking", "", "gemini-3-pro-preview", "HIGH", nil, false, false},
		{"legacy unknown flash thinking", "gemini-3.99-flash-thinking", "", "", "gemini-3.99-flash", "HIGH", nil, false, false},
		{"unknown suffix preserved", carbon + "-xhigh", "", "", carbon + "-xhigh", "", nil, false, false},
		{"unknown flash text", "gemini-3.99-flash", "", "", "gemini-3.99-flash", "", nil, false, false},
		{"unknown pro text", neon, "gemini-3.99-pro", "", "gemini-3.99-pro", "", nil, false, false},
		{"bare 2.5 text budget", "gemini-2.5-flash", "", "", "gemini-2.5-flash", "", &zero, false, false},
		{"bare 2.5 with tools", "gemini-2.5-flash", "", "", "gemini-2.5-flash", "", nil, true, false},
		{"bare flash text", "gemini-3.5-flash", "", "", "gemini-3.5-flash", "MINIMAL", nil, false, false},
		{"bare pro text", "gemini-3-pro-preview", "", "", "gemini-3-pro-preview", "LOW", nil, false, false},
		{"reset to implicit flash with tools", "gemini-3.5-flash-high", "gemini-3.5-flash", "", "gemini-3.5-flash", "", nil, true, false},
		{"explicit minimal with tools", "gemini-3.5-flash", "", "minimal", "gemini-3.5-flash", "MINIMAL", nil, true, false},
		{"search configured suffix", neon + "-high", "", "", neon, "HIGH", nil, false, true},
		{"search plus function with request override", neon, "gemini-3.6-flash-high", "minimal", "gemini-3.6-flash", "MINIMAL", nil, true, true},
		{"implicit 2.5 search", "gemini-2.5-flash", "", "", "gemini-2.5-flash", "", nil, false, true},
		{"bare search", "gemini-3.5-flash", "", "", "gemini-3.5-flash", "", nil, false, true},
		{"reset search", neon + "-high", neon, "", neon, "", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire geminiGenerateContentRequest
			var path string
			p := NewWithOptions("test-key", tc.configured, Options{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				path = r.URL.Path
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}\n\n"))}, nil
			})}})
			req := core.Request{Messages: []core.Message{core.UserText("hi")}, Search: tc.search, Model: tc.requested, ReasoningEffort: tc.effort}
			if tc.tools {
				req.Tools = []core.ToolSpec{{Name: "probe", Schema: map[string]any{"type": "object"}}}
			}
			s, err := p.Stream(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for {
				ev, err := s.Recv()
				if err == io.EOF {
					break
				}
				if err != nil || ev.Err != nil {
					t.Fatalf("stream: %v %v", err, ev.Err)
				}
			}
			if !strings.HasSuffix(path, "/"+tc.model+":streamGenerateContent") {
				t.Errorf("path = %s, want model %s", path, tc.model)
			}
			var got *geminiThinkingAPIConfig
			if wire.GenerationConfig != nil {
				got = wire.GenerationConfig.ThinkingConfig
			}
			if tc.level == "" && tc.budget == nil {
				if got != nil {
					t.Errorf("unexpected thinkingConfig: %+v", got)
				}
			} else if got == nil || string(got.ThinkingLevel) != tc.level || (got.ThinkingBudget == nil) != (tc.budget == nil) || (tc.budget != nil && *got.ThinkingBudget != *tc.budget) {
				t.Errorf("thinkingConfig = %+v, want level %q budget %v", got, tc.level, tc.budget)
			}
			if tc.tools && !hasGeminiFunctionDeclarations(wire.Tools) {
				t.Error("missing tools")
			}
			if tc.search && !hasGeminiBuiltinTools(wire.Tools) {
				t.Error("missing googleSearch")
			}
		})
	}
}

// Unsupported efforts, uncatalogued/discovered models, and uncatalogued legacy
// -thinking with tools/search must fail before any generation HTTP call.
func TestNativeRejectedThinking(t *testing.T) {
	failHTTP := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return catalogResponse(200, `{"models":[{"name":"models/gemini-3.99-flash","supportedGenerationMethods":["generateContent"]}]}`), nil
		}
		t.Errorf("unexpected generation HTTP: %s %s", r.Method, r.URL)
		return nil, io.EOF
	})}
	p := NewWithOptions("", "gemini-4-neon-xhigh", Options{Client: failHTTP})
	models, err := p.ListModels(context.Background())
	if err != nil || len(models) != 1 {
		t.Fatalf("list models: %v, %v", models, err)
	}
	for _, tc := range []struct {
		model, effort, wantModel, wantToken string
		tools, search                       bool
	}{
		{"gemini-4-carbon", "xhigh", "gemini-4-carbon", "xhigh", false, false},
		{"gemini-4-neon-high", "max", "gemini-4-neon", "max", false, false},
		{"gemini-3-pro-preview", "medium", "gemini-3-pro-preview", "medium", false, false},
		{models[0].ID, "high", models[0].ID, "high", false, false},
		{"gemini-2.5-flash", "high", "gemini-2.5-flash", "high", true, true},
		{"gemini-3.99-flash-thinking", "", "gemini-3.99-flash", "HIGH", true, false},
		{"gemini-3.99-flash-thinking", "", "gemini-3.99-flash", "HIGH", false, true},
	} {
		req := core.Request{Messages: []core.Message{core.UserText("hi")}, Model: tc.model, ReasoningEffort: tc.effort, Search: tc.search}
		if tc.tools {
			req.Tools = []core.ToolSpec{{Name: "probe"}}
		}
		s, err := p.Stream(context.Background(), req)
		if err == nil {
			s.Close()
			t.Errorf("Stream(%q,%q) should reject before HTTP", tc.model, tc.effort)
		} else if !strings.Contains(err.Error(), tc.wantModel) || !strings.Contains(err.Error(), tc.wantToken) {
			t.Errorf("uninformative error for %q/%q: %v", tc.model, tc.effort, err)
		}
	}
}

func TestFixedGatewayThinkingConfig(t *testing.T) {
	budget := int32(8192)
	p := NewWithOptions("", "gemini-4-carbon", Options{AllowThinkingWithTools: true})
	req := core.Request{ReasoningEffort: "max", Tools: []core.ToolSpec{{Name: "probe"}}}
	for _, tc := range []struct {
		level              ThinkingLevel
		budget, wantBudget *int32
	}{{"", &budget, &budget}, {"HIGH", &budget, nil}, {"", nil, nil}} {
		clone := p.WithRequestConfig(p.Model(), tc.level, tc.budget, nil)
		_, cfg, err := clone.requestThinking(req)
		if err != nil {
			t.Fatal(err)
		}
		if tc.level == "" && tc.wantBudget == nil {
			if cfg != nil {
				t.Errorf("unexpected config: %+v", cfg)
			}
			continue
		}
		if cfg == nil || cfg.ThinkingLevel != tc.level || cfg.ThinkingBudget != tc.wantBudget {
			t.Errorf("gateway thinking config = %+v; want level %q, budget %v", cfg, tc.level, tc.wantBudget)
		}
	}
}
