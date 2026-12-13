//go:build !js

package llm_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tools/sessionrecall"
)

// Exercise the local authority snapshot and real history store, not just the
// registry: a sysadmin recap lists ten chats and reads them in a single cell.
func TestCodeModeSessionHistoryRecap(t *testing.T) {
	ctx := t.Context()
	store, err := session.NewSQLiteStore(session.Config{Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	chat := func(id, agent string) {
		t.Helper()
		s := &session.Session{ID: id, Agent: agent, Mode: session.ModeChat, Origin: session.OriginTUI, CompactionSeq: -1}
		if err := store.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMessage(ctx, id, session.NewMessage(id, core.UserText("task-"+id), -1)); err != nil {
			t.Fatal(err)
		}
	}
	chat("current", "sysadmin")
	for i := range 10 {
		chat(fmt.Sprint(i), "sysadmin")
	}
	chat("unrelated", "developer")

	cfg := tools.DefaultToolConfig()
	cfg.Enabled = []string{tools.CodeExecToolName, core.SessionSearchToolName, core.SessionReadToolName}
	manager, err := tools.NewToolManager(&cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.ApprovalMgr.Close)
	h := testutil.NewEngineHarness()
	t.Cleanup(h.Engine.CloseCodeMode)
	manager.Registry.RegisterWithEngine(h.Engine)
	h.Provider.AddToolCall("recap", tools.CodeExecToolName, map[string]any{"max_wait": 30, "code": `
const recent = JSON.parse((await tools.session_search({scope:'history', limit:10})).text);
const tasks = await Promise.all(recent.sessions.map(async ({session_id}) => {
  const page = JSON.parse((await tools.session_read({session_id, limit:4})).text);
  return page.items[0].text;
}));
return tasks.sort().join(',');`}).AddTextResponse("Done.")
	ctx = sessionrecall.Bind(ctx, store, "current", "sysadmin")
	_, err = h.Run(ctx, core.Request{SessionID: "current", Messages: []core.Message{core.UserText("Recap recent tasks")}, Tools: h.Registry.AllSpecs(), MaxTurns: 3})
	if err != nil {
		t.Fatal(err)
	}
	requests := h.Provider.RecordedRequests()
	if len(requests) != 2 {
		t.Fatalf("got %d requests, want one script and one answer", len(requests))
	}
	var result *core.ToolResult
	for _, msg := range requests[1].Messages {
		for _, p := range msg.Parts {
			if r := p.ToolResult; r != nil && r.ID == "recap" {
				result = r
			}
		}
	}
	if result == nil {
		t.Fatal("missing recap receipt")
	}
	const want = "task-0,task-1,task-2,task-3,task-4,task-5,task-6,task-7,task-8,task-9"
	if got := core.ToolResultTextContent(result); result.IsError || !strings.Contains(got, want) {
		t.Fatalf("expected ten sysadmin tasks from one script, got %s", got)
	}
	if !result.RecallOutput {
		t.Fatal("recap output would survive compaction")
	}
	var receipt core.CodeModeEnvelope
	if err := json.Unmarshal([]byte(result.Content), &receipt); err != nil || receipt.CellID == "" {
		t.Fatalf("invalid recap receipt %s: %v", result.Content, err)
	}
	// Even with the same session and history grant, the finished turn's
	// observation cannot be collected again by a later caller.
	late, err := h.Engine.WaitCodeMode(core.ContextWithSessionID(ctx, "current"), receipt.CellID, 0, 0)
	if err != nil || late.ErrorCode != "recall_expired" || len(late.Parts) != 0 {
		t.Fatalf("expected expired recap receipt, got %+v, %v", late, err)
	}
}
