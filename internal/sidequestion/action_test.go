package sidequestion

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

func prepareAction(t *testing.T, p core.Provider, action Action) *Turn {
	t.Helper()
	lane := new(Lane)
	t.Cleanup(lane.Close)
	r := TurnRequest{
		Action: action, ReasoningEffort: "high", ReasoningMode: "thinking", Question: "Please send that.", SessionID: "private",
		Anchor:      Anchor{Messages: mainTranscript()},
		NewProvider: func(string, string) (core.Provider, error) { return p, nil },
	}
	turn, err := lane.PrepareTurn(r)
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func runSilent(t *testing.T, turn *Turn) (Result, error) {
	t.Helper()
	return turn.Run(t.Context(), func(e core.Event) { t.Errorf("unexpected event %s", e.Type) })
}

func TestActionNative(t *testing.T) {
	for _, tc := range []struct {
		action     Action
		name, args string
		want       Proposal
	}{
		{ActionNotify, "interject_main", `{"message":" Verify widget loading. "}`, Proposal{Text: "Verify widget loading."}},
		{ActionStart, "start_session", `{"prompt":"Verify widget loading.","title":"Loader"}`, Proposal{Title: "Loader", Text: "Verify widget loading."}},
	} {
		t.Run(string(tc.action), func(t *testing.T) {
			p := mockprovider.NewMockProvider("native").
				WithCapabilities(core.Capabilities{ToolCalls: true, SupportsToolChoice: true}).
				AddTurn(mockprovider.MockTurn{
					ToolCalls: []core.ToolCall{{Name: tc.name, Arguments: json.RawMessage(tc.args)}},
					Usage:     core.Usage{OutputTokens: 8},
				})
			turn := prepareAction(t, p, tc.action)
			result, err := runSilent(t, turn)
			if err != nil || result.Proposal == nil || *result.Proposal != tc.want || result.Usage.OutputTokens != 8 || result.Response != "" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if _, err := runSilent(t, turn); err == nil || len(p.Requests) != 1 {
				t.Fatal("action was repeatable")
			}
			req := p.Requests[0]
			if req.ReasoningEffort != "" || req.Responses.ReasoningMode != "" || !req.Ephemeral || req.SessionID != "" || req.MaxTurns != 1 || req.Search || req.ParallelToolCalls || req.ToolMap != nil ||
				len(req.Tools) != 1 || req.Tools[0].Name != tc.name || req.ToolChoice != (core.ToolChoice{Mode: core.ToolChoiceName, Name: tc.name}) {
				t.Fatalf("unexpected request %+v", req)
			}
			encoded, err := json.Marshal(result)
			if err != nil || strings.Contains(string(encoded), "Verify") || strings.Contains(string(encoded), `"receipt"`) {
				t.Fatalf("serialized proposal: %s", encoded)
			}
		})
	}
}

func TestActionIsolatedFromBranch(t *testing.T) {
	lane := new(Lane)
	defer lane.Close()
	live := newForkableProvider("live")
	replay := mockprovider.NewMockProvider("inline").WithCapabilities(core.Capabilities{ToolCalls: true, SupportsToolChoice: true, InlineToolLoop: true}).AddTextResponse(`{"message":"Verify widget loading."}`)
	r := laneTurnRequest(live, replay, "What changed?")
	first, err := lane.PrepareTurn(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	before := lane.RequestPrefix()
	r.Action = ActionNotify
	r.Question = "Tell main to verify that."
	r.History = []Entry{{Question: "expired", Response: "expired"}}
	for range HistoryLimit {
		r.History = append(r.History, Entry{Question: "history", Response: "answer"})
	}
	turn, err := lane.PrepareTurn(r)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runSilent(t, turn)
	if err != nil || result.Proposal == nil || result.Proposal.Text != "Verify widget loading." || turn.Mode() != TurnReplay {
		t.Fatalf("unexpected result: %+v %v", result, err)
	}
	req := replay.Requests[0]
	msgs := req.Messages
	policy := msgs[len(msgs)-2]
	if !req.Ephemeral || len(req.Tools) != 0 || req.ToolMap != nil || req.ToolChoice != (core.ToolChoice{}) ||
		!reflect.DeepEqual(msgs[:len(r.Anchor.Messages)], r.Anchor.Messages) || policy.Role != core.RoleDeveloper || !strings.Contains(policy.Parts[0].Text, `{"message"`) ||
		strings.Contains(messageText(msgs), "expired") || len(msgs) != len(r.Anchor.Messages)+HistoryLimit*2+2 || msgs[len(msgs)-1].Parts[0].Text != r.Question {
		t.Fatalf("bad replay: %+v", req)
	}
	if !reflect.DeepEqual(before, lane.RequestPrefix()) || live.forks != 1 || len(lane.Usage()) != 1 {
		t.Fatal("action mutated branch")
	}
	r.Action = ""
	r.Question = "Next?"
	next, err := lane.PrepareTurn(r)
	if err != nil {
		t.Fatal(err)
	}
	if next.Mode() != TurnResume || !reflect.DeepEqual(next.Request().Messages, append(before, core.UserText(r.Question))) {
		t.Fatal("action leaked into resume")
	}
}

func TestActionRefusesOversizedQuestionAndUnknownTarget(t *testing.T) {
	p := &byteBudgetedProvider{MockProvider: mockprovider.NewMockProvider("cli"), budget: 2048}
	r := laneTurnRequest(newForkableProvider("live"), p, strings.Repeat("x", 3000))
	r.Action = ActionStart
	lane := new(Lane)
	defer lane.Close()
	if _, err := lane.PrepareTurn(r); err == nil {
		t.Fatal("silently truncated action")
	}
	r.Action = "other"
	r.Question = "send it"
	if _, err := lane.PrepareTurn(r); err == nil {
		t.Fatal("accepted unknown action")
	}
}

type actionEvents struct {
	*mockprovider.MockProvider
	events []core.Event
}

func (p actionEvents) Stream(ctx context.Context, _ core.Request) (core.Stream, error) {
	return corestream.New(ctx, func(_ context.Context, send corestream.Sender) error {
		for _, event := range p.events {
			if err := send.Send(event); err != nil {
				return err
			}
		}
		return nil
	}), nil
}

func TestActionStream(t *testing.T) {
	valid := core.Event{Type: core.EventToolCall, Tool: &core.ToolCall{Name: "interject_main", Arguments: json.RawMessage(`{"message":"secret"}`)}}
	text := core.Event{Type: core.EventTextDelta, Text: `{"message":"secret"}`}
	usage := core.Event{Type: core.EventUsage, Use: &core.Usage{InputTokens: 7}}
	discard := core.Event{Type: core.EventAttemptDiscard}
	done := core.Event{Type: core.EventDone, TerminationReason: "completed"}
	for _, tc := range []struct {
		name            string
		native, success bool
		events          []core.Event
	}{
		{"multiple", true, false, []core.Event{valid, valid, usage}},
		{"no call", true, false, []core.Event{text, usage}},
		{"unexpected", true, false, []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{Name: "other", Arguments: valid.Tool.Arguments}}, usage}},
		{"partial", true, false, []core.Event{{Type: core.EventToolCall}, valid, usage}},
		{"mixed", true, false, []core.Event{text, valid, usage}},
		{"late error", true, false, []core.Event{valid, usage, done, {Type: core.EventError, Err: errors.New("secret")}}},
		{"truncated", false, false, []core.Event{text, usage, {Type: core.EventDone, TerminationReason: "length"}}},
		{"fallback tool", false, false, []core.Event{text, valid, usage}},
		{"execution", false, false, []core.Event{text, {Type: core.EventToolExecStart}, usage}},
		{"discard calls", true, true, []core.Event{valid, valid, usage, discard, valid, usage, done}},
		{"discard text", false, true, []core.Event{text, usage, discard, text, usage, done}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := actionEvents{mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true, SupportsToolChoice: tc.native}), tc.events}
			result, err := runSilent(t, prepareAction(t, p, ActionNotify))
			if (err == nil) != tc.success || (result.Proposal != nil) != tc.success || result.Usage.InputTokens != 7 || result.Response != "" || (err != nil && strings.Contains(err.Error(), "secret")) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestActionJSONValidation(t *testing.T) {
	for _, input := range []string{"plain text", `{"title":"a","prompt":"b"`, `{"title":"a"}`, `{"title":null,"prompt":"b"}`, `{"Title":"a","prompt":"b"}`, `{"title":"a","prompt":"b","extra":true}`, `{"title":"a","prompt":"b","prompt":"c"}`, `{"title":"a","prompt":"b"}{}`, `{"title":"a\nb","prompt":"b"}`, `{"title":"a","prompt":"` + strings.Repeat("x", 4097) + `"}`} {
		p := mockprovider.NewMockProvider("mock").AddTextResponse(input)
		result, err := runSilent(t, prepareAction(t, p, ActionStart))
		if err == nil || result.Proposal != nil || result.Response != "" {
			t.Errorf("accepted %.80q", input)
		}
	}
	p := mockprovider.NewMockProvider("mock").AddTextResponse(`{"title":"","prompt":""}`)
	result, err := runSilent(t, prepareAction(t, p, ActionStart))
	if err != nil || result.Proposal != nil || !result.Synthetic || result.Response == "" {
		t.Fatalf("decline: %+v %v", result, err)
	}
}

func TestActionReceiptJSON(t *testing.T) {
	receipt := &Receipt{Action: ActionNotify, Status: "queued", Text: "Verify loading.", SteeringID: "steer"}
	for _, v := range []any{Entry{Receipt: receipt}, Result{Receipt: receipt, Proposal: &Proposal{Text: "private"}}} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"action": "notify", "status": "queued", "text": "Verify loading.", "steering_id": "steer"}
		if !reflect.DeepEqual(fields["receipt"], want) || strings.Contains(string(raw), "private") {
			t.Fatalf("unexpected receipt JSON: %s", raw)
		}
	}
}

func TestActionSingleJSONFence(t *testing.T) {
	for _, prefix := range []string{"", "Preamble\n"} {
		p := mockprovider.NewMockProvider("cli").AddTextResponse(prefix + "```json\n{\"message\":\"test\"}\n```")
		result, err := runSilent(t, prepareAction(t, p, ActionNotify))
		if (err == nil) != (prefix == "") || (result.Proposal != nil) != (prefix == "") {
			t.Fatalf("%q: %+v %v", prefix, result, err)
		}
	}
}
