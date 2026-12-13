// Package activetimedb owns SQLite operations for response leases and active time.
package activetimedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// Checkpoint is a run's measured work and its ordering token.
// A nil checkpoint means no sample, not zero work.
type Checkpoint struct {
	ActiveMs  int64
	ActiveSeq int64
}

const RunningTimedIndex = `CREATE INDEX IF NOT EXISTS serve_response_lifecycle_running_timed
 ON serve_response_lifecycle(session_id, fencing_token DESC) WHERE state = 'running' AND active_ms IS NOT NULL;`

func SessionTimingColumns(prefix string, hasTurnFence bool) string {
	// The globally unique fence identifies the run unambiguously; read it in
	// the same statement as the credited counters. Zero means no running row.
	id := prefix + "id"
	if prefix == "" {
		id = "sessions.id"
	}
	turnFence := "0" // Read-only pre-release v76 databases can lack this column.
	if hasTurnFence {
		turnFence = prefix + "turn_active_fence"
	}
	return prefix + "active_ms, " + prefix + "active_turns, " + prefix + "turn_started_at, " + prefix + "turn_active_base_ms, " + prefix + "has_active_time, " +
		`COALESCE((SELECT l.fencing_token FROM serve_response_lifecycle l
      WHERE l.session_id = ` + id + ` AND l.state = 'running' AND l.active_ms IS NOT NULL
      ORDER BY l.fencing_token DESC LIMIT 1), 0), ` + turnFence
}

func MigrateV76(db sqliteutil.Executor) error {
	for _, col := range []struct{ table, name, shape string }{
		{"sessions", "active_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "active_turns", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "turn_started_at", "INTEGER"},
		{"sessions", "turn_active_base_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "turn_active_fence", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "has_active_time", "INTEGER NOT NULL DEFAULT 0"},
		{"serve_response_lifecycle", "active_ms", "INTEGER"},
		{"serve_response_lifecycle", "active_seq", "INTEGER NOT NULL DEFAULT 0"},
	} {
		exists, err := sqliteutil.ColumnExists(db, col.table, col.name)
		if err != nil {
			return fmt.Errorf("inspect %s.%s: %w", col.table, col.name, err)
		}
		if !exists {
			if _, err := db.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.shape); err != nil {
				return fmt.Errorf("add %s.%s: %w", col.table, col.name, err)
			}
		}
	}
	if _, err := db.Exec(RunningTimedIndex); err != nil {
		return fmt.Errorf("index running timed responses: %w", err)
	}
	return nil
}

// MigrateV77 repairs pre-release v76 databases created before the turn fence
// was added. Existing fences are left intact; older turns have no recorded fence.
func MigrateV77(db sqliteutil.Executor) error {
	exists, err := sqliteutil.ColumnExists(db, "sessions", "turn_active_fence")
	if err != nil {
		return fmt.Errorf("inspect sessions.turn_active_fence: %w", err)
	}
	if !exists {
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN turn_active_fence INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add sessions.turn_active_fence: %w", err)
		}
	}
	return nil
}

func StartTurn(ctx context.Context, tx *sql.Tx, sessionID string, started time.Time, fence int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET turn_started_at = ?, turn_active_fence = ?,
		turn_active_base_ms = active_ms, active_turns = active_turns + 1 WHERE id = ?`, started.UnixMilli(), fence, sessionID); err != nil {
		return fmt.Errorf("start active turn: %w", err)
	}
	return nil
}

// Credit keeps late work from a previous admission out of the current turn.
// The turn fence orders admissions even if their wall timestamps are equal.
func Credit(ctx context.Context, tx *sql.Tx, sessionID string, fence int64, activeMs sql.NullInt64) error {
	if !activeMs.Valid {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET active_ms = active_ms + ?, has_active_time = 1,
  turn_active_base_ms = turn_active_base_ms + CASE WHEN ? < turn_active_fence THEN ? ELSE 0 END
  WHERE id = ?`, activeMs.Int64, fence, activeMs.Int64, sessionID); err != nil {
		return fmt.Errorf("credit session active time: %w", err)
	}
	return nil
}

func Renew(ctx context.Context, db *sql.DB, responseID, ownerInstanceID string, fencingToken int64, extension, grace time.Duration, sample *Checkpoint) (time.Time, *Checkpoint, error) {
	var incoming Checkpoint
	if sample != nil {
		incoming = *sample
	}
	var expires, seq int64
	var ms sql.NullInt64
	err := db.QueryRowContext(ctx, `UPDATE serve_response_lifecycle
		SET lease_expires_at = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) + ?,
		    updated_at = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER),
		    active_ms = CASE WHEN active_ms IS NOT NULL AND ? > active_seq THEN ? ELSE active_ms END,
		    active_seq = CASE WHEN active_ms IS NOT NULL AND ? > active_seq THEN ? ELSE active_seq END
		WHERE response_id = ? AND state = 'running' AND owner_instance_id = ? AND fencing_token = ?
		  AND lease_expires_at + ? > CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
		RETURNING lease_expires_at, active_ms, active_seq`, extension.Milliseconds(),
		incoming.ActiveSeq, incoming.ActiveMs, incoming.ActiveSeq, incoming.ActiveSeq,
		responseID, ownerInstanceID, fencingToken, grace.Milliseconds()).Scan(&expires, &ms, &seq)
	if err != nil {
		return time.Time{}, nil, err
	}
	var active *Checkpoint
	if ms.Valid {
		active = &Checkpoint{ActiveMs: ms.Int64, ActiveSeq: seq}
	}
	return time.UnixMilli(expires).UTC(), active, nil
}

func Expired(ctx context.Context, db *sql.DB, grace time.Duration, limit int) ([]string, int64, error) {
	var databaseNow int64
	if err := db.QueryRowContext(ctx, `SELECT CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)`).Scan(&databaseNow); err != nil {
		return nil, 0, fmt.Errorf("read database time for orphan recovery: %w", err)
	}
	cutoff := databaseNow - grace.Milliseconds()
	rows, err := db.QueryContext(ctx, `SELECT response_id FROM serve_response_lifecycle
		WHERE state = 'running' AND lease_expires_at < ? ORDER BY lease_expires_at LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list expired response runs: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return ids, databaseNow, nil
}

func ClaimExpired(ctx context.Context, tx *sql.Tx, id string, cutoff, now int64) (sessionID string, epoch, startedRev, finalRev, fence int64, ms sql.NullInt64, err error) {
	err = tx.QueryRowContext(ctx, `UPDATE serve_response_lifecycle SET state = 'orphaned', ended_at = ?,
    updated_at = ?, interaction_required_count = 0, interaction_required_kinds = '', interaction_required_since = NULL
    WHERE response_id = ? AND state = 'running' AND lease_expires_at < ?
    RETURNING session_id, run_epoch, started_rev, final_rev, fencing_token, active_ms`, now, now, id, cutoff).
		Scan(&sessionID, &epoch, &startedRev, &finalRev, &fence, &ms)
	return
}

func Prune(ctx context.Context, db *sql.DB, databaseNow int64) {
	retentionCutoff := databaseNow - (30 * 24 * time.Hour).Milliseconds()
	_, _ = db.ExecContext(ctx, `DELETE FROM serve_response_lifecycle WHERE response_id IN (
		SELECT l.response_id FROM serve_response_lifecycle l
		LEFT JOIN session_attention a ON a.session_id = l.session_id
		WHERE l.state <> 'running' AND l.ended_at < ?
		  AND (l.attention_seq = 0 OR a.seen_through_seq >= l.attention_seq)
		LIMIT 1000)`, retentionCutoff)
}

// Validate checks exact live ownership. An empty sessionID leaves the session unconstrained.
func Validate(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, responseID, ownerInstanceID string, fencingToken int64, sessionID string) error {
	var valid int
	return db.QueryRowContext(ctx, `SELECT 1 FROM serve_response_lifecycle
		WHERE response_id = ? AND state = 'running' AND owner_instance_id = ? AND fencing_token = ?
		  AND (? = '' OR session_id = ?)
		  AND lease_expires_at > CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)`,
		responseID, ownerInstanceID, fencingToken, sessionID, sessionID).Scan(&valid)
}

func CheckpointOutput(ctx context.Context, db *sql.DB, id, owner string, fence, rev int64, count int) error {
	result, err := db.ExecContext(ctx, `UPDATE serve_response_lifecycle
		SET final_rev = MAX(final_rev, ?), durable_output_count = MAX(durable_output_count, ?), updated_at = ?
		WHERE response_id = ? AND state = 'running' AND owner_instance_id = ? AND fencing_token = ?
		  AND lease_expires_at > CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)`,
		rev, count, time.Now().UnixMilli(), id, owner, fence)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func MarkOrphanAttention(ctx context.Context, tx *sql.Tx, sessionID, id string, seq, runEpoch, startedRev, finalRev, now int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_attention(session_id, latest_attention_seq, response_id,
			run_epoch, outcome, started_rev, final_rev, terminal_at, updated_at)
			VALUES (?, ?, ?, ?, 'orphaned', ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET latest_attention_seq=excluded.latest_attention_seq,
			response_id=excluded.response_id, run_epoch=excluded.run_epoch, outcome='orphaned',
			started_rev=excluded.started_rev, final_rev=excluded.final_rev, terminal_at=excluded.terminal_at,
			updated_at=excluded.updated_at WHERE excluded.latest_attention_seq > session_attention.latest_attention_seq`,
		sessionID, seq, id, runEpoch, startedRev, finalRev, now, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE serve_response_lifecycle SET attention_seq = ? WHERE response_id = ?`, seq, id); err != nil {
		return err
	}
	return nil
}

// ForeignOwner reports a live running lease on the session held by an
// owner other than ownerID. The grace term matches RenewResponseRunLease, so an
// abandoned lease stops blocking exactly when a sweeper would orphan it.
func ForeignOwner(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, sessionID, ownerID string, orphanGrace time.Duration) (string, error) {
	var owner string
	err := q.QueryRowContext(ctx, `SELECT owner_instance_id FROM serve_response_lifecycle
		WHERE session_id = ? AND state = 'running' AND owner_instance_id <> ?
		  AND lease_expires_at + ? > CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
		LIMIT 1`, sessionID, ownerID, orphanGrace.Milliseconds()).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read session turn owner: %w", err)
	}
	return owner, nil
}

// NextFence allocates a unique row identity within the database transaction.
func NextFence(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key, value) VALUES ('serve_response_fencing_token', '0')
		ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`); err != nil {
		return 0, err
	}
	var token int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM metadata WHERE key = 'serve_response_fencing_token'`).Scan(&token); err != nil {
		return 0, err
	}
	// The first insert starts at zero; allocate one rather than exposing zero as a token.
	if token == 0 {
		token = 1
		if _, err := tx.ExecContext(ctx, `UPDATE metadata SET value = '1' WHERE key = 'serve_response_fencing_token'`); err != nil {
			return 0, err
		}
	}
	return token, nil
}
