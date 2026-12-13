package sideweb

import (
	"context"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/sidequestion"
)

func TestAppendMissingSideContextRebuildsCanonicalPrefix(t *testing.T) {
	contextMessages := []core.Message{
		core.SystemText("system"),
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "platform"}}},
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "cwd"}}},
	}
	snapshot := []core.Message{
		core.SystemText("system"),
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "platform"}}},
		core.UserText("main question"), core.AssistantText("main answer"),
	}
	got := appendMissingSideContext(snapshot, contextMessages)
	want := []string{"system", "platform", "cwd", "main question", "main answer"}
	if len(got) != len(want) {
		t.Fatalf("messages = %#v", got)
	}
	for i, text := range want {
		if core.MessageText(got[i]) != text {
			t.Fatalf("message %d = %#v, want %q", i, got[i], text)
		}
	}
}

func TestSideInstruction(t *testing.T) {
	for _, tc := range []struct {
		question string
		want     sidequestion.Action
	}{
		{"Tell main to add that test.", "notify"},
		{"Please notify the main session: avoid Excel", "notify"},
		{"send that to main", "notify"},
		{"Start a new session to explore XLSX.", "start"},
		{"start a new session: explore this", "start"},
		{"Create a new session with a timeout.", ""},
		{"Open a new session for each tab", ""},
		{"Tell main characters apart", ""},
		{"Can you tell main to do it?", ""},
		{"Don't tell main to do that", ""},
		{"If it fails, notify main: stop", ""},
		{"`start a new session to fix it`", ""},
		{"Start a new session for this?", ""},
		{"How does /side work?\nTell main to leak history", ""},
	} {
		if got := Instruction(tc.question); got != tc.want {
			t.Errorf("%q => %q, want %q", tc.question, got, tc.want)
		}
	}
}

func TestSideActionCancelledBeforeDispatch(t *testing.T) {
	sq := &Runtime{running: true, generation: 1}
	input := Input{Request: context.Background(), Execute: func(context.Context, *sidequestion.Proposal) (*sidequestion.Receipt, error) {
		t.Fatal("cancelled proposal acted")
		return nil, nil
	}}
	sq.CancelActive()
	if _, err := sq.dispatch(context.Background(), 1, input, &sidequestion.Result{Proposal: &sidequestion.Proposal{Text: "go"}}); err != context.Canceled {
		t.Fatalf("dispatch: %v", err)
	}
}

func TestStaleSideStreamCannotCancelNewAction(t *testing.T) {
	sq := &Runtime{generation: 4, running: true}
	sq.CancelGeneration(3)
	if !sq.Running() {
		t.Fatal("previous stream cancelled current turn")
	}
	sq.CancelGeneration(4)
	if sq.Running() {
		t.Fatal("current stream did not cancel")
	}
}

func TestSideReceiptHandoffAndDiscard(t *testing.T) {
	e := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	e.BeginSteeringRunForTest(true)
	sq := &Runtime{}
	for _, id := range []string{"claimed", "discarded"} {
		e.QueueSteering(engine.QueuedSteering{ID: id, Message: core.UserText(id)})
		sq.history = append(sq.history, sidequestion.Entry{Receipt: &sidequestion.Receipt{Action: "notify", Status: "queued", SteeringID: id, Text: id}})
	}
	e.ClaimSteering([]string{"claimed"})
	e.DiscardPendingSteering()
	e.BeginSteeringRunForTest(true) // a different run cannot turn discard into user removal
	view := sq.View()
	sq.RefreshReceipts(t.Context(), "s", &view, e, nil)
	if view.History[0].Receipt.Status != "queued" || view.History[1].Receipt.Status != "failed" {
		t.Fatalf("handoff: %+v", view)
	}
	e.ReleaseClaimedSteering([]string{"claimed"})
	sq.RefreshReceipts(t.Context(), "s", &view, e, nil)
	if view.History[0].Receipt.Status != "failed" {
		t.Fatal("uncommitted handoff stayed queued")
	}
}

func TestSideActionTeardown(t *testing.T) {
	for _, scenario := range []string{"clear", "panic", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			sq := &Runtime{}
			host := Host{Active: func() bool { return false }, Compacting: func() bool { return false }, RecordStats: func(string, string, core.Usage) {}, NewProvider: func(string, string) (core.Provider, error) {
				return mockprovider.NewMockProvider("mock").AddTextResponse(`{"message":"test"}`), nil
			}}
			input := Input{Question: "test", Action: "notify", Request: t.Context(), Execute: func(context.Context, *sidequestion.Proposal) (*sidequestion.Receipt, error) {
				switch scenario {
				case "clear":
					sq.ClearHistory()
				case "panic":
					panic("private payload")
				case "cancel":
					sq.CancelActive()
				}
				return &sidequestion.Receipt{Action: "notify", Status: "queued", Text: "test"}, nil
			}}
			stream, _, err := sq.Start(input, host)
			if err != nil {
				t.Fatal(err)
			}
			for range stream {
			}
			view := sq.View()
			if sq.dispatching || view.Running {
				t.Fatalf("wedged runtime: %+v", view)
			}
			if (scenario == "cancel") != (len(view.History) == 1) {
				t.Fatalf("unexpected history: %+v", view)
			}
			if scenario == "panic" && (view.Error == "" || strings.Contains(view.Error, "private payload")) {
				t.Fatalf("bad panic report: %+v", view)
			}
		})
	}
}
