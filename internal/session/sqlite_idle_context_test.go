package session

import (
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
)

func TestIdleContextExcerptRespectsActiveBoundaryAndPromptMarkers(t *testing.T) {
	store, sess := newBranchTestStore(t)
	ctx := t.Context()
	addBranchTestMessage(t, store, sess.ID, core.UserText("archived question"))
	addBranchTestMessage(t, store, sess.ID, core.AssistantText("archived answer"))
	result := &engine.CompactionResult{NewMessages: []core.Message{
		core.UserText(engine.SummaryPrefix + "archived summary"), core.AssistantText(engine.CompactionAckText),
		core.UserText("retained raw duplicate"), core.AssistantText("retained raw reply"),
	}}
	if _, _, _, err := ApplyCompaction(ctx, store, sess, nil, result); err != nil {
		t.Fatal(err)
	}
	older := addBranchTestMessage(t, store, sess.ID, core.UserText("older active question"))
	addBranchTestMessage(t, store, sess.ID, core.AssistantText("older active answer"))
	prompt := core.UserText("latest genuine user prompt")
	prompt.ClientMessageID = "owner-input"
	prompt.Parts = append(prompt.Parts, core.Part{Type: core.PartPlatformContext})
	latest := addBranchTestMessage(t, store, sess.ID, prompt)
	addBranchTestMessage(t, store, sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "synthetic notice"}, {Type: core.PartJobNotification}}})
	reply := addBranchTestMessage(t, store, sess.ID, core.AssistantText("latest final answer"))
	rows, err := store.IdleContextExcerpt(ctx, sess.ID, 1)
	if err != nil || len(rows) != 2 || rows[0].ID != reply.ID || rows[1].ID != latest.ID {
		t.Fatalf("platform/hidden marker substituted an older prompt: rows=%+v err=%v", rows, err)
	}
	rows, err = store.IdleContextExcerpt(ctx, sess.ID, 10)
	if err != nil || len(rows) != 4 || rows[len(rows)-1].ID != older.ID {
		t.Fatalf("archive or compaction tail escaped active bound: rows=%+v err=%v", rows, err)
	}
}

func TestIdleContextStaleAnchorCannotCommit(t *testing.T) {
	for _, stale := range []string{"tip", "pending", "fork", "fence", "pending+fence", "SQL error"} {
		t.Run(stale, func(t *testing.T) {
			store, sess := newBranchTestStore(t)
			ctx := t.Context()
			addBranchTestMessage(t, store, sess.ID, core.UserText("before"))
			answer := core.AssistantText("answered")
			answer.ResponseID = "completed-response"
			last := addBranchTestMessage(t, store, sess.ID, answer)
			rev, err := store.TranscriptRev(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(ctx, `INSERT INTO session_attention (session_id,latest_attention_seq,response_id,run_epoch,outcome,final_rev,terminal_at,updated_at) VALUES (?,1,?,1,'completed',?,?,0)`, sess.ID, answer.ResponseID, rev, last.CreatedAt.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "new-response", SessionID: sess.ID, OwnerInstanceID: "test-owner", StartedRev: rev})
			if err != nil {
				t.Fatal(err)
			}
			fence := ResponseRunFence{ResponseID: "new-response", OwnerInstanceID: "test-owner", FencingToken: lease.FencingToken}
			anchor, err := store.ReadIdleContextAnchor(ctx, sess.ID, fence.ResponseID, rev)
			if err != nil || anchor.RowID != last.ID {
				t.Fatalf("anchor=%+v err=%v", anchor, err)
			}
			switch stale {
			case "tip":
				addBranchTestMessage(t, store, sess.ID, core.UserText("intervening input"))
			case "pending", "pending+fence":
				if err := store.SavePendingSteering(ctx, PendingSteering{SessionID: sess.ID, ID: "other", Message: core.UserText("pending")}); err != nil {
					t.Fatal(err)
				}
			case "fork":
				if _, err := store.db.ExecContext(ctx, `INSERT INTO session_branches (child_session_id,parent_session_id,fork_after_sequence) VALUES (?,'fork-source',0)`, sess.ID); err != nil {
					t.Fatal(err)
				}
				if got, err := store.ReadIdleContextAnchor(ctx, sess.ID, fence.ResponseID, rev); err != nil || got.RowID != 0 {
					t.Fatalf("existing branch edge did not exclude idle trim: %+v, %v", got, err)
				}
			case "SQL error":
				if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET goal = 'invalid-json' WHERE id = ?`, sess.ID); err != nil {
					t.Fatal(err)
				}
			}
			if stale == "fence" || stale == "pending+fence" {
				fence.FencingToken++
			}
			if err := store.SaveProviderState(ctx, sess.ID, "mock", []byte(`{"prior":true}`)); err != nil {
				t.Fatal(err)
			}
			result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText(engine.SummaryPrefix), core.AssistantText(engine.CompactionAckText)}}
			opening := NewMessage(sess.ID, core.UserText("must not commit"), -1)
			_, _, _, err = store.ApplyIdleContextCompaction(WithResponseRunFence(ctx, fence), sess, anchor, rev, result, []*Message{opening})
			if err == nil || errors.Is(err, compactiondb.ErrIdleIneligible) != (stale == "pending" || stale == "fork") ||
				errors.Is(err, ErrResponseRunLeaseLost) != (stale == "fence" || stale == "pending+fence") {
				t.Fatalf("wrong idle result for %s: %v", stale, err)
			}
			got, err := store.Get(ctx, sess.ID)
			if err != nil || opening.ID != 0 || got.CompactionCount != 0 || got.CacheRoutingID != sess.CacheRoutingID {
				t.Fatalf("failed write moved boundary or opening: %+v error=%v opening=%+v", got, err, opening)
			}
			if state, err := store.LoadProviderState(ctx, sess.ID, "mock"); err != nil || len(state) == 0 {
				t.Fatalf("failed write erased provider state: %q %v", state, err)
			}
		})
	}
}

func TestIdleContextAnchorUsesRealCompletionTime(t *testing.T) {
	store, sess := newBranchTestStore(t)
	ctx := t.Context()
	answer := core.AssistantText("answer")
	answer.ResponseID = "old-response"
	last := addBranchTestMessage(t, store, sess.ID, answer)
	endedAt := last.CreatedAt.Add(time.Hour).Truncate(time.Millisecond)
	rev, err := store.TranscriptRev(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO session_attention (session_id,latest_attention_seq,response_id,run_epoch,outcome,final_rev,terminal_at,updated_at) VALUES (?,1,?,1,'completed',?,?,0)`, sess.ID, answer.ResponseID, rev, endedAt.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	anchor, err := store.ReadIdleContextAnchor(ctx, sess.ID, "next", rev)
	if err != nil || anchor.RowID != last.ID || !anchor.ActivityAt.Equal(endedAt) {
		t.Fatalf("assistant start time replaced actual completion time: %+v %v", anchor, err)
	}
}

func TestIdleContextOffsetTimestampSurvivesRecheck(t *testing.T) {
	store, sess := newBranchTestStore(t)
	ctx := t.Context()
	addBranchTestMessage(t, store, sess.ID, core.UserText("before"))
	answer := core.AssistantText("answer with offset timestamp")
	answer.ResponseID = "old-response"
	row := NewMessage(sess.ID, answer, -1)
	row.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("ACST", (9*60+30)*60))
	rev, err := store.AddMessageWithTranscriptRev(ctx, sess.ID, row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO session_attention (session_id,latest_attention_seq,response_id,run_epoch,outcome,final_rev,terminal_at,updated_at) VALUES (?,1,?,1,'completed',?,?,0)`, sess.ID, answer.ResponseID, rev, row.CreatedAt.Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	runID, owner := "next-response", "test-owner"
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: runID, SessionID: sess.ID, OwnerInstanceID: owner, StartedRev: rev})
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := store.ReadIdleContextAnchor(ctx, sess.ID, runID, rev)
	if err != nil || anchor.RowID != row.ID || !anchor.ActivityAt.Equal(row.CreatedAt) {
		t.Fatalf("did not read the offset assistant timestamp: %+v %v", anchor, err)
	}
	// SQLite may allocate separate Locations when it decodes a half-hour
	// offset. Guarantee distinct pointers even if a future driver caches them.
	anchor.ActivityAt = anchor.ActivityAt.In(time.FixedZone("test half-hour", (9*60+30)*60))
	fence := ResponseRunFence{ResponseID: runID, OwnerInstanceID: owner, FencingToken: lease.FencingToken}
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText(engine.SummaryPrefix), core.AssistantText(engine.CompactionAckText)}}
	opening := NewMessage(sess.ID, core.UserText("new question"), -1)
	_, got, _, err := store.ApplyIdleContextCompaction(WithResponseRunFence(ctx, fence), sess, anchor, rev, result, []*Message{opening})
	if err != nil || got.CompactionCount != 1 || opening.ID == 0 {
		t.Fatalf("same instant refused at commit: %+v %v", got, err)
	}
}
