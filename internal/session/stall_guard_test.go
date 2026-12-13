package session

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestStallGuardNudgePersistsHidden(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	open := func() *SQLiteStore {
		t.Helper()
		s, err := NewSQLiteStore(Config{Enabled: true, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	store := open()
	sess := &Session{ID: NewID(), Provider: "fixture", Model: "fixture", Mode: ModeChat}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	operator := NewMessage(sess.ID, core.UserText(`Check the build; the literal "Type":"stall_guard_nudge" is quoted.`), -1)
	nudge := NewMessage(sess.ID, core.StallGuardNudgeText("unique hidden harness notice"), -1)
	if _, err := store.AppendMessagesWithTranscriptRev(ctx, sess.ID, []*Message{operator, nudge}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	defer store.Close()
	loaded, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(loaded) != 2 || loaded[1].TextContent != "" || !core.IsStallGuardNudgeMessage(loaded[1].ToLLMMessage()) || core.MessageText(loaded[1].ToLLMMessage()) != "unique hidden harness notice" {
		t.Fatalf("persisted history: %+v, err=%v", loaded, err)
	}
	_, rows, err := store.GetTranscriptIndex(ctx, sess.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != operator.ID {
		t.Fatalf("visible transcript: %+v, err=%v", rows, err)
	}
	if id, err := store.GetLatestVisibleMessageID(ctx, sess.ID); err != nil || id != operator.ID {
		t.Fatalf("latest visible = %v, err=%v", id, err)
	}
	if results, err := store.Search(ctx, SearchOptions{Query: "unique hidden harness notice", Limit: 10}); err != nil || len(results) != 0 {
		t.Fatalf("nudge entered search: %v, err=%v", results, err)
	}
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Undo targets the operator's turn, never the trailing harness notice.
	result, err := store.UndoLastUserTurn(ctx, sess.ID, state)
	if err != nil || result.UserText != core.MessageText(operator.ToLLMMessage()) {
		t.Fatalf("undo = %+v, err=%v", result, err)
	}
}
