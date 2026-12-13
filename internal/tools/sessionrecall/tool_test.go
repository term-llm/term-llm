package sessionrecall

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/recall"
)

func TestSessionRecallAdmissionAndRecheck(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := core.ContextWithSessionID(t.Context(), "live")
	chat := func(id, agent, txt string) *session.Session {
		s := &session.Session{ID: id, Origin: session.OriginWeb, Mode: session.ModeChat, Agent: agent, CompactionSeq: -1}
		if err := store.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{txt, "Make it five instead."} {
			m := session.NewMessage(id, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: text}}}, -1)
			if err := store.AddMessage(ctx, id, m); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	live := chat("live", "assistant", "current deadline")
	other := chat("other", "assistant", "Use three retries for imports.")
	chat("excluded", "elsewhere", "imports imports imports")
	logger := session.NewLoggingStore(store, nil)
	bind := func(grant string) context.Context { return Bind(ctx, logger, "live", grant) }
	normal, personal := bind(""), bind("assistant")
	search := New(recall.Search)
	read := New(recall.Read)
	for _, tool := range []*Tool{search, read} {
		if exposure := tool.CodeModeExposure(); !exposure.Allowed || exposure.Reason != "" {
			t.Fatalf("%s exposure = %+v; scope is enforced by the engine", tool.name, exposure)
		}
		if _, ok := tool.RecallSpec(normal, "live"); ok {
			t.Fatal("fresh session advertised recall")
		}
		if _, ok := tool.RecallSpec(personal, "child"); ok {
			t.Fatal("child inherited recall")
		}
		for _, denied := range []context.Context{ctx, core.ContextWithSessionID(personal, "child"), Bind(personal, nil, "live", "")} {
			if _, err := tool.Execute(denied, json.RawMessage(`{}`)); err == nil {
				t.Fatal("unbound execution succeeded")
			}
		}
	}
	check := func(ctx context.Context, tool *Tool, yes, no string) {
		t.Helper()
		spec, ok := tool.RecallSpec(ctx, "live")
		b, _ := json.Marshal(spec.Schema)
		if !ok || !strings.Contains(string(b), yes) || (no != "" && strings.Contains(string(b), no)) {
			t.Fatalf("unexpected %s schema: %s", tool.name, b)
		}
	}
	check(personal, search, `"history"`, `"current"`)
	check(personal, read, `"session_id"`, `"tools"`)
	call := func(ctx context.Context, tool *Tool, args string) string {
		t.Helper()
		out, err := tool.Execute(ctx, json.RawMessage(args))
		if err != nil || !json.Valid([]byte(out.Content)) {
			t.Fatalf("%s: %q %v", tool.name, out.Content, err)
		}
		return out.Content
	}
	for _, args := range []string{`{"limit":0}`, `{"session_id":"other"}`, `{"session_id":"missing"}`} {
		if got := call(core.ContextWithRecallOutputLimit(personal, 48), read, args); got != recall.BudgetError {
			t.Fatalf("small output: %s", got)
		}
	}
	recent := call(personal, search, `{"scope":"history"}`)
	if !strings.Contains(recent, `"session_id":"other"`) || strings.Contains(recent, "live") || strings.Contains(recent, "excluded") {
		t.Fatalf("listing: %s", recent)
	}
	result := call(personal, search, `{"scope":"history","query":"imports"}`)
	var hits struct {
		Sessions []struct {
			Best struct{ Ref string } `json:"best_hit"`
		}
	}
	if json.Unmarshal([]byte(result), &hits) != nil || len(hits.Sessions) != 1 || hits.Sessions[0].Best.Ref == "" {
		t.Fatalf("search: %s", result)
	}
	at := `{"at":"` + hits.Sessions[0].Best.Ref + `"}`
	if text := call(personal, read, at); !strings.Contains(text, "five instead") {
		t.Fatalf("correction missing: %s", text)
	}
	summary := session.NewMessage(live.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "[Context Compaction]\nInternal context only"}}}, -1)
	if err := store.CompactMessages(ctx, live.ID, []session.Message{*summary}); err != nil {
		t.Fatal(err)
	}
	check(normal, search, `"query"`, `"scope"`)
	check(normal, read, `"tools"`, `"session_id"`)
	check(personal, search, `"current"`, "")
	check(personal, read, `"session_id"`, "")
	if text := call(normal, read, `{"at":"last_compaction"}`); !strings.Contains(text, "current deadline") || strings.Contains(text, "Internal context") {
		t.Fatalf("boundary: %s", text)
	}
	for _, target := range []string{at, `{"session_id":"other"}`, `{"session_id":"missing"}`} {
		if text := call(normal, read, target); !strings.Contains(text, "unavailable") {
			t.Fatalf("revoke: %s", text)
		}
	}
	other.Archived = true
	if err := store.Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	if text := call(personal, read, at); !strings.Contains(text, "unavailable") {
		t.Fatalf("archived: %s", text)
	}
	if err := store.ClearCompactionBoundary(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	if _, ok := read.RecallSpec(normal, "live"); ok {
		t.Fatal("cleared boundary retained access")
	}
}

func TestSessionRecallRejectsUnlistedOrEmptyParameters(t *testing.T) {
	for _, test := range []struct{ name, args string }{
		{recall.Read, `{"scope":"history"}`}, {recall.Search, `{"at":"latest"}`}, {recall.Search, `{"query":" "}`}, {recall.Search, `{"limit":0}`}, {recall.Read, `{"view":null}`}, {recall.Read, `{"cursor":"c_","limit":1}`}, {recall.Read, `{"session_id":""}`}, {recall.Search, `null`}, {recall.Search, `{"Query":"wrong case"}`},
	} {
		if _, hint := (&Tool{test.name}).parse(json.RawMessage(test.args)); hint == "" {
			t.Errorf("accepted %s", test.args)
		}
	}
}
