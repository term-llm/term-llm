// Package compactiondb handles the SQLite boundary between archived and in-flight messages.
package compactiondb

import (
	"context"
	"database/sql"
	"fmt"
)

// A streaming assistant snapshot may already be durable when post-response
// compaction summarizes the messages *before* this response. Carry the exact
// unfinished row to the active side, retaining its ID for the final upsert.
// Never infer ownership from role, text or a tool-call identifier.
type pendingCompactionRow struct {
	store     *sql.DB
	sessionID string
	id        int64
}

type pendingCompactionKey struct{}

func WithPending(ctx context.Context, db *sql.DB, sessionID string, id int64) context.Context {
	return context.WithValue(ctx, pendingCompactionKey{}, pendingCompactionRow{db, sessionID, id})
}

// Reserve the old last sequence for the summary. If another writer appended
// anything since the snapshot, abort compaction and keep the old boundary.
func Start(ctx context.Context, db *sql.DB, tx *sql.Tx, sessionID string, count int) (int, error) {
	var last int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence), -1) FROM messages WHERE session_id = ?", sessionID).Scan(&last); err != nil {
		return 0, fmt.Errorf("get max sequence: %w", err)
	}
	pending, ok := ctx.Value(pendingCompactionKey{}).(pendingCompactionRow)
	if !ok {
		return last + 1, nil
	}
	if pending.store != db || pending.sessionID != sessionID || count == 0 {
		return 0, fmt.Errorf("invalid pending assistant at compaction")
	}
	result, err := tx.ExecContext(ctx, `UPDATE messages SET sequence = ? WHERE session_id = ? AND id = ? AND sequence = ? AND role = 'assistant' AND COALESCE(compaction_tail,FALSE) = FALSE`, last+count, sessionID, pending.id, last)
	if err != nil {
		return 0, fmt.Errorf("carry pending assistant: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return 0, fmt.Errorf("pending assistant changed before compaction")
	}
	return last, nil
}
