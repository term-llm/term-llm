package recall_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/recall"
)

type readFixture struct {
	t     *testing.T
	store *session.SQLiteStore
}

func newReadFixture(t *testing.T) readFixture {
	t.Helper()
	s, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "recall.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return readFixture{t: t, store: s}
}

func (f readFixture) create(id string) {
	f.t.Helper()
	if err := f.store.Create(f.t.Context(), &session.Session{ID: id, Provider: "test", Model: "test", Agent: "jarvis", Mode: session.ModeChat, Origin: session.OriginWeb}); err != nil {
		f.t.Fatal(err)
	}
}

func (f readFixture) append(id string, messages ...core.Message) []*session.Message {
	f.t.Helper()
	out := make([]*session.Message, len(messages))
	for i, m := range messages {
		out[i] = session.NewMessage(id, m, -1)
		// Deliberately disagree with sequence order. Read is transcript order.
		out[i].CreatedAt = time.Date(2026, 11, 3, 12, 0, 0, 0, time.FixedZone("AEDT", 11*60*60)).Add(-time.Duration(i) * time.Second)
	}
	if _, err := f.store.AppendMessagesWithTranscriptRev(f.t.Context(), id, out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f readFixture) compact(id string, replay ...core.Message) {
	f.t.Helper()
	messages := []session.Message{
		*session.NewMessage(id, core.UserText("[Context Compaction]\nsummary-only"), -1),
		*session.NewMessage(id, core.AssistantText(engine.CompactionAckText), -1),
	}
	for _, m := range replay {
		msg := session.NewMessage(id, m, -1)
		msg.CompactionTail = true
		messages = append(messages, *msg)
	}
	if err := f.store.CompactMessages(f.t.Context(), id, messages); err != nil {
		f.t.Fatal(err)
	}
}

type readTestItem struct {
	Ref              string
	Role             string
	Time             string
	Text             string
	Chars            int
	Preview          string
	Tool             string
	Status           string
	Clipped          bool
	Redacted         bool
	BeforeCompaction bool `json:"before_compaction"`
	CutBefore        bool `json:"cut_before"`
	CutAfter         bool `json:"cut_after"`
}

type readTestReply struct {
	Scope     string
	SessionID string `json:"session_id"`
	View      string
	Items     []readTestItem
	Hits      []readTestItem
	Older     string
	Newer     string
	Next      string
	Partial   bool
	Error     string
	raw       string
}

func (f readFixture) query(a recall.Access, req recall.Request) readTestReply {
	f.t.Helper()
	if req.Tool == "" {
		req.Tool = recall.Read
	}
	b, err := f.store.Recall(f.t.Context(), a, req)
	if err != nil {
		f.t.Fatal(err)
	}
	maxBytes := req.MaxBytes
	if maxBytes == 0 {
		maxBytes = recall.ReadBytes
	}
	if len(b) > maxBytes || !utf8.Valid(b) {
		f.t.Fatalf("invalid encoded reply (%d bytes; budget %d): %s", len(b), maxBytes, b)
	}
	var r readTestReply
	if err := json.Unmarshal(b, &r); err != nil {
		f.t.Fatalf("decode %s: %v", b, err)
	}
	r.raw = string(b)
	return r
}

func assertReadTexts(t *testing.T, r readTestReply, expected ...string) {
	t.Helper()
	actual := make([]string, 0, len(r.Items))
	for _, item := range r.Items {
		actual = append(actual, item.Text)
	}
	if r.Error != "" || r.Partial || !slices.Equal(actual, expected) {
		t.Fatalf("read texts = %q, want %q; reply %+v", actual, expected, r)
	}
}

func TestReadRecallChronologyAndCompaction(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	f.append(a.SessionID, core.UserText("three retries"), core.AssistantText("understood"), core.UserText("three retries"))
	f.compact(a.SessionID, core.UserText("three retries"))
	f.append(a.SessionID, core.AssistantText("what about JSON?"), core.UserText("CSV only, make it five"))

	latest := f.query(a, recall.Request{Limit: 2})
	assertReadTexts(t, latest, "what about JSON?", "CSV only, make it five")
	if latest.View != "conversation" || latest.Scope != "current" || latest.Older == "" || latest.Newer != "" || latest.Items[0].BeforeCompaction {
		t.Fatalf("latest metadata: %+v", latest)
	}
	back := f.query(a, recall.Request{Cursor: latest.Older})
	assertReadTexts(t, back, "understood", "three retries")
	if back.Older == "" || back.Newer == "" || !back.Items[0].BeforeCompaction || back.Items[0].Time != "2026-11-03T00:59:59Z" {
		t.Fatalf("older metadata: %+v", back)
	}
	start := f.query(a, recall.Request{At: "start", Limit: 2})
	assertReadTexts(t, start, "three retries", "understood")
	forward := f.query(a, recall.Request{Cursor: start.Newer})
	assertReadTexts(t, forward, "three retries", "what about JSON?")
	boundary := f.query(a, recall.Request{At: "last_compaction"})
	assertReadTexts(t, boundary, "three retries", "understood", "three retries")
	assertReadTexts(t, f.query(a, recall.Request{Cursor: boundary.Newer}), "what about JSON?", "CSV only, make it five")

	prompts := f.query(a, recall.Request{View: "prompts"})
	if len(prompts.Items) != 3 || prompts.Items[0].Preview != "three retries" || prompts.Items[1].Preview != "three retries" || prompts.Items[2].Preview != "CSV only, make it five" {
		t.Fatalf("prompts: %+v", prompts)
	}
	center := f.query(a, recall.Request{At: prompts.Items[1].Ref, Limit: 3})
	assertReadTexts(t, center, "understood", "three retries", "what about JSON?")
}

func TestReadRecallPromptPreviewAndRedaction(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	visible := strings.Repeat("שלום ", 30)
	text := visible + "\nAuthorization: Bearer synthetic-token-1234567890"
	m := core.UserText("hidden raw")
	m.DisplayText = text
	f.append(a.SessionID, m)
	f.compact(a.SessionID)
	p := f.query(a, recall.Request{View: "prompts", At: "start"})
	if len(p.Items) != 1 || p.Items[0].Role != "" || p.Items[0].Text != "" || !p.Items[0].Clipped || !p.Items[0].Redacted || !p.Items[0].BeforeCompaction {
		t.Fatalf("preview: %+v", p)
	}
	item := p.Items[0]
	if len(item.Preview) > 140 || len(item.Preview) < 137 || !strings.HasPrefix(visible, item.Preview) {
		t.Fatalf("preview prefix %q (%d bytes)", item.Preview, len(item.Preview))
	}
	r := f.query(a, recall.Request{At: item.Ref})
	if len(r.Items) != 1 || !r.Items[0].Redacted || !strings.HasPrefix(r.Items[0].Text, visible) || strings.Contains(r.Items[0].Text, "synthetic-token") || item.Chars != utf8.RuneCountInString(r.Items[0].Text) {
		t.Fatalf("full projected message and chars: %+v; preview %+v", r, item)
	}
	small := f.query(a, recall.Request{View: "prompts", MaxBytes: 245})
	if len(small.Items) != 1 || !small.Items[0].Clipped || !strings.HasPrefix(item.Preview, small.Items[0].Preview) || len(small.Items[0].Preview) >= len(item.Preview) {
		t.Fatalf("budget clipped preview: %+v", small)
	}
	if got := f.query(a, recall.Request{MaxBytes: 55}); got.Error != "budget_too_small" || len(got.Items) != 0 {
		t.Fatalf("tiny budget: %+v", got)
	}
}

func TestReadRecallLongPassagePagesBothDirections(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	const match = "unusualanchor"
	text := strings.Repeat("אב<&\"\n word ", 3900) + match + " " + strings.Repeat("ג𐐷\t more ", 620)
	f.append(a.SessionID, core.AssistantText("previous row"), core.UserText(text), core.AssistantText("following row"))
	f.compact(a.SessionID)
	s := f.query(a, recall.Request{Tool: recall.Search, Query: match})
	if s.Error != "" || len(s.Hits) != 1 {
		t.Fatalf("search long message: %+v", s)
	}
	const budget = 2600
	p := f.query(a, recall.Request{At: s.Hits[0].Ref, Limit: 1, MaxBytes: budget})
	if len(p.Items) != 1 || !p.Items[0].CutBefore || !p.Items[0].CutAfter || !strings.Contains(p.Items[0].Text, match) || p.Older == "" || p.Newer == "" {
		t.Fatalf("anchored passage: %+v", p)
	}
	if len(p.Older) > 24 || len(p.Newer) > 24 {
		t.Fatalf("read cursors are %d and %d characters, want at most 24", len(p.Older), len(p.Newer))
	}
	older := followReadPassage(t, f, a, p.Older, budget, true)
	newer := followReadPassage(t, f, a, p.Newer, budget, false)
	if older[0] != "previous row" || newer[len(newer)-1] != "following row" {
		t.Fatal("long message skipped a neighboring row")
	}
	got := strings.Join(older[1:], "") + p.Items[0].Text + strings.Join(newer[:len(newer)-1], "")
	if got != text {
		t.Fatalf("paged message not reconstructed exactly: got %d bytes, want %d", len(got), len(text))
	}
}

func followReadPassage(t *testing.T, f readFixture, a recall.Access, cursor string, budget int, backward bool) []string {
	t.Helper()
	seen := make(map[string]bool)
	var items []string
	for cursor != "" {
		if seen[cursor] || len(seen) > 200 {
			t.Fatal("paging did not advance")
		}
		seen[cursor] = true
		p := f.query(a, recall.Request{Cursor: cursor, MaxBytes: budget})
		if p.Error != "" || p.Partial || len(p.Items) != 1 || !utf8.ValidString(p.Items[0].Text) || p.Items[0].Text == "" {
			t.Fatalf("invalid passage page: %+v", p)
		}
		items = append(items, p.Items[0].Text)
		cursor = p.Newer
		if backward {
			cursor = p.Older
		}
	}
	if backward {
		slices.Reverse(items)
	}
	return items
}

func TestReadRecallReceiptPagination(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	call := func(id, name string) core.Part {
		return core.Part{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(`{"private":"not in receipt"}`)}}
	}
	batch := core.Message{Role: core.RoleAssistant, Parts: []core.Part{call("a", "shell"), call("b", "edit_file"), call("c", "read_file"), call("d", recall.Read)}}
	failed := core.ToolResultMessage("a", "shell", "private stderr", nil)
	failed.Parts[0].ToolResult.IsError = true
	f.append(a.SessionID, batch, failed)
	f.compact(a.SessionID, batch, failed)
	// The streaming call was persisted before compaction; its nameless
	// continuation result was recorded afterward.
	f.append(a.SessionID, core.ToolResultMessage("b", "", "private output", nil), core.ToolResultMessage("d", recall.Read, "private recall result", nil), core.Message{Role: core.RoleAssistant, Parts: []core.Part{call("e", "grep")}})

	p := f.query(a, recall.Request{View: "tools", At: "start", Limit: 2})
	if len(p.Items) != 2 || p.Items[0].Tool != "shell" || p.Items[0].Status != "reported_error" || p.Items[1].Tool != "edit_file" || p.Items[1].Status != "completed" || p.Newer == "" || p.Older != "" {
		t.Fatalf("first receipt page: %+v", p)
	}
	n := f.query(a, recall.Request{Cursor: p.Newer})
	if len(n.Items) != 2 || n.Items[0].Tool != "read_file" || n.Items[0].Status != "unknown" || n.Items[1].Tool != "grep" || n.Items[1].Status != "unknown" || n.Newer != "" || n.Older == "" {
		t.Fatalf("next receipt page: %+v", n)
	}
	older := f.query(a, recall.Request{Cursor: n.Older})
	if !reflect.DeepEqual(older.Items, p.Items) || older.Newer == "" || older.Older != "" {
		t.Fatalf("reverse receipt page: %+v", older)
	}
	for _, r := range []readTestReply{p, n, older} {
		if strings.Contains(r.raw, "private") || strings.Contains(r.raw, recall.Read) {
			t.Fatalf("tool receipt leaked arguments, output, or recursive recall: %s", r.raw)
		}
		for _, i := range r.Items {
			if i.Role != "" || i.Ref != "" || i.Text != "" || i.Preview != "" {
				t.Fatalf("tool receipt leaked conversation fields: %+v", i)
			}
		}
	}
}

func TestReadRecallHistoryScopeAndStaleLocators(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current", HistoryAgent: "jarvis"}
	f.create(a.SessionID)
	f.create("other")
	msgs := f.append("other", core.UserText("other opening"), core.AssistantText("other reply"))
	r := f.query(a, recall.Request{SessionID: "other", At: "start", Limit: 1})
	assertReadTexts(t, r, "other opening")
	if r.Scope != "history" || r.SessionID != "other" || r.Newer == "" || r.Items[0].BeforeCompaction {
		t.Fatalf("history reply: %+v", r)
	}
	ref := r.Items[0].Ref
	assertReadTexts(t, f.query(a, recall.Request{At: ref}), "other opening", "other reply")
	f.append("other", core.UserText("other correction"))
	assertReadTexts(t, f.query(a, recall.Request{Cursor: r.Newer}), "other reply")

	for _, tc := range []struct {
		req  recall.Request
		code string
	}{
		{recall.Request{SessionID: "other", At: "last_compaction"}, "not_compacted"},
		{recall.Request{SessionID: "other", View: "tools"}, "unavailable"},
		{recall.Request{SessionID: a.SessionID}, "unavailable"},
		{recall.Request{}, "unavailable"},
		{recall.Request{At: ref, SessionID: "mismatch"}, "invalid_args"},
		{recall.Request{At: ref, View: "prompts"}, "invalid_args"},
		{recall.Request{Cursor: r.Newer, Limit: 1}, "invalid_args"},
		{recall.Request{Cursor: "r_not_a_cursor"}, "stale_cursor"},
		{recall.Request{At: "not_a_ref"}, "stale_ref"},
		{recall.Request{SessionID: "other", Limit: 21}, "invalid_args"},
	} {
		if got := f.query(a, tc.req); got.Error != tc.code {
			t.Errorf("%+v: got %+v, want %q", tc.req, got, tc.code)
		}
	}
	changed := session.NewMessage("other", core.UserText("edited in place"), -1)
	changed.ID = msgs[0].ID
	if err := f.store.UpdateMessage(t.Context(), "other", changed); err != nil {
		t.Fatal(err)
	}
	if got := f.query(a, recall.Request{At: ref}); got.Error != "stale_ref" {
		t.Fatalf("changed ref: %+v", got)
	}
	if got := f.query(a, recall.Request{Cursor: r.Newer}); got.Error != "stale_cursor" {
		t.Fatalf("changed cursor: %+v", got)
	}
	if got := f.query(recall.Access{SessionID: a.SessionID}, recall.Request{At: ref}); got.Error != "unavailable" {
		t.Fatalf("revoked history: %+v", got)
	}
}

func TestReadRecallEmptyCompactionSideCanPageForward(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	f.compact(a.SessionID)
	f.append(a.SessionID, core.UserText("visible after boundary"))
	p := f.query(a, recall.Request{At: "last_compaction"})
	assertReadTexts(t, p)
	if p.Older != "" || p.Newer == "" {
		t.Fatalf("empty side continuation: %+v", p)
	}
	assertReadTexts(t, f.query(a, recall.Request{Cursor: p.Newer}), "visible after boundary")
}

func TestReadRecallUnscannedOutcomeIsNotReportedUnknown(t *testing.T) {
	f := newReadFixture(t)
	a := recall.Access{SessionID: "current"}
	f.create(a.SessionID)
	f.append(a.SessionID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "read_file"},
	}}}, core.ToolResultMessage("call", "read_file", strings.Repeat("synthetic output ", 80_000), nil))
	f.compact(a.SessionID)
	p := f.query(a, recall.Request{View: "tools"})
	if !p.Partial || len(p.Items) != 0 || p.Older != "" || p.Newer != "" {
		t.Fatalf("an unscanned outcome must not be represented as missing: %+v", p)
	}
}
