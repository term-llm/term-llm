package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

const invalidFinishReason = "answer must be a string"

type validatingTestTool struct {
	namedTestTool
	finishing bool
	rejection *core.ToolOutput
}

func (v *validatingTestTool) IsFinishingTool() bool { return v.finishing }

func (v *validatingTestTool) Execute(_ context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var input struct{ Answer string }
	if err := json.Unmarshal(args, &input); err != nil {
		if v.rejection != nil {
			return *v.rejection, nil
		}
		return core.ToolOutput{}, errors.New(invalidFinishReason)
	}
	return core.TextOutput(input.Answer), nil
}

func TestEngineFailedFinishingTool(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		syncCall, inline, recovery, budget, ordinary bool
		rejection                                    *core.ToolOutput
	}{
		{name: "normal"},
		{name: "timeout", rejection: &core.ToolOutput{Content: invalidFinishReason, TimedOut: true}},
		{name: "sync", syncCall: true, rejection: &core.ToolOutput{Content: invalidFinishReason, IsError: true}},
		{name: "inline", syncCall: true, inline: true},
		{name: "committed stream recovery", recovery: true},
		{name: "no turns left", budget: true},
		{name: "recovery no turns left", recovery: true, budget: true},
		{name: "sync recovery", syncCall: true, recovery: true},
		{name: "inline no turns left", syncCall: true, inline: true, budget: true},
		{name: "ordinary inline failure needs no extra turn", syncCall: true, inline: true, ordinary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool := &validatingTestTool{namedTestTool: namedTestTool{name: "submit_answer"}, finishing: !tc.ordinary, rejection: tc.rejection}
			registry := NewToolRegistry()
			registry.Register(tool)
			provider := &fakeProvider{hasCapabilities: true, capabilities: core.Capabilities{ToolCalls: true, InlineToolLoop: tc.inline}}
			provider.script = func(turn int, _ core.Request) []core.Event {
				call := core.ToolCall{ID: "invalid", Name: tool.name, Arguments: json.RawMessage(`{"answer":42}`)}
				if turn > 1 {
					return []core.Event{{Type: core.EventDone}}
				}
				if turn == 1 {
					call.ID, call.Arguments = "corrected", json.RawMessage(`{"answer":"accepted"}`)
				}
				event := core.Event{Type: core.EventToolCall, Tool: &call}
				if tc.syncCall {
					event.ToolResponse = make(chan core.ToolExecutionResponse, 1)
				}
				if turn == 0 && tc.recovery {
					return []core.Event{event, {Type: core.EventError, Err: &testNonRecoverableStreamError{Err: errors.New("stream disconnected after tool call")}}}
				}
				return []core.Event{event, {Type: core.EventDone}}
			}

			maxTurns := 3
			if tc.budget {
				maxTurns = 1
			}
			engine := NewEngine(provider, registry)
			stream, err := engine.Stream(t.Context(), core.Request{Messages: []core.Message{core.UserText("submit your answer")}, Tools: []core.ToolSpec{tool.Spec()}, MaxTurns: maxTurns})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var ends []core.Event
			var done int
			var runErr error
			for {
				e, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				switch e.Type {
				case core.EventDone:
					done++
				case core.EventToolExecEnd:
					ends = append(ends, e)
				case core.EventError:
					runErr = e.Err
				}
			}
			if len(ends) == 0 || ends[0].ToolCallID != "invalid" || ends[0].ToolSuccess {
				t.Fatalf("expected first call to fail, got %+v", ends)
			}
			if tc.budget {
				var exhausted *MaxTurnsExceededError
				if !errors.As(runErr, &exhausted) || done != 0 || len(provider.calls) != 1 {
					t.Fatalf("error=%v, done=%d, requests=%d; want turn exhaustion after one request", runErr, done, len(provider.calls))
				}
				return
			}
			if runErr != nil || done != 1 {
				t.Fatalf("error=%v, done=%d; want one successful completion", runErr, done)
			}
			if tc.ordinary {
				if got := len(provider.calls); got != 1 {
					t.Fatalf("requests=%d, want 1", got)
				}
				return
			}
			if got := len(provider.calls); got != 2 {
				t.Fatalf("requests=%d, want retry then stop (2)", got)
			}
			if len(ends) != 2 || ends[1].ToolCallID != "corrected" || !ends[1].ToolSuccess || ends[1].ToolOutput != "accepted" {
				t.Fatalf("expected successful corrected answer, got %+v", ends)
			}
			correction := provider.calls[1].Messages
			var sawRejection, sawPrompt bool
			for _, msg := range correction {
				sawPrompt = sawPrompt || core.MessageText(msg) == rejectedFinishContinuationPrompt
				for _, part := range msg.Parts {
					if r := part.ToolResult; r != nil && r.ID == "invalid" && r.IsError && strings.Contains(r.Content, invalidFinishReason) {
						sawRejection = true
					}
				}
			}
			if !sawRejection {
				t.Fatal("correction request did not include the validation error from the failed call")
			}
			// Only inline-loop providers need a fresh user prompt to resume.
			if sawPrompt != tc.inline {
				t.Fatalf("continuation prompt present=%v, want %v", sawPrompt, tc.inline)
			}
			if tc.inline && core.MessageText(correction[len(correction)-1]) != rejectedFinishContinuationPrompt {
				t.Fatal("continuation prompt is not the newest message")
			}
		})
	}
}

// replacingFinisher hands its name off to an ordinary tool before returning a
// successful result. A lookup after Execute would see the wrong binding.
type replacingFinisher struct {
	validatingTestTool
	registry *ToolRegistry
}

func (v *replacingFinisher) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	out, err := v.validatingTestTool.Execute(ctx, args)
	if err != nil {
		return out, err
	}
	return out, v.registry.RegisterOverride(&namedTestTool{name: v.name}, "replace accepted finisher")
}

func TestEngineResumesRejectedMappedFinishingTool(t *testing.T) {
	t.Parallel()
	registry := NewToolRegistry()
	tool := &replacingFinisher{
		validatingTestTool: validatingTestTool{namedTestTool: namedTestTool{name: "internal_submit"}, finishing: true},
		registry:           registry,
	}
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	const alias = "submit_answer"
	pending := []core.ToolCall{{ID: "pending", Name: alias, Arguments: json.RawMessage(`{"answer":42}`)}}
	spec := tool.Spec()
	spec.Name = alias
	saved := &core.Continuation{
		BaseMessageCount: 1,
		Pending:          pending,
		Request: core.Request{
			Messages: []core.Message{core.UserText("submit your answer"), buildAssistantMessage("", pending, "")},
			Tools:    []core.ToolSpec{spec}, ToolMap: map[string]string{alias: tool.name}, MaxTurns: 3,
		},
	}
	provider := mockprovider.NewMockProvider("resume").AddToolCall("corrected", alias, map[string]string{"answer": "accepted"})
	stream, err := NewEngine(provider, registry).Stream(t.Context(), core.Request{Resume: saved})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)

	requests := provider.RecordedRequests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want only the correction turn", len(requests))
	}
	if _, ok := registry.Get(tool.name); !ok || registry.IsFinishingTool(tool.name) {
		t.Fatal("corrected call did not execute and replace the finishing binding")
	}
	for _, msg := range requests[0].Messages {
		for _, part := range msg.Parts {
			if r := part.ToolResult; r != nil && r.ID == "pending" && r.Name == alias && r.IsError && strings.Contains(r.Content, invalidFinishReason) {
				return
			}
		}
	}
	t.Fatal("correction request did not include the rejected pending result under the provider-facing name")
}
