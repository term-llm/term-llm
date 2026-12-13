package recall_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/recall"
)

const searchFixtureEpoch = 1_600_000_000

type searchFixture struct {
	store  *session.SQLiteStore
	access recall.Access
	seq    int
}

func newSearchFixture(t testing.TB, compacted bool) *searchFixture {
	t.Helper()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "search.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &searchFixture{store: store, access: recall.Access{SessionID: "current", HistoryAgent: "jarvis"}}
	f.chat(t, session.Session{ID: f.access.SessionID})
	if compacted {
		f.compact(t)
	}
	return f
}

func (f *searchFixture) chat(t testing.TB, s session.Session) {
	t.Helper()
	if s.Mode == "" {
		s.Mode = session.ModeChat
	}
	if s.Origin == "" {
		s.Origin = session.OriginWeb
	}
	if s.Agent == "" {
		s.Agent = f.access.HistoryAgent
	}
	s.Provider, s.Model = "mock", "mock"
	s.CreatedAt = time.Unix(searchFixtureEpoch, 0).UTC()
	if err := f.store.Create(t.Context(), &s); err != nil {
		t.Fatal(err)
	}
}

func (f *searchFixture) compact(t testing.TB) {
	t.Helper()
	m := session.NewMessage(f.access.SessionID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "[Context Compaction] synthetic archive summary"}}}, 0)
	if err := f.store.CompactMessages(t.Context(), f.access.SessionID, []session.Message{*m}); err != nil {
		t.Fatal(err)
	}
	f.seq++
}

func (f *searchFixture) add(t testing.TB, id string, role core.Role, text string) *session.Message {
	t.Helper()
	return f.addMessage(t, id, core.Message{Role: role, Parts: []core.Part{{Type: core.PartText, Text: text}}})
}

func (f *searchFixture) addMessage(t testing.TB, id string, msg core.Message) *session.Message {
	t.Helper()
	f.seq++
	m := session.NewMessage(id, msg, f.seq)
	m.CreatedAt = time.Unix(searchFixtureEpoch+int64(f.seq), 0).UTC()
	if err := f.store.AddMessage(t.Context(), id, m); err != nil {
		t.Fatal(err)
	}
	return m
}

type searchReply struct {
	Scope     string
	SessionID string `json:"session_id"`
	Hits      []searchReplyHit
	Sessions  []struct {
		SessionID string `json:"session_id"`
		Title     string
		Updated   string          `json:"updated_at"`
		BestHit   *searchReplyHit `json:"best_hit"`
	}
	Next, Error, Hint string
	LimitedBy         string `json:"limited_by"`
	Partial           bool
}

type searchReplyHit struct {
	Ref, Role, Time, Snippet string
	Before                   bool `json:"before_compaction"`
	Redacted                 bool
}

func (f *searchFixture) call(t testing.TB, r recall.Request) searchReply {
	t.Helper()
	r.Tool = recall.Search
	b, err := f.store.Recall(t.Context(), f.access, r)
	if err != nil {
		t.Fatal(err)
	}
	limit := r.MaxBytes
	if limit == 0 || limit > recall.SearchBytes {
		limit = recall.SearchBytes
	}
	var out searchReply
	if len(b) > limit || !utf8.Valid(b) || json.Unmarshal(b, &out) != nil {
		t.Fatalf("invalid %d-byte search response: %s", len(b), b)
	}
	return out
}

func TestRecallSearchProjectionAndPassage(t *testing.T) {
	f := newSearchFixture(t, false)
	id := f.access.SessionID
	f.addMessage(t, id, core.Message{Role: core.RoleUser, DisplayText: "Visible OR café", Parts: []core.Part{{Type: core.PartText, Text: "hidden substrate"}}})
	f.addMessage(t, id, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hidden substrate", PromptExcerpt: new(string)}}})
	f.addMessage(t, id, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "Visible attachment label"}, {Type: core.PartFile, Text: "filebodyneedle"}}})
	f.add(t, id, core.RoleUser, "Visible OR caféteria")
	f.add(t, id, core.RoleUser, "OR")
	f.add(t, id, core.RoleUser, "café")
	f.add(t, id, core.RoleUser, "password=secretneedle")
	deep := "OR " + strings.Repeat("界 filler ", 400) + "Straße Café OR passagehere" + strings.Repeat(" 🚲 noise", 40)
	f.add(t, id, core.RoleUser, deep)
	f.compact(t)
	f.add(t, id, core.RoleAssistant, "assistant cafe or")

	out := f.call(t, recall.Request{Query: `"OR" café`, Role: "user"})
	if len(out.Hits) != 2 || !out.Hits[0].Before || !out.Hits[1].Before || out.Hits[0].Snippet != "Visible OR café" || !strings.Contains(out.Hits[1].Snippet, "passagehere") {
		t.Fatalf("literal projected hits = %+v", out)
	}
	for _, q := range []string{"hidden substrate", "secretneedle", "filebodyneedle", "synthetic archive summary", "strasse"} {
		if out := f.call(t, recall.Request{Query: q}); len(out.Hits) != 0 || out.Partial || out.Next != "" {
			t.Fatalf("search %q = %+v", q, out)
		}
	}
	if hit := f.call(t, recall.Request{Query: "password"}).Hits; len(hit) != 1 || !hit[0].Redacted || strings.Contains(hit[0].Snippet, "secretneedle") {
		t.Fatalf("redacted hit = %+v", hit)
	}
	if hit := f.call(t, recall.Request{Query: "cafe", Role: "assistant"}).Hits; len(hit) != 1 || hit[0].Before || hit[0].Role != "assistant" {
		t.Fatalf("assistant hit = %+v", hit)
	}
	deepHit := f.call(t, recall.Request{Query: "passagehere"}).Hits[0]
	body, err := f.store.Recall(t.Context(), f.access, recall.Request{Tool: recall.Read, At: deepHit.Ref, Limit: 1, MaxBytes: 900})
	if err != nil || !strings.Contains(string(body), "passagehere") || strings.Contains(string(body), "stale_ref") {
		t.Fatalf("deep read = %s, %v", body, err)
	}
}

func TestRecallSearchRankPagingAfterAppends(t *testing.T) {
	f := newSearchFixture(t, true)
	for i := range 23 {
		text := fmt.Sprintf("item%02d %s", i, strings.Repeat("alpha ", 1+i%3)) + strings.Repeat("filler ", i%7)
		if i%2 == 0 {
			text += " beta beta"
		}
		f.add(t, f.access.SessionID, core.RoleUser, text+" beta")
	}
	req := recall.Request{Query: "alpha beta", Limit: 4}
	walk := func(mutate bool) []string {
		t.Helper()
		var got []string
		page := f.call(t, req)
		for i := 0; ; i++ {
			if i >= 10 || page.Partial || page.Error != "" {
				t.Fatalf("bad ranked page %d: %+v", i, page)
			}
			for _, hit := range page.Hits {
				got = append(got, hit.Ref)
			}
			if page.Next == "" {
				return got
			}
			if page.LimitedBy != "count" {
				t.Fatalf("page limit = %+v", page)
			}
			if mutate {
				f.add(t, f.access.SessionID, core.RoleTool, strings.Repeat("alpha newresource ", 200))
				f.add(t, f.access.SessionID, core.RoleUser, "new alpha beta")
			}
			page = f.call(t, recall.Request{Cursor: page.Next})
		}
	}
	baseline := walk(false)
	if len(baseline) != 23 || !slices.Equal(walk(true), baseline) {
		t.Fatalf("unchanged snapshot rank lost a result: %d baseline hits", len(baseline))
	}
}

func TestRecallSearchHistoryGroupsAndListings(t *testing.T) {
	f := newSearchFixture(t, false)
	for _, s := range []session.Session{
		{ID: "one", Name: "generated prompt"}, {ID: "two", Summary: "private synthetic summary"}, {ID: "three"}, {ID: "title-only", Name: "needle"},
		{ID: "archived", Archived: true}, {ID: "child", ParentID: "one"}, {ID: "telegram", Origin: session.OriginTelegram}, {ID: "other-agent", Agent: "other"},
		{ID: "shared", Share: &session.ShareState{GistID: "synthetic"}},
	} {
		f.chat(t, s)
		if s.ID != "title-only" {
			f.add(t, s.ID, core.RoleUser, "needle")
		}
	}
	f.add(t, "one", core.RoleUser, "needle")
	f.add(t, f.access.SessionID, core.RoleUser, "needle")
	out := f.call(t, recall.Request{Scope: "history", Query: "needle", Limit: 1})
	var got []string
	for i := 0; ; i++ {
		if i >= 5 || out.Partial || out.Error != "" || len(out.Sessions) != 1 || out.Sessions[0].BestHit == nil {
			t.Fatalf("grouped page = %+v", out)
		}
		got = append(got, out.Sessions[0].SessionID)
		if out.Next == "" {
			break
		}
		out = f.call(t, recall.Request{Cursor: out.Next})
	}
	if !slices.Equal(got, []string{"one", "three", "two"}) {
		t.Fatalf("ranked groups = %v", got)
	}
	if out := f.call(t, recall.Request{Scope: "history", SessionID: "one", Query: "needle"}); len(out.Hits) != 2 || out.SessionID != "one" {
		t.Fatalf("narrowed = %+v", out)
	}
	if out := f.call(t, recall.Request{Scope: "history", SessionID: "archived", Query: "needle"}); out.Error != "unavailable" {
		t.Fatalf("forbidden narrow = %+v", out)
	}
	list := f.call(t, recall.Request{Scope: "history", Limit: 2})
	if len(list.Sessions) != 2 || list.Next == "" || list.Sessions[0].BestHit != nil || list.Sessions[0].SessionID != "one" || list.Sessions[1].SessionID != "three" {
		t.Fatalf("recent listing = %+v", list)
	}
	if len(list.Next) > 24 {
		t.Fatalf("search cursor is %d characters, want at most 24", len(list.Next))
	}
	tail := f.call(t, recall.Request{Cursor: list.Next})
	if len(tail.Sessions) != 2 || tail.Next != "" || tail.Sessions[0].BestHit != nil || tail.Sessions[0].SessionID != "two" || tail.Sessions[0].Title != "" {
		t.Fatalf("recent listing tail = %+v", tail)
	}
	if replay := f.call(t, recall.Request{Cursor: list.Next}); len(replay.Sessions) != 2 || replay.Sessions[0].SessionID != tail.Sessions[0].SessionID || replay.Sessions[1].SessionID != tail.Sessions[1].SessionID {
		t.Fatalf("continuation mutated the snapshot: %+v", replay)
	}
	first := f.call(t, recall.Request{Scope: "history", SessionID: "one", Query: "needle", Limit: 1})
	one, err := f.store.Get(t.Context(), "one")
	if err != nil {
		t.Fatal(err)
	}
	one.Archived = true
	if err := f.store.Update(t.Context(), one); err != nil {
		t.Fatal(err)
	}
	if out := f.call(t, recall.Request{Cursor: first.Next}); out.Error != "unavailable" {
		t.Fatalf("revoked continuation = %+v", out)
	}
}

func TestRecallSearchScopeVariantsAndRevocation(t *testing.T) {
	f := newSearchFixture(t, false)
	if got := f.call(t, recall.Request{Query: "needle"}); got.Error != "invalid_args" {
		t.Fatalf("history-only omitted scope = %+v", got)
	}
	for _, id := range []string{"past-one", "past-two"} {
		f.chat(t, session.Session{ID: id})
		f.add(t, id, core.RoleUser, "needle")
	}
	grouped := f.call(t, recall.Request{Scope: "history", Query: "needle", Limit: 1})
	listing := f.call(t, recall.Request{Scope: "history", Limit: 1})
	if grouped.Next == "" || listing.Next == "" {
		t.Fatalf("missing history cursors: %+v, %+v", grouped, listing)
	}
	f.compact(t)
	current, err := f.store.Get(t.Context(), f.access.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	current.Share = &session.ShareState{GistID: "synthetic"}
	if err := f.store.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	for _, cursor := range []string{grouped.Next, listing.Next} {
		if got := f.call(t, recall.Request{Cursor: cursor}); got.Error != "unavailable" || got.Sessions != nil {
			t.Fatalf("revoked history continued = %+v", got)
		}
	}
	if got := f.call(t, recall.Request{Scope: "history"}); got.Error != "unavailable" {
		t.Fatalf("history on shared chat = %+v", got)
	}
	if got := f.call(t, recall.Request{Scope: "current", Query: "needle"}); got.Error != "invalid_args" {
		t.Fatalf("current-only explicit scope = %+v", got)
	}
	if got := f.call(t, recall.Request{Query: "needle"}); got.Error != "" || len(got.Hits) != 0 {
		t.Fatalf("current-only search = %+v", got)
	}
}

func TestRecallSearchByteAndScanLimits(t *testing.T) {
	f := newSearchFixture(t, true)
	for range 12 {
		f.add(t, f.access.SessionID, core.RoleUser, strings.Repeat("<", 200)+"needle"+strings.Repeat("<", 200))
	}
	out := f.call(t, recall.Request{Query: "needle", Limit: 10, MaxBytes: 410})
	if len(out.Hits) != 1 || out.Next == "" || out.LimitedBy != "bytes" || !strings.Contains(out.Hits[0].Snippet, "needle") {
		t.Fatalf("tight page = %+v", out)
	}
	if next := f.call(t, recall.Request{Cursor: out.Next, MaxBytes: 410}); len(next.Hits) != 1 || next.Hits[0].Ref == out.Hits[0].Ref {
		t.Fatalf("tight continuation = %+v", next)
	}
	if small := f.call(t, recall.Request{Query: "needle", MaxBytes: 80}); small.Error != "budget_too_small" {
		t.Fatalf("minimum response = %+v", small)
	}
	f.add(t, f.access.SessionID, core.RoleUser, strings.Repeat("blob ", 100_000)+"oversize")
	if partial := f.call(t, recall.Request{Query: "oversize"}); !partial.Partial || partial.Hint == "" || partial.Next != "" || partial.Hits == nil {
		t.Fatalf("oversize result = %+v", partial)
	}
}

func TestRecallSearchRejectsArgsAndStaleAnchor(t *testing.T) {
	f := newSearchFixture(t, true)
	f.add(t, f.access.SessionID, core.RoleUser, "needle")
	last := f.add(t, f.access.SessionID, core.RoleUser, "needle")
	first := f.call(t, recall.Request{Query: "needle", Limit: 1})
	if first.Next == "" {
		t.Fatalf("expected continuation: %+v", first)
	}
	for _, req := range []recall.Request{
		{Cursor: first.Next, Query: "needle"}, {Query: "!!!"}, {Query: "one two three four five six seven eight nine ten eleven twelve thirteen"},
		{Query: strings.Repeat("é", 257)}, {Query: "needle", Scope: "current", SessionID: "other"}, {Scope: "history", Role: "assistant"},
	} {
		if got := f.call(t, req); got.Error != "invalid_args" {
			t.Fatalf("bad request %+v = %+v", req, got)
		}
	}
	wrong, err := f.store.Recall(t.Context(), f.access, recall.Request{Tool: recall.Read, Cursor: first.Next})
	if err != nil || !strings.Contains(string(wrong), `"stale_cursor"`) {
		t.Fatalf("search cursor used for read = %s, %v", wrong, err)
	}
	last.Parts[0].Text, last.TextContent = "needle changed", "needle changed"
	if err := f.store.UpdateMessage(t.Context(), f.access.SessionID, last); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, recall.Request{Cursor: first.Next}); got.Error != "stale_cursor" {
		t.Fatalf("changed anchor = %+v", got)
	}
}

func BenchmarkRecallSearchScopedSynthetic(b *testing.B) {
	f := newSearchFixture(b, true)
	for i := range 20 {
		id := fmt.Sprintf("fixture%02d", i)
		f.chat(b, session.Session{ID: id})
		for range 35 {
			f.add(b, id, core.RoleUser, "common synthetic messages with filler words")
		}
	}
	for i := range 70 {
		f.add(b, f.access.SessionID, core.RoleUser, fmt.Sprintf("fixture %d: common synthetic message", i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r, err := f.store.Recall(b.Context(), f.access, recall.Request{Tool: recall.Search, Query: "common synthetic"})
		if err != nil || len(r) == 0 {
			b.Fatalf("search: %s: %v", r, err)
		}
	}
}

func TestRecallPersonalChatsAcrossSurfaces(t *testing.T) {
	f := newSearchFixture(t, false)
	f.access = recall.Access{SessionID: "now", HistoryAgent: "operator"}
	f.chat(t, session.Session{ID: "now", Origin: session.OriginTUI, Mode: session.ModeAsk})
	for _, s := range []session.Session{
		{ID: "web"}, {ID: "terminal", Origin: session.OriginTUI},
		{ID: "different", Agent: "developer"}, {ID: "job", Origin: session.OriginTUI, Mode: session.ModeAsk},
		{ID: "child", ParentID: "web"}, {ID: "archived", Archived: true},
		{ID: "telegram", Origin: session.OriginTelegram}, {ID: "shared", Share: &session.ShareState{GistID: "example"}},
	} {
		f.chat(t, s)
		f.add(t, s.ID, core.RoleUser, "dns settings")
	}
	out := f.call(t, recall.Request{Scope: "history", Query: "dns"})
	var ids []string
	for _, s := range out.Sessions {
		ids = append(ids, s.SessionID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"terminal", "web"}) {
		t.Fatalf("personal history: %+v", out)
	}
	read := func(id string, allowed bool) {
		t.Helper()
		raw, err := f.store.Recall(t.Context(), f.access, recall.Request{Tool: recall.Read, SessionID: id})
		if err != nil || strings.Contains(string(raw), "dns settings") != allowed || (!allowed && !strings.Contains(string(raw), "unavailable")) {
			t.Fatalf("read %s: %s %v", id, raw, err)
		}
	}
	read("terminal", true)
	read("job", false)
	read("different", false)
	if err := f.store.UpsertAuthor(t.Context(), session.Author{ID: "other", Name: "Other"}, false); err != nil {
		t.Fatal(err)
	}
	read("terminal", false)
	if got := f.call(t, recall.Request{Scope: "history"}); got.Error != "unavailable" {
		t.Fatalf("automatic history on a store with attribution: %+v", got)
	}
}
