package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newTranscriptTestStore(t *testing.T) (*SQLiteStore, *Session) {
	t.Helper()
	store := openTestStore(t, ":memory:")
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(context.Background(), sess), "Create")
	return store, sess
}

func requireTranscriptRevIncrease(t *testing.T, store TranscriptIndexer, sessionID string, mutate func() error) int64 {
	t.Helper()
	ctx := context.Background()
	before, err := store.TranscriptRev(ctx, sessionID)
	must.NoErr(t, err, "TranscriptRev before")
	must.NoErr(t, mutate(), "mutate transcript")
	after, err := store.TranscriptRev(ctx, sessionID)
	must.NoErr(t, err, "TranscriptRev after")
	if after <= before {
		t.Fatalf("transcript rev did not increase: before=%d after=%d", before, after)
	}
	return after
}

func TestSQLiteStoreReadOnlyDoesNotReportBatchTranscriptCapability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	writable, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	must.NoErr(t, writable.Close())
	readOnly, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: true})
	must.NoErr(t, err)
	defer readOnly.Close()
	if SupportsBatchTranscriptWriter(readOnly) {
		t.Fatal("read-only SQLite store reported writable batch capability")
	}
}

func TestSQLiteStoreAppendMessagesWithTranscriptRevAtomicBoundary(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	before, err := store.TranscriptRev(ctx, sess.ID)
	must.NoErr(t, err)
	must.NoErr(t, store.SavePendingSteering(ctx, PendingSteering{SessionID: sess.ID, ID: "client-1", Message: core.UserText("hello")}))
	rows := []*Message{
		NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "activity"}}}, -1),
		NewMessage(sess.ID, core.UserText("hello"), -1),
	}
	rows[1].ClientMessageID = "client-1"
	rev, err := store.AppendMessagesWithTranscriptRev(ctx, sess.ID, rows)
	must.NoErr(t, err)
	if rev != before+1 {
		t.Fatalf("revision = %d, want %d", rev, before+1)
	}
	if rows[0].ID == 0 || rows[1].ID == 0 || rows[1].Sequence != rows[0].Sequence+1 {
		t.Fatalf("rows not stamped in order: %#v", rows)
	}
	var pending int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_pending_steering WHERE session_id = ?`, sess.ID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending count = %d, err=%v", pending, err)
	}
	updated, err := store.Get(ctx, sess.ID)
	if err != nil || updated.UserTurns != 1 {
		t.Fatalf("user turns = %v, err=%v", updated, err)
	}
}

func TestSQLiteStoreAppendMessagesWithTranscriptRevPreservesCompleteOrderedSuffix(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"client-a", "client-b"} {
		must.NoErr(t, store.SavePendingSteering(ctx, PendingSteering{SessionID: sess.ID, ID: id, Message: core.UserText(id)}))
	}
	messages := []core.Message{
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "platform"}}},
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "activity"}}},
		{Role: core.RoleUser, ClientMessageID: "client-a", Parts: []core.Part{
			{Type: core.PartText, Text: "first"},
			{Type: core.PartImage, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "aGVsbG8="}},
		}},
		{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "skill"}}},
		{Role: core.RoleUser, ClientMessageID: "client-b", Parts: []core.Part{{Type: core.PartText, Text: "second"}}},
	}
	rows := make([]*Message, len(messages))
	for i := range messages {
		rows[i] = NewMessage(sess.ID, messages[i], -1)
	}
	before, err := store.TranscriptRev(ctx, sess.ID)
	must.NoErr(t, err)
	rev, err := store.AppendMessagesWithTranscriptRev(ctx, sess.ID, rows)
	must.NoErr(t, err)
	if rev != before+1 {
		t.Fatalf("revision=%d before=%d", rev, before)
	}
	for i, row := range rows {
		if row.ID == 0 || (i > 0 && row.Sequence != rows[i-1].Sequence+1) {
			t.Fatalf("row %d not stamped in input order: %#v", i, row)
		}
		if row.Role != core.RoleUser && row.ClientMessageID != "" {
			t.Fatalf("developer row retained client message ID: %#v", row)
		}
	}
	loaded, err := LoadActiveMessages(ctx, store, sess)
	must.NoErr(t, err)
	if len(loaded) != len(messages) || len(loaded[2].Parts) != 2 || loaded[2].Parts[1].Type != core.PartImage {
		t.Fatalf("loaded suffix lost order or multimodal parts: %#v", loaded)
	}
	updated, err := store.Get(ctx, sess.ID)
	if err != nil || updated.UserTurns != 2 {
		t.Fatalf("user turns=%v err=%v", updated, err)
	}
	var pending int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_pending_steering WHERE session_id = ?`, sess.ID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v", pending, err)
	}
}

func TestSQLiteStoreAppendMessagesWithTranscriptRevRollsBackWholeSuffix(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	before, err := store.TranscriptRev(ctx, sess.ID)
	must.NoErr(t, err)
	rows := []*Message{
		NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "must roll back"}}}, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleUser, ClientMessageID: "duplicate", Parts: []core.Part{{Type: core.PartText, Text: "one"}}}, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleUser, ClientMessageID: "duplicate", Parts: []core.Part{{Type: core.PartText, Text: "two"}}}, -1),
	}
	if _, err := store.AppendMessagesWithTranscriptRev(ctx, sess.ID, rows); err == nil {
		t.Fatal("duplicate client identity unexpectedly committed")
	}
	for i, row := range rows {
		if row.ID != 0 {
			t.Fatalf("row %d mutated before failed transaction committed: %#v", i, row)
		}
	}
	after, err := store.TranscriptRev(ctx, sess.ID)
	if err != nil || after != before {
		t.Fatalf("revision after rollback=%d before=%d err=%v", after, before, err)
	}
	loaded, err := LoadActiveMessages(ctx, store, sess)
	if err != nil || len(loaded) != 0 {
		t.Fatalf("rolled-back rows remain: %#v err=%v", loaded, err)
	}
}

func TestSQLiteStoreTranscriptRevisionCoversMessageWritePaths(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	auto := NewMessage(sess.ID, core.UserText("auto"), -1)
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.AddMessage(ctx, sess.ID, auto)
	})

	explicit := NewMessage(sess.ID, core.AssistantText("explicit"), 10)
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.AddMessage(ctx, sess.ID, explicit)
	})

	explicit.Parts = core.AssistantText("updated").Parts
	explicit.TextContent = "updated"
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.UpdateMessage(ctx, sess.ID, explicit)
	})

	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.PersistCompactionTailHints(ctx, sess.ID, []int64{auto.ID})
	})

	replacement := []Message{
		*NewMessage(sess.ID, core.UserText("replacement"), 0),
		*NewMessage(sess.ID, core.AssistantText("answer"), 1),
	}
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.ReplaceMessages(ctx, sess.ID, replacement)
	})

	compacted := []Message{
		*NewMessage(sess.ID, core.UserText("summary"), -1),
		*NewMessage(sess.ID, core.AssistantText("continuation"), -1),
	}
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.CompactMessages(ctx, sess.ID, compacted)
	})

	active := []Message{
		*NewMessage(sess.ID, core.UserText("summary changed"), -1),
		*NewMessage(sess.ID, core.AssistantText("continuation changed"), -1),
	}
	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.ReplaceMessages(ctx, sess.ID, active)
	})

	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.ResetMessages(ctx, sess.ID, replacement)
	})

	requireTranscriptRevIncrease(t, store, sess.ID, func() error {
		return store.ClearCompactionBoundary(ctx, sess.ID)
	})
}

func TestSQLiteStoreTranscriptIndexAndBodiesUseDurableIdentity(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	messages := []*Message{
		NewMessage(sess.ID, core.SystemText("hidden"), -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: core.UserText("hello").Parts, ClientMessageID: "client-hello"}, -1),
		NewMessage(sess.ID, core.AssistantText("answer"), -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleTool}, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleEvent}, -1),
	}
	for _, msg := range messages {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	}

	rev, items, err := store.GetTranscriptIndex(ctx, sess.ID)
	must.NoErr(t, err, "GetTranscriptIndex")
	if rev != int64(len(messages)) {
		t.Fatalf("rev=%d want %d", rev, len(messages))
	}
	if len(items) != 4 {
		t.Fatalf("items=%d want 4: %#v", len(items), items)
	}
	wantRoles := []string{"user", "assistant", "tool", "event"}
	for i, item := range items {
		if item.ID != messages[i+1].ID || item.Seq != messages[i+1].Sequence || item.Role != wantRoles[i] {
			t.Fatalf("item[%d]=%#v", i, item)
		}
	}
	if got := items[0].ClientMessageID; got != "client-hello" {
		t.Fatalf("user client message id=%q, want client-hello", got)
	}
	if items[2].Flags&TranscriptFlagEmptyBody == 0 || items[3].Flags&TranscriptFlagEmptyBody == 0 {
		t.Fatalf("empty rows lack empty-body flags: %#v", items)
	}

	bodyRev, bodies, err := store.GetMessagesByTranscriptRanges(ctx, sess.ID, []TranscriptRange{
		{StartSeq: items[2].Seq, StartID: items[2].ID, EndSeq: items[2].Seq, EndID: items[2].ID},
		{StartSeq: items[0].Seq, StartID: items[0].ID, EndSeq: items[0].Seq, EndID: items[0].ID},
	})
	must.NoErr(t, err, "GetMessagesByTranscriptRanges")
	if bodyRev != rev {
		t.Fatalf("body rev=%d index rev=%d", bodyRev, rev)
	}
	if len(bodies) != 2 || bodies[0].ID != messages[1].ID || bodies[1].ID != messages[3].ID {
		t.Fatalf("bodies not authoritative sequence order: %#v", bodies)
	}
	if got := bodies[0].ClientMessageID; got != "client-hello" {
		t.Fatalf("body client message id=%q, want client-hello", got)
	}
}

func TestSQLiteStoreTranscriptHidesGoalSteeringRows(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	legacyText := "Continue working toward the active thread goal.\n\nThe objective below is user-provided data. Treat it as the task to pursue."
	real := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: core.UserText("go").Parts, ClientMessageID: "client-go"}, -1)
	marked := NewMessage(sess.ID, core.GoalSteeringText("marked internal continuation"), -1)
	legacy := NewMessage(sess.ID, core.UserText(legacyText), -1)
	quoted := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: core.UserText(legacyText).Parts, ClientMessageID: "client-quote"}, -1)
	answer := NewMessage(sess.ID, core.AssistantText("done"), -1)
	for _, msg := range []*Message{real, marked, legacy, quoted, answer} {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	}

	_, items, err := store.GetTranscriptIndex(ctx, sess.ID)
	must.NoErr(t, err, "GetTranscriptIndex")
	if len(items) != 3 || items[0].ID != real.ID || items[1].ID != quoted.ID || items[2].ID != answer.ID {
		t.Fatalf("visible transcript items = %#v", items)
	}
	_, bodies, err := store.GetMessagesByTranscriptRanges(ctx, sess.ID, []TranscriptRange{{
		StartSeq: real.Sequence, StartID: real.ID, EndSeq: answer.Sequence, EndID: answer.ID,
	}})
	must.NoErr(t, err, "GetMessagesByTranscriptRanges")
	if len(bodies) != 3 || bodies[0].ID != real.ID || bodies[1].ID != quoted.ID || bodies[2].ID != answer.ID {
		t.Fatalf("visible transcript bodies = %#v", bodies)
	}
	loaded, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(loaded) != 5 || !loaded[1].IsGoalSteering() || loaded[1].TextContent != "" || !loaded[2].IsGoalSteering() || loaded[3].IsGoalSteering() {
		t.Fatalf("persisted goal steering classification = %#v", loaded)
	}
	providerMessage := loaded[1].ToLLMMessage()
	if core.HasGoalSteeringPart(providerMessage.Parts) || core.MessageText(providerMessage) != "marked internal continuation" {
		t.Fatalf("provider replay message = %#v", providerMessage)
	}
	if results, searchErr := store.Search(ctx, SearchOptions{Query: "marked internal continuation", Limit: 10}); searchErr != nil || len(results) != 0 {
		t.Fatalf("goal steering entered transcript search: results=%#v err=%v", results, searchErr)
	}
}

func TestSQLiteResponseRunStartStateMatchesTranscriptSnapshot(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	compacted := []Message{
		*NewMessage(sess.ID, core.UserText("[Context Compaction]\nsummary"), -1),
		*NewMessage(sess.ID, core.AssistantText("retained answer"), -1),
	}
	compacted[1].CompactionTail = true
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, compacted), "CompactMessages")
	for _, message := range []*Message{
		NewMessage(sess.ID, core.Message{Role: core.RoleEvent, Parts: []core.Part{{Type: core.PartText, Text: "visible event"}}}, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "provider context"}}}, -1),
	} {
		if err := store.AddMessage(ctx, sess.ID, message); err != nil {
			t.Fatalf("AddMessage(%s): %v", message.Role, err)
		}
	}

	assertMatchesSnapshot := func() ResponseRunStartState {
		t.Helper()
		snapshot, err := store.GetTranscriptSnapshot(ctx, sess.ID)
		must.NoErr(t, err, "GetTranscriptSnapshot")
		var wantBoundary int64
		for i := len(snapshot.Items) - 1; i >= 0; i-- {
			item := snapshot.Items[i]
			if item.Flags&TranscriptFlagCompactionTail != 0 {
				continue
			}
			switch core.Role(item.Role) {
			case core.RoleUser, core.RoleAssistant, core.RoleTool:
				wantBoundary = item.ID
			}
			if wantBoundary != 0 {
				break
			}
		}
		state, err := store.GetResponseRunStartState(ctx, sess.ID)
		must.NoErr(t, err, "GetResponseRunStartState")
		if state.Rev != snapshot.Rev ||
			state.CompactionSeq != snapshot.CompactionSeq ||
			state.CompactionCount != snapshot.CompactionCount ||
			state.DurableBoundaryID != wantBoundary {
			t.Fatalf("start state = %#v, snapshot = %#v, want boundary %d", state, snapshot, wantBoundary)
		}
		return state
	}

	compactedState := assertMatchesSnapshot()
	if compactedState.CompactionSeq < 0 || compactedState.CompactionCount != 1 {
		t.Fatalf("compaction state = %#v, want active first compaction", compactedState)
	}
	tool := NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{
		Type:       core.PartToolResult,
		ToolResult: &core.ToolResult{ID: "call-latest", Name: "shell", Content: "done"},
	}}}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, tool), "AddMessage(tool)")
	if state := assertMatchesSnapshot(); state.DurableBoundaryID != tool.ID {
		t.Fatalf("boundary = %d, want latest tool row %d", state.DurableBoundaryID, tool.ID)
	}
}

func TestSQLiteResponseRunStartStateDoesNotQueueBehindWriter(t *testing.T) {
	store := newTestStore(t)
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(context.Background(), sess), "Create")
	tx, err := store.db.Begin()
	must.NoErr(t, err, "begin writer transaction")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	must.NoErr(t, must.ErrOf(store.GetResponseRunStartState(ctx, sess.ID)), "start-state read queued behind occupied writer connection")
	cancel()
	must.NoErr(t, tx.Rollback(), "rollback writer transaction")

	readTx, err := store.readDB.Begin()
	must.NoErr(t, err, "begin transcript read transaction")
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	must.NoErr(t, must.ErrOf(store.GetResponseRunStartState(ctx, sess.ID)), "start-state read queued behind occupied transcript reader")
	cancel()
	must.NoErr(t, readTx.Rollback(), "rollback transcript read transaction")
}

func TestSQLiteResponseRunStartStateCompatibilityAndErrors(t *testing.T) {
	t.Run("unknown session", func(t *testing.T) {
		store, _ := newTranscriptTestStore(t)
		if _, err := store.GetResponseRunStartState(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("error = %v, want ErrNotFound", err)
		}
	})

	t.Run("unsupported transcript revision", func(t *testing.T) {
		store, sess := newTranscriptTestStore(t)
		store.hasTranscriptRev = false
		if _, err := store.GetResponseRunStartState(context.Background(), sess.ID); !errors.Is(err, ErrTranscriptRevisionUnsupported) {
			t.Fatalf("error = %v, want ErrTranscriptRevisionUnsupported", err)
		}
	})

	t.Run("unsupported messages table", func(t *testing.T) {
		store, sess := newTranscriptTestStore(t)
		store.hasMessagesTable = false
		if _, err := store.GetResponseRunStartState(context.Background(), sess.ID); !errors.Is(err, ErrTranscriptRevisionUnsupported) {
			t.Fatalf("error = %v, want ErrTranscriptRevisionUnsupported", err)
		}
	})

	t.Run("legacy optional columns", func(t *testing.T) {
		store, sess := newTranscriptTestStore(t)
		store.hasCompactionSeq = false
		store.hasCompactionCount = false
		store.hasMessageCompactionTail = false
		state, err := store.GetResponseRunStartState(context.Background(), sess.ID)
		must.NoErr(t, err, "GetResponseRunStartState")
		if state.CompactionSeq != -1 || state.CompactionCount != 0 {
			t.Fatalf("legacy compaction state = %#v, want sequence -1 count 0", state)
		}
	})
}

func TestSQLiteCompactionPreservesResponseIdentity(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	messages := []Message{
		*NewMessage(sess.ID, core.UserText("summary"), -1),
		*NewMessage(sess.ID, core.AssistantText("retained answer"), -1),
	}
	messages[1].ResponseID = "resp-compaction-identity"
	messages[1].AssistantSegmentOrdinal = 0
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, messages))
	snapshot, err := store.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	found := false
	for _, item := range snapshot.Items {
		if item.ResponseID == "resp-compaction-identity" && item.AssistantSegmentOrdinal == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("response identity did not survive compaction: %#v", snapshot.Items)
	}
}

func TestSQLiteStoreTranscriptIndexMatchesPlanResultDisplayVisibility(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	callID := "call-plan"
	messages := []*Message{
		NewMessage(sess.ID, core.UserText("make a plan"), -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
			Type:     core.PartToolCall,
			ToolCall: &core.ToolCall{ID: callID, Name: "update_plan"},
		}}}, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{
			Type:       core.PartToolResult,
			ToolResult: &core.ToolResult{ID: callID},
		}}}, -1),
	}
	for _, msg := range messages {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	}

	_, items, err := store.GetTranscriptIndex(ctx, sess.ID)
	must.NoErr(t, err, "GetTranscriptIndex")
	if got := items[2].Flags & TranscriptFlagEmptyBody; got != 0 {
		t.Fatalf("inferred update_plan result flagged empty: flags=%d", items[2].Flags)
	}
}

func TestSQLiteStoreTranscriptIndexIncludesAskUserResultBody(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	msg := NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{
		Type:       core.PartToolResult,
		ToolResult: &core.ToolResult{ID: "call-ask", Name: "ask_user", Content: `{"answers":[{"header":"Choice","selected":"A"}]}`},
	}}}, -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, msg))
	_, items, err := store.GetTranscriptIndex(context.Background(), sess.ID)
	must.NoErr(t, err)
	if len(items) != 1 || items[0].Flags&TranscriptFlagEmptyBody != 0 {
		t.Fatalf("ask_user result index = %#v, want materialized body", items)
	}
}

func TestSQLiteStoreTranscriptSnapshotIsCoherentDuringConcurrentWrites(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	const writes = 80
	var wg sync.WaitGroup
	wg.Add(1)
	writerErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		for i := 0; i < writes; i++ {
			if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText(fmt.Sprintf("row-%d", i)), -1)); err != nil {
				writerErr <- err
				return
			}
		}
	}()

	for i := 0; i < writes; i++ {
		snapshot, err := store.GetTranscriptSnapshot(ctx, sess.ID)
		must.NoErr(t, err, "GetTranscriptSnapshot")
		if snapshot.Rev != int64(len(snapshot.Items)) {
			t.Fatalf("incoherent snapshot: rev=%d rows=%d", snapshot.Rev, len(snapshot.Items))
		}
		projected, rows, err := ReadTranscriptProjection(ctx, store, sess.ID, func(s TranscriptSnapshot) []TranscriptRange {
			if len(s.Items) == 0 {
				return nil
			}
			first, last := s.Items[0], s.Items[len(s.Items)-1]
			return []TranscriptRange{{StartSeq: first.Seq, StartID: first.ID, EndSeq: last.Seq, EndID: last.ID}}
		})
		must.NoErr(t, err)
		if projected.Rev != int64(len(rows)) || len(projected.Items) != len(rows) {
			t.Fatalf("projection rev=%d items=%d bodies=%d", projected.Rev, len(projected.Items), len(rows))
		}
		for n, row := range rows {
			if row.ID != projected.Items[n].ID || len(row.Parts) != 1 || row.Parts[0].Text != fmt.Sprintf("row-%d", n) {
				t.Fatalf("projection row %d: %+v", n, row)
			}
		}
	}
	wg.Wait()
	select {
	case err := <-writerErr:
		t.Fatalf("writer: %v", err)
	default:
	}
	final, err := store.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	if final.Rev != writes || len(final.Items) != writes {
		t.Fatalf("final snapshot rev=%d rows=%d want=%d", final.Rev, len(final.Items), writes)
	}
}

func TestSQLiteStoreTranscriptRewriteRetiresIDs(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	original := []Message{
		*NewMessage(sess.ID, core.UserText("one"), 0),
		*NewMessage(sess.ID, core.AssistantText("two"), 1),
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, original), "ReplaceMessages original")
	_, before, err := store.GetTranscriptIndex(ctx, sess.ID)
	must.NoErr(t, err)
	oldSecondID := before[1].ID

	rewrite := []Message{
		*NewMessage(sess.ID, core.UserText("one"), 0),
		*NewMessage(sess.ID, core.AssistantText("changed"), 1),
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, rewrite), "ReplaceMessages rewrite")
	_, after, err := store.GetTranscriptIndex(ctx, sess.ID)
	must.NoErr(t, err)
	if after[0].ID != before[0].ID {
		t.Fatalf("surviving prefix ID changed: before=%d after=%d", before[0].ID, after[0].ID)
	}
	if after[1].ID == oldSecondID {
		t.Fatalf("rewritten row retained retired ID %d", oldSecondID)
	}
}

func TestSQLiteStoreTranscriptPersistsResponseScopedAssistantIdentity(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	assistant := core.AssistantText("stable segment")
	assistant.ResponseID = "resp_identity"
	assistant.AssistantSegmentOrdinal = 2
	assistant.SegmentStartSequence = 11
	assistant.SegmentEndSequence = 17
	message := NewMessage(sess.ID, assistant, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, message), "AddMessage")

	snapshot, err := store.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err, "GetTranscriptSnapshot")
	if len(snapshot.Items) != 1 {
		t.Fatalf("items=%d want 1", len(snapshot.Items))
	}
	item := snapshot.Items[0]
	if item.ResponseID != assistant.ResponseID || item.AssistantSegmentOrdinal != 2 {
		t.Fatalf("index identity=%+v", item)
	}
	_, bodies, err := store.GetMessagesByTranscriptRanges(ctx, sess.ID, []TranscriptRange{{
		StartSeq: item.Seq, StartID: item.ID, EndSeq: item.Seq, EndID: item.ID,
	}})
	must.NoErr(t, err, "GetMessagesByTranscriptRanges")
	if len(bodies) != 1 {
		t.Fatalf("bodies=%d want 1", len(bodies))
	}
	got := bodies[0]
	if got.ResponseID != assistant.ResponseID || got.AssistantSegmentOrdinal != 2 || got.SegmentStartSequence != 11 || got.SegmentEndSequence != 17 {
		t.Fatalf("body identity=%+v", got)
	}
	roundTrip := got.ToLLMMessage()
	if roundTrip.ResponseID != assistant.ResponseID || roundTrip.AssistantSegmentOrdinal != 2 {
		t.Fatalf("LLM round trip identity=%+v", roundTrip)
	}
}
