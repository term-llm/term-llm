package serve

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestTranscriptReloadPreservesToolDurationsWithoutExposingResults(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	for _, msg := range []core.Message{
		core.UserText("run commands"),
		{Role: core.RoleAssistant, ResponseID: "first", Parts: []core.Part{
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "shell"}},
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "wait", Name: "wait_script"}},
		}},
		{Role: core.RoleTool, ResponseID: "first", Parts: []core.Part{
			{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "wait", Name: "wait_script", DurationMs: 12250, IsError: true}},
			{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call", Name: "shell", DurationMs: 3010, Content: "private output"}},
		}},
		core.UserText("again"),
		{Role: core.RoleAssistant, ResponseID: "second", Parts: []core.Part{
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "shell"}},
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "wait", Name: "shell"}},
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "instant", Name: "shell"}},
		}},
		{Role: core.RoleTool, ResponseID: "second", Parts: []core.Part{
			{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call", Name: "shell", DurationMs: 4700}},
			{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "instant", Name: "shell"}},
		}},
	} {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, -1)))
	}
	saved, err := srv.selectedTranscriptStartupSideload(ctx, sess.ID)
	if err != nil || saved == nil {
		t.Fatalf("load saved transcript: %v", err)
	}
	messages := saved.Bodies.Messages
	if len(messages) != 6 || len(messages[1].Parts) != 2 || len(messages[4].Parts) != 3 {
		t.Fatalf("saved transcript = %#v", messages)
	}
	first, second := messages[1].Parts, messages[4].Parts
	if second[1].ToolStatus != "unconfirmed" || second[1].ToolError || second[2].ToolStatus != "" {
		t.Fatalf("missing result must not inherit another response's failure or match a zero-time receipt: %+v", second)
	}
	if first[0].DurationMs != 3010 || first[1].DurationMs != 12250 || !first[1].ToolError || second[0].DurationMs != 4700 {
		t.Fatalf("saved tool calls = %+v, %+v", first, second)
	}
	if len(messages[2].Parts) != 1 || messages[2].Parts[0].ToolCallID != "wait" || len(messages[5].Parts) != 0 {
		t.Fatalf("successful shell results must stay omitted: %+v, %+v", messages[2], messages[5])
	}
}

func TestSessionMessageEntriesPreserveInlinePartTimestamps(t *testing.T) {
	const start int64 = 1800000000000
	parts := []core.Part{
		{Type: core.PartText, Text: "before", CreatedAt: start},
		{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "shell"}, CreatedAt: start + 1000},
		{Type: core.PartText, Text: "final", CreatedAt: start + 600000},
	}
	// Parts are stored as JSON; no database schema change is necessary.
	encoded, err := json.Marshal(parts)
	must.NoErr(t, err)
	var restored []core.Part
	must.NoErr(t, json.Unmarshal(encoded, &restored))
	entries := (&serveServer{}).sessionMessageEntries([]session.Message{{
		ID: 1, Role: core.RoleAssistant, CreatedAt: time.UnixMilli(start), Parts: restored,
	}})
	if len(entries) != 1 || len(entries[0].Parts) != len(parts) {
		t.Fatalf("entries = %#v", entries)
	}
	for i, part := range entries[0].Parts {
		if part.CreatedAt != parts[i].CreatedAt {
			t.Fatalf("part %d time = %d, want %d", i, part.CreatedAt, parts[i].CreatedAt)
		}
	}
}
