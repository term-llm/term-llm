package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/restart"
)

func TestUnknownToolFollowup(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mixed, parallel bool
	}{
		{name: "unknown alone"},
		{name: "mixed", mixed: true},
		{name: "mixed parallel", mixed: true, parallel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unknown := clientToolCall("bad", "invented")
			unknown.ThoughtSig = []byte("signature")
			calls := []core.ToolCall{unknown}
			wantExecutions := 0
			if tc.mixed {
				// The direct call is registered but not explicitly advertised.
				calls = append(calls, clientToolCall("good", "Alias"), clientToolCall("other", core.SuggestCommandsToolName), clientToolCall("direct", "effect"))
				wantExecutions = 2
			}
			p := mockprovider.NewMockProvider("test").AddTurn(mockprovider.MockTurn{
				Text: "Checking.", ToolCalls: append(slices.Clone(calls), unknown),
			}).AddTextResponse("Finished.")
			e := NewEngine(p, nil)
			tool := &continuationTool{}
			if err := e.RegisterTool(tool); err != nil {
				t.Fatal(err)
			}
			var persisted []core.Message
			var metrics core.TurnMetrics
			e.SetResponseCompletedCallback(func(_ context.Context, _ int, msg core.Message, _ core.TurnMetrics) error {
				persisted = append(persisted, msg)
				return nil
			})
			e.SetTurnCompletedCallback(func(_ context.Context, turn int, msgs []core.Message, m core.TurnMetrics) error {
				if turn == 0 {
					metrics = m
					persisted = append(persisted, msgs...)
				}
				return nil
			})
			stream, err := e.Stream(t.Context(), core.Request{
				Messages: []core.Message{core.UserText("check")}, Tools: []core.ToolSpec{{Name: "Alias"}},
				ToolMap: map[string]string{"Alias": tool.Spec().Name}, ParallelToolCalls: tc.parallel, MaxTurns: 3,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var events []core.Event
			drainLifecycleEvents(t, stream, &events)
			requests := p.RecordedRequests()
			if len(requests) != 2 || visibleLifecycleText(events) != "Checking.Finished." {
				t.Fatalf("provider requests = %d, text = %q", len(requests), visibleLifecycleText(events))
			}
			if metrics.ToolCalls != len(calls) || int(tool.calls.Load()) != wantExecutions {
				t.Fatalf("metrics = %+v, registered executions = %d", metrics, tool.calls.Load())
			}
			checkUnknownToolTurn(t, persisted, calls)
			checkUnknownToolTurn(t, requests[1].Messages[1:], calls)
			var starts, failures, done int
			for _, event := range events {
				switch event.Type {
				case core.EventToolExecStart:
					starts++
				case core.EventToolExecEnd:
					if !event.ToolSuccess {
						failures++
					}
				case core.EventDone:
					done++
				}
			}
			if starts != len(calls) || failures != len(calls)-wantExecutions || done != 1 {
				t.Fatalf("starts=%d failures=%d done=%d", starts, failures, done)
			}
		})
	}
}

func checkUnknownToolTurn(t *testing.T, msgs []core.Message, calls []core.ToolCall) {
	t.Helper()
	if len(msgs) != len(calls)+1 || msgs[0].Role != core.RoleAssistant || core.MessageText(msgs[0]) != "Checking." || len(msgs[0].Parts) != len(calls)+1 {
		t.Fatalf("missing assistant calls or results: %+v", msgs)
	}
	for i, call := range calls {
		got := msgs[0].Parts[i+1].ToolCall
		if got == nil || got.ID != call.ID || got.Name != call.Name {
			t.Fatalf("call %d = %+v, want %+v", i, got, call)
		}
		result := msgs[i+1].Parts[0].ToolResult
		if result == nil || result.ID != call.ID || result.Name != call.Name || !slices.Equal(result.ThoughtSig, call.ThoughtSig) {
			t.Fatalf("result %d = %+v, want matching result for %+v", i, result, call)
		}
		if call.Name == "Alias" || call.Name == "effect" {
			if result.IsError || result.Content != "effect complete" {
				t.Fatalf("mapped tool failed: %+v", result)
			}
		} else if !result.IsError || !strings.Contains(result.Content, call.Name) {
			t.Fatalf("want unknown tool error: %+v", result)
		}
	}
}

func TestUnknownToolLimit(t *testing.T) {
	p := mockprovider.NewMockProvider("test").AddToolCall("bad", "invented", nil)
	e := NewEngine(p, nil)
	var persisted []core.Message
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		persisted = append(persisted, msgs...)
		return nil
	})
	s, err := e.Stream(t.Context(), core.Request{Tools: []core.ToolSpec{{Name: "client"}}, MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := drainStreamErr(t, s); !IsMaxTurnsExceeded(err) {
		t.Fatalf("expected turn exhaustion, got %v", err)
	}
	if len(p.RecordedRequests()) != 1 || len(persisted) != 2 || !persisted[1].Parts[0].ToolResult.IsError {
		t.Fatalf("missing final tool pair: %+v", persisted)
	}
}

func TestUnknownToolPreservesPassthrough(t *testing.T) {
	calls := []core.ToolCall{clientToolCall("exec", core.SuggestCommandsToolName), clientToolCall("map", "MappedClient")}
	p := mockprovider.NewMockProvider("test").AddTurn(mockprovider.MockTurn{ToolCalls: calls})
	e := NewEngine(p, nil)
	var persisted []core.Message
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		persisted = append(persisted, msgs...)
		return nil
	})
	s, err := e.Stream(t.Context(), core.Request{
		Tools: []core.ToolSpec{{Name: core.SuggestCommandsToolName}}, ToolMap: map[string]string{"MappedClient": "unavailable"}, MaxTurns: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var events []core.Event
	drainLifecycleEvents(t, s, &events)
	if len(p.RecordedRequests()) != 1 || len(persisted) != 1 || len(persisted[0].Parts) != 2 || slices.Contains(eventTypes(events), core.EventToolExecStart) {
		t.Fatalf("expected both calls to pass through: %+v, events=%v", persisted, eventTypes(events))
	}
}

func TestUnknownToolRestart(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "unknown alone"
		if mixed {
			name = "with mapped tool"
		}
		t.Run(name, func(t *testing.T) {
			coordinator := &restart.Coordinator{}
			root, release, err := coordinator.Root(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, closeTask := coordinator.NewTask(root)
			defer closeTask()
			stop, err := coordinator.Bind(t.Context(), func(context.Context) error { return errors.New("fixture exec") })
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			calls := []core.ToolCall{clientToolCall("bad", "invented")}
			if mixed {
				calls = append(calls, clientToolCall("good", "Alias"))
			}
			p := mockprovider.NewMockProvider("test").AddTurn(mockprovider.MockTurn{Text: "Checking.", ToolCalls: calls}).AddTextResponse("Finished.")
			tool := &continuationTool{}
			e := NewEngine(p, nil)
			if err := e.RegisterTool(tool); err != nil {
				t.Fatal(err)
			}
			e.SetResponseCompletedCallback(func(context.Context, int, core.Message, core.TurnMetrics) error {
				coordinator.Request()
				return nil
			})
			stream, err := e.Stream(ctx, core.Request{
				Messages: []core.Message{core.UserText("check")}, Tools: []core.ToolSpec{{Name: "Alias"}},
				ToolMap: map[string]string{"Alias": tool.Spec().Name}, MaxTurns: 3,
			})
			if err != nil {
				t.Fatal(err)
			}
			saved := readSuspension(t, stream)
			if tool.calls.Load() != 0 || len(saved.Pending) != len(calls)-1 || (mixed && saved.Pending[0].Name != "Alias") || (!mixed && saved.Turn != 1) {
				t.Fatalf("bad restart boundary: %+v", saved)
			}
			resumed, err := NewEngine(p, e.Tools()).Stream(t.Context(), core.Request{Resume: saved})
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if err := drainStreamErr(t, resumed); err != nil {
				t.Fatal(err)
			}
			requests := p.RecordedRequests()
			if len(requests) != 2 || int(tool.calls.Load()) != len(calls)-1 {
				t.Fatalf("provider requests=%d, executions=%d", len(requests), tool.calls.Load())
			}
			checkUnknownToolTurn(t, requests[1].Messages[1:], calls)
		})
	}
}

func TestUnknownToolAlongsideClientHandoff(t *testing.T) {
	for _, maxTurns := range []int{1, 3} {
		t.Run(fmt.Sprintf("turns=%d", maxTurns), func(t *testing.T) {
			calls := []core.ToolCall{clientToolCall("client", "webmcp__ping"), clientToolCall("bad", "invented"), clientToolCall("mapped", "MappedClient")}
			p := mockprovider.NewMockProvider("test").AddTurn(mockprovider.MockTurn{ToolCalls: calls})
			e := NewEngine(p, nil)
			var persisted []core.Message
			e.SetResponseCompletedCallback(func(_ context.Context, _ int, msg core.Message, _ core.TurnMetrics) error {
				persisted = append(persisted, msg)
				return nil
			})
			e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
				persisted = append(persisted, msgs...)
				return nil
			})
			s, err := e.Stream(t.Context(), core.Request{
				Tools: []core.ToolSpec{{Name: "webmcp__ping"}}, ToolMap: map[string]string{"MappedClient": "unavailable"}, MaxTurns: maxTurns,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var events []core.Event
			drainLifecycleEvents(t, s, &events)
			if len(p.RecordedRequests()) != 1 || !slices.Contains(eventTypes(events), core.EventDone) {
				t.Fatalf("did not return control to client: %v", eventTypes(events))
			}
			for _, ev := range events {
				if (ev.Type == core.EventToolExecStart || ev.Type == core.EventToolExecEnd) && ev.ToolCallID != "bad" {
					t.Fatalf("client call was executed: %+v", ev)
				}
			}
			if len(persisted) != 2 || len(persisted[0].Parts) != len(calls) {
				t.Fatalf("want all three calls and only the unknown error: %+v", persisted)
			}
			for i, want := range calls {
				if got := persisted[0].Parts[i].ToolCall; got == nil || got.ID != want.ID || got.Name != want.Name {
					t.Fatalf("assistant call %d = %+v, want %+v", i, got, want)
				}
			}
			if r := persisted[1].Parts[0].ToolResult; r == nil || r.ID != "bad" || !r.IsError {
				t.Fatalf("unexpected result: %+v", r)
			}
		})
	}
}
