package session

import (
	"context"
	"database/sql"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
)

// AsIdleContextStore exposes the guarded SQLite operation through the ordinary
// logging wrapper. Stores without revisioned, fenced writes don't opt in.
func AsIdleContextStore(store Store) (*SQLiteStore, bool) {
	if log, ok := store.(*LoggingStore); ok {
		return AsIdleContextStore(log.Store)
	}
	s, ok := store.(*SQLiteStore)
	return s, ok && s.SupportsBatchTranscriptWriter()
}

// ReadIdleContextAnchor recognizes only a fully settled previous response.
// The condition is rechecked with the append transaction before modifying it.
func (s *SQLiteStore) ReadIdleContextAnchor(ctx context.Context, sessionID, currentRunID string, rev int64) (compactiondb.IdleAnchor, error) {
	return compactiondb.ReadIdleAnchor(ctx, s.responseRunStateReadDB(), sessionID, currentRunID, rev)
}

// IdleContextExcerpt fetches at most one prompt and one text reply per
// exchange. As with title refresh, media-only prompts still bound exchanges;
// never mistake a hidden or retained user row for an opening prompt.
func (s *SQLiteStore) IdleContextExcerpt(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	return queryMessages(ctx, s.queryDB(), "read idle context excerpt", compactiondb.IdleExcerpt(s.messageSelectCols()), sessionID, limit, engine.CompactionAckText)
}

type idleContextWrite struct {
	anchor   compactiondb.IdleAnchor
	rev      int64
	routing  string
	messages []Message
	parts    []string
}

// startIdleContextWrite runs under the same BEGIN IMMEDIATE as the ordinary
// opening rows. Failure rolls back both the new boundary and the fresh input.
func (s *SQLiteStore) startIdleContextWrite(ctx context.Context, conn *sql.Conn, sessionID string, start int, idle *idleContextWrite) (int, error) {
	fence, ok := ResponseRunFenceFromContext(ctx)
	if !ok {
		return 0, ErrResponseRunLeaseLost
	}
	if err := compactiondb.CheckIdleAppend(ctx, conn, sessionID, fence.ResponseID, fence.OwnerInstanceID, fence.FencingToken, idle.rev, idle.anchor); err != nil {
		return 0, responseLeaseError("check idle context write", err)
	}
	if err := insertReplacementMessagesTx(ctx, conn, sessionID, idle.messages, idle.parts, 0, start, true); err != nil {
		return 0, err
	}
	return start + len(idle.messages), compactiondb.AdvanceIdle(ctx, conn, sessionID, start, idle.routing)
}

// ApplyIdleContextCompaction appends the ordinary compaction marker and the
// admitted run's opening rows atomically, without counting internal rows as
// user turns or publishing them as response output. Opening receives its IDs.
func (s *SQLiteStore) ApplyIdleContextCompaction(ctx context.Context, sess *Session, anchor compactiondb.IdleAnchor, rev int64, result *engine.CompactionResult, opening []*Message) ([]Message, *Session, int64, error) {
	var finalRev int64
	rows, _, refreshed, err := applyCompaction(ctx, s, sess, nil, result, false, func(ctx context.Context, refreshed *Session, messages []Message, routing string) error {
		parts, err := prepareReplacementMessageParts(messages, s.cfg.StripImageBase64)
		if err != nil {
			return err
		}
		finalRev, err = s.appendMessagesWithRush(ctx, refreshed.ID, opening, nil, &idleContextWrite{anchor: anchor, rev: rev, routing: routing, messages: messages, parts: parts})
		if err == nil {
			// Keep the boundary even if the best-effort metadata refresh fails.
			refreshed.CompactionSeq = opening[0].Sequence - len(messages)
			refreshed.CompactionCount++
			refreshed.UserTurns++
		}
		return err
	})
	return rows, refreshed, finalRev, err
}
