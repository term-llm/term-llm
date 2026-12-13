package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
)

type refusalStopGate struct{ calls atomic.Int32 }

func (g *refusalStopGate) ReviewStop(context.Context, engine.StopReview) (bool, string) {
	g.calls.Add(1)
	return true, "would nudge an ordinary stop"
}

func TestOpenCompatRefusalAfterToolSkipsStallGuard(t *testing.T) {
	tool := &countingTool{}
	var requests atomic.Int32
	old := defaultHTTPClient
	t.Cleanup(func() { defaultHTTPClient = old })
	defaultHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", tool.Spec().Name)
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"refusal":"I cannot do that."},"finish_reason":"stop"}]}`+"\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		return w.Result(), nil
	})}

	registry := engine.NewToolRegistry()
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	provider := opencompat.NewOpenAICompatProvider("https://example.test/v1", "", "model", "test")
	e := engine.NewEngine(provider, registry)
	gate := &refusalStopGate{}
	e.SetStallGuard(engine.StallGuardOptions{Gate: gate, Policy: func(string, string) engine.StallGuardPolicy {
		return engine.StallGuardPolicy{MaxNudges: 1}
	}})
	stream, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("Run the tool.")}, Model: "model", MaxTurns: 4,
		Tools: []core.ToolSpec{tool.Spec()}, ToolChoice: core.ToolChoice{Mode: core.ToolChoiceAuto},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)
	if n, calls, reviews := requests.Load(), tool.calls.Load(), gate.calls.Load(); n != 2 || calls != 1 || reviews != 0 {
		t.Fatalf("requests/tools/reviews = %d/%d/%d, want 2/1/0", n, calls, reviews)
	}
}
