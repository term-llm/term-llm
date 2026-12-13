package compactiondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// ActiveStart returns the first sequence of the active context, or
// -1 when the whole transcript is active. It mirrors LoadActiveMessages: no
// boundary (HasCompactionBoundary's rule) or a stale one with no rows at or
// after it both mean the whole transcript, and the rewrite then clears it.
func ActiveStart(ctx context.Context, tx *sql.Tx, sessionID string, hasCount bool) (int, error) {
	query := "SELECT compaction_seq, 0 FROM sessions WHERE id = ?"
	if hasCount {
		query = "SELECT compaction_seq, COALESCE(compaction_count, 0) FROM sessions WHERE id = ?"
	}
	var startSeq, compactionCount int
	err := tx.QueryRowContext(ctx, query, sessionID).Scan(&startSeq, &compactionCount)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("load compaction boundary: %w", err)
	}
	if startSeq < 0 || (startSeq == 0 && compactionCount <= 0) {
		return -1, nil
	}
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ? AND sequence >= ?)", sessionID, startSeq).Scan(&active); err != nil {
		return 0, fmt.Errorf("load active context: %w", err)
	}
	if !active {
		return -1, nil
	}
	return startSeq, nil
}

// Advance publishes the new boundary and cache route and invalidates the old
// provider checkpoint, all in the transaction that appended the summary.
func Advance(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sessionID string, startSeq int, routingID string, hasCount, hasRoutingID bool) error {
	set := []string{"compaction_seq = ?", "updated_at = ?"}
	args := []any{startSeq, time.Now()}
	if hasCount {
		set = append(set, "compaction_count = COALESCE(compaction_count, 0) + 1")
	}
	if hasRoutingID {
		set = append(set, "cache_routing_id = ?")
		args = append(args, routingID)
	}
	query := "UPDATE sessions SET " + strings.Join(set, ", ") + " WHERE id = ?"
	if _, err := tx.ExecContext(ctx, query, append(args, sessionID)...); err != nil {
		return fmt.Errorf("update compaction metadata: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_provider_state WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("reset provider state for compaction: %w", err)
	}
	return nil
}

// ReplacementColumns are the optional session/message columns present on disk.
type ReplacementColumns struct {
	LastUserMessageAt, LastMessageAt, CompactionTail, Sequence, Count bool
}

// UpdateReplacementMetadata keeps session counters and the active boundary in
// sync with a transcript replacement.
func UpdateReplacementMetadata(ctx context.Context, tx *sql.Tx, sessionID string, now time.Time, clearCompactionBoundary bool, columns ReplacementColumns) error {
	setClauses := []string{
		"updated_at = ?",
	}
	args := []any{now}
	if clearCompactionBoundary {
		setClauses = append(setClauses, "user_turns = (SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user')")
		args = append(args, sessionID)
	}

	if columns.LastUserMessageAt {
		// Preserve existing user-activity semantics: every persisted user row counts,
		// including any internal context-summary user rows that ReplaceMessages is
		// asked to make part of the complete transcript.
		setClauses = append(setClauses, "last_user_message_at = (SELECT MAX(created_at) FROM messages WHERE session_id = ? AND role = 'user')")
		args = append(args, sessionID)
	}
	if columns.LastMessageAt {
		// last_message_at drives visible conversation activity and matches
		// insertMessageAndBumpSession: user/assistant rows count unless they are
		// retained compaction-tail context.
		visibleTailClause := ""
		if columns.CompactionTail {
			visibleTailClause = " AND COALESCE(compaction_tail, FALSE) = FALSE"
		}
		// The role/created_at index can scan messages from every session for the
		// MAX with an IN predicate. Keep this work on the target session while
		// the transaction holds SQLite's writer lock (index added by migration 21).
		setClauses = append(setClauses, "last_message_at = (SELECT MAX(created_at) FROM messages INDEXED BY idx_messages_session_role WHERE session_id = ? AND role IN ('user', 'assistant')"+visibleTailClause+")")
		args = append(args, sessionID)
	}
	if clearCompactionBoundary {
		if columns.Sequence {
			setClauses = append(setClauses, "compaction_seq = -1")
		}
		if columns.Count {
			setClauses = append(setClauses, "compaction_count = 0")
		}
	}

	args = append(args, sessionID)
	query := "UPDATE sessions SET " + strings.Join(setClauses, ", ") + " WHERE id = ?"
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("update session replacement metadata: %w", err)
	}
	return nil
}

// DropLeadingSystem removes request-only instructions from persisted compaction.
func DropLeadingSystem(messages []core.Message) []core.Message {
	start := 0
	for start < len(messages) && messages[start].Role == core.RoleSystem {
		start++
	}
	// A compaction result should always include a summary row after any system
	// prompt. If it somehow does not, preserve the original result instead of
	// creating an empty persisted boundary.
	if start >= len(messages) {
		return messages
	}
	return messages[start:]
}
