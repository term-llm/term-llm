package testutil

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

type StreamingCompactionCallbacks struct {
	Snapshot engine.AssistantSnapshotCallback
	Compact  engine.CompactionCallback
	Finish   engine.ResponseCompletedCallback
}

// CheckStreamingCompaction exercises each host's real persistence callbacks.
// A post-response compaction must neither duplicate the pending assistant nor
// move it past a concurrent user message. The original ID must still finalize.
func CheckStreamingCompaction(t *testing.T, callbacks func(session.Store, *session.Session) StreamingCompactionCallbacks) {
	t.Helper()
	for _, tc := range []struct {
		name      string
		displaced bool
	}{{"carry", false}, {"concurrent_append", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
			sess := &session.Session{ID: session.NewID(), CompactionSeq: -1}
			if err := store.Create(ctx, sess); err != nil {
				t.Fatal(err)
			}
			appendUser := func(text string) {
				t.Helper()
				if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText(text), -1)); err != nil {
					t.Fatal(err)
				}
			}
			appendUser("original")
			host := callbacks(store, sess)
			if err := host.Snapshot(ctx, 0, core.AssistantText("partial")); err != nil {
				t.Fatal(err)
			}
			before, err := store.GetMessages(ctx, sess.ID, 0, 0)
			if err != nil || len(before) != 2 || before[1].ID <= 0 {
				t.Fatalf("missing snapshot: %+v, %v", before, err)
			}
			if tc.displaced {
				appendUser("steering")
			}
			const brief = "[Context Compaction]\nsummary"
			err = host.Compact(ctx, &engine.CompactionResult{NewMessages: []core.Message{core.UserText(brief)}})
			if (err != nil) != tc.displaced {
				t.Fatalf("compaction error = %v, displaced = %v", err, tc.displaced)
			}
			if err := host.Finish(ctx, 0, core.AssistantText("final"), core.TurnMetrics{}); err != nil {
				t.Fatal(err)
			}
			after, err := store.GetMessages(ctx, sess.ID, 0, 0)
			if err != nil || len(after) != 3 || after[0].TextContent != "original" {
				t.Fatalf("unexpected transcript: %+v, %v", after, err)
			}
			saved, err := store.Get(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			final := after[2]
			if tc.displaced {
				if saved.CompactionCount != 0 || after[2].TextContent != "steering" {
					t.Fatalf("moved boundary or lost steering: %+v", after)
				}
				final = after[1]
			} else if saved.CompactionCount != 1 || saved.CompactionSeq != 1 || after[1].TextContent != brief {
				t.Fatalf("missing committed boundary: %+v", after)
			}
			if final.ID != before[1].ID || final.TextContent != "final" {
				t.Fatalf("snapshot not finalized in place: %+v", after)
			}
		})
	}
}
