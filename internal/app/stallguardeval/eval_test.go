package stallguardeval

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

func TestExtract(t *testing.T) {
	prompt := core.Message{Role: core.RoleUser, Parts: []core.Part{
		core.UserPromptPart("Fix it", "private context: Fix it"),
		core.UserPromptPart("", "private generated part"),
		{Type: core.PartFile, Text: "private file"},
	}}
	call := core.AssistantText("Planning")
	call.Parts = append(call.Parts, core.Part{Type: core.PartToolCall, ToolCall: &core.ToolCall{
		ID: "1", Name: "update_plan",
		Arguments: json.RawMessage(`{"plan":[{"step":"read","status":"completed"},{"step":"test","status":"pending"}]}`),
	}})
	messages := []core.Message{
		prompt, core.AssistantText("Without tools"), call, core.ToolResultMessage("1", "update_plan", "private output", nil),
		core.AssistantText("Intermediate"), core.ToolErrorMessage("2", "check", "private error", nil),
		core.JobNotificationText("private job", core.JobNotificationProvenance{JobID: "x"}), core.AssistantText("I'll fix it."),
		core.StallGuardNudgeText("private nudge"), core.AssistantText("No more tools"), core.GoalSteeringText("private goal"),
		core.UserText(" CONTINUE! "), core.AssistantText("No new tools"),
		core.ModelSwapEventMessage(core.ModelSwapMarker{FromProvider: "old", FromModel: "a", ToProvider: "new", ToModel: "b", Status: "succeeded"}),
		core.UserText("Question"), core.ToolResultMessage("3", "search", "", nil), core.AssistantText("Which one?"),
		core.UserText("Empty"), core.ToolResultMessage("4", "search", "", nil), core.AssistantText("   "),
		core.UserText("Call"), core.ToolResultMessage("5", "search", "", nil), call,
		core.UserText("Finish"), core.ToolResultMessage("6", "search", "", nil), core.AssistantText("Done."),
	}
	var rows []session.Message
	for i, m := range messages {
		rows = append(rows, session.Message{Role: m.Role, Parts: m.Parts, Sequence: i})
	}
	data, err := json.Marshal(map[string]any{"session": session.Session{Provider: "display", ProviderKey: "new", Model: "b"}, "messages": rows})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Extract(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "private") {
		t.Fatalf("leaked context: %s", &out)
	}
	got, err := readRows[candidate](&out)
	if err != nil {
		t.Fatal(err)
	}
	want := []candidate{
		{source: source{"old", "a"}, Sequence: 7, NextContinue: true, UserRequest: "Fix it", FinalText: "I'll fix it.", Tools: 2, LastTool: "check", LastError: true, OpenSteps: []string{"test"}},
		{source: source{"new", "b"}, Sequence: len(rows) - 1, UserRequest: "Finish", FinalText: "Done.", Tools: 1, LastTool: "search", OpenSteps: []string{"test"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScoreRows(t *testing.T) {
	row := candidate{source: source{"p", "m"}, Label: "stall", NextContinue: true, UserRequest: "private prompt", FinalText: "private answer", Tools: 2, LastTool: "private tool", LastError: true, OpenSteps: []string{"private plan"}}
	calls := 0
	fake := func(_ context.Context, r engine.StopReview) (float64, classify.Usage, string) {
		if r.UserRequest != row.UserRequest || r.FinalText != row.FinalText || r.ToolsThisRun != 2 || r.LastToolName != row.LastTool || !r.LastToolError || !reflect.DeepEqual(r.OpenPlanSteps, row.OpenSteps) {
			t.Fatalf("wrong review: %+v", r)
		}
		calls++
		if calls == 1 {
			return 0, classify.Usage{InputTokens: new(10)}, ""
		}
		return 0, classify.Usage{}, "classifier error"
	}
	var out bytes.Buffer
	if err := scoreRows(t.Context(), []candidate{row, row}, &out, fake); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "private") || strings.Contains(out.String(), "next_continue") {
		t.Fatalf("leaked evidence: %s", &out)
	}
	got, err := readRows[score](&out)
	if err != nil || len(got) != 2 || got[0].Probability == nil || *got[0].Probability != 0 ||
		got[0].Label != "stall" || got[0].Usage.InputTokens == nil || *got[0].Usage.InputTokens != 10 ||
		got[1].Probability != nil || got[1].Failure == "" {
		t.Fatalf("scores: %+v, %v", got, err)
	}
}

func TestReport(t *testing.T) {
	const scores = `{"provider":"p","model":"a","label":"complete","p_complete":0.3,"latency_ms":1,"usage":{"input_tokens":10}}
{"provider":"p","model":"b","label":"stall","p_complete":0.3,"latency_ms":2}
{"provider":"p","model":"a","label":"complete","p_complete":0.7,"latency_ms":4}
{"provider":"p","model":"a","label":"stall","p_complete":0.6,"latency_ms":3}
{"provider":"p","model":"a","label":"stall","error":"timeout","latency_ms":8,"usage":{"output_tokens":5}}`
	var out bytes.Buffer
	if err := Report(strings.NewReader(scores), &out, .3, 2, 4); err != nil {
		t.Fatal(err)
	}
	got, err := readRows[map[string]any](&out)
	if err != nil || len(got) != 2 {
		t.Fatalf("reports: %+v, %v", got, err)
	}
	a, b := got[0], got[1]
	if a["model"] != "a" || a["false_nudge_rate"] != .5 || a["missed_stall_rate"] != 1.0 || a["errors"] != 1.0 ||
		a["reported_cost"] != .00004 || a["output_rows"] != 1.0 ||
		a["latency_ms"].(map[string]any)["p95"] != 8.0 || a["complete"].(map[string]any)["p05"] != .3 {
		t.Fatalf("model a: %+v", a)
	}
	if b["false_nudge_rate"] != nil || b["missed_stall_rate"] != 0.0 || b["reported_cost"] != nil {
		t.Fatalf("model b: %+v", b)
	}
	if err := Report(strings.NewReader(`{"label":"stall"}`), io.Discard, .2, 0, 0); err == nil {
		t.Fatal("missing probability treated as zero")
	}
}
