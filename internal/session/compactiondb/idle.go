package compactiondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/activetimedb"
	"github.com/term-llm/term-llm/internal/session/searchindex"
)

// IdleAnchor identifies a successful, settled transcript tip. Both
// timestamps are durable; session touches and metadata edits aren't activity.
type IdleAnchor struct {
	RowID      int64
	ResponseID string
	ActivityAt time.Time
}

// ErrIdleIneligible means an owned, unchanged tip no longer qualifies for an
// idle cut. No rows were written; the admitted send may continue normally.
var ErrIdleIneligible = errors.New("idle context tip no longer eligible")

// Separate optional eligibility from proof of the transcript tip. Losing the
// former can permit a normal send; losing the latter cannot.
const idleContextAnchorSQL = `SELECT m.id, m.response_id, m.created_at, a.terminal_at, COALESCE((
	s.origin = 'web' AND s.mode = 'chat' AND NOT s.archived
	AND COALESCE(s.parent_id, '') = '' AND COALESCE(s.share, '') = ''
	AND NOT EXISTS (SELECT 1 FROM session_branches b WHERE b.child_session_id = s.id)
	AND COALESCE(NULLIF(json_extract(s.goal, '$.status'), ''),
		CASE WHEN COALESCE(json_extract(s.goal, '$.objective'), '') <> '' THEN 'active' ELSE '' END) <> 'active'
	AND NOT EXISTS (SELECT 1 FROM session_pending_steering p WHERE p.session_id = s.id)
	AND NOT EXISTS (SELECT 1 FROM notification_turns n WHERE n.session_id = s.id AND n.state IN ('waiting_client','waiting_join'))
	AND NOT EXISTS (SELECT 1 FROM notification_pending_calls p WHERE p.response_id = a.response_id)
	AND NOT EXISTS (SELECT 1 FROM notification_awaited_agents p WHERE p.response_id = a.response_id)
	AND NOT EXISTS (SELECT 1 FROM session_agent_runs c WHERE c.parent_session_id = s.id AND (
		c.run_status IN ('queued','running','awaiting_approval') OR (c.notify_origin <> '' AND c.notified_at IS NULL
		AND c.collected_at IS NULL AND c.wake_suppressed = 0 AND c.stop_reason <> 'parent_stopped')))), FALSE)
	FROM sessions s JOIN session_attention a ON a.session_id = s.id
	JOIN messages m ON m.id = (SELECT id FROM messages WHERE session_id = s.id ORDER BY sequence DESC LIMIT 1)
	WHERE s.id = ? AND s.transcript_rev = ? AND a.final_rev = s.transcript_rev
	AND a.outcome = 'completed' AND m.role = 'assistant' AND NOT COALESCE(m.compaction_tail, FALSE)
	AND m.response_id = a.response_id
	AND EXISTS (SELECT 1 FROM json_each(m.parts) p WHERE p.value ->> 'Type' = 'text'
		AND trim(p.value ->> 'Text', char(9,10,11,12,13,32)) NOT IN ('', ?))
	AND NOT EXISTS (SELECT 1 FROM json_each(m.parts) p WHERE p.value ->> 'Type' IN ('tool_call','discovery_call'))
	AND NOT EXISTS (SELECT 1 FROM serve_response_lifecycle l WHERE l.session_id = s.id
		AND l.response_id <> ? AND (l.state = 'running' OR (l.response_id <> a.response_id AND l.ended_at >= a.terminal_at)))`

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadIdleAnchor returns the eligible completed response at the expected revision.
func ReadIdleAnchor(ctx context.Context, q rowQuerier, sessionID, currentRunID string, rev int64) (IdleAnchor, error) {
	anchor, eligible, err := readIdleAnchor(ctx, q, sessionID, currentRunID, rev)
	if !eligible {
		return IdleAnchor{}, err
	}
	return anchor, err
}

func readIdleAnchor(ctx context.Context, q rowQuerier, sessionID, currentRunID string, rev int64) (IdleAnchor, bool, error) {
	var anchor IdleAnchor
	var terminal sql.NullInt64
	var eligible bool
	err := q.QueryRowContext(ctx, idleContextAnchorSQL, sessionID, rev, engine.CompactionAckText, currentRunID).
		Scan(&anchor.RowID, &anchor.ResponseID, &anchor.ActivityAt, &terminal, &eligible)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!terminal.Valid || terminal.Int64 <= 0)) {
		return IdleAnchor{}, false, nil
	}
	if err != nil {
		return IdleAnchor{}, false, fmt.Errorf("read idle context anchor: %w", err)
	}
	if ended := time.UnixMilli(terminal.Int64).UTC(); ended.After(anchor.ActivityAt) {
		anchor.ActivityAt = ended
	}
	return anchor, eligible, nil
}

// IdleExcerpt selects only the latest active-side exchanges; an earlier cut's
// archived text must not be resurrected by a later retention policy.
func IdleExcerpt(columns string) string {
	return `WITH eligible AS (SELECT id, COALESCE(compaction_seq, -1) AS start FROM sessions WHERE id = ?),
	prompts AS (SELECT p.id, p.session_id, p.sequence FROM messages p
		WHERE p.session_id = (SELECT id FROM eligible) AND p.sequence >= (SELECT start FROM eligible) AND p.role = 'user' AND ` + searchindex.VisibleSQL("p", true, true) + `
		AND NOT EXISTS (SELECT 1 FROM json_each(p.parts) part WHERE part.value ->> 'Type' IN
			('goal_steering','stall_guard_nudge','job_notification','path_note'))
		ORDER BY p.sequence DESC LIMIT ?),
	bounds AS (SELECT *, lag(sequence, 1, 9223372036854775807) OVER (ORDER BY sequence DESC) AS stop FROM prompts)
	SELECT ` + columns + ` FROM messages WHERE id IN (
		SELECT id FROM prompts UNION ALL
		SELECT (SELECT m.id FROM messages m WHERE m.session_id = b.session_id
			AND m.sequence > b.sequence AND m.sequence < b.stop AND m.role = 'assistant'
			AND NOT COALESCE(m.compaction_tail, FALSE)
			AND EXISTS (SELECT 1 FROM json_each(m.parts) part WHERE part.value ->> 'Type' = 'text'
				AND trim(part.value ->> 'Text', char(9,10,11,12,13,32)) NOT IN ('', ?))
			ORDER BY m.sequence DESC LIMIT 1) FROM bounds b) ORDER BY sequence DESC`
}

// CheckIdleAppend checks the lease and tip before the locked writer can
// distinguish an optional eligibility loss from a stale or failed write.
func CheckIdleAppend(ctx context.Context, conn *sql.Conn, sessionID, runID, owner string, token, rev int64, expected IdleAnchor) error {
	if err := activetimedb.Validate(ctx, conn, runID, owner, token, sessionID); err != nil {
		return err
	}
	anchor, eligible, err := readIdleAnchor(ctx, conn, sessionID, runID, rev)
	if err != nil {
		return err
	}
	if anchor.RowID == 0 || anchor.RowID != expected.RowID || anchor.ResponseID != expected.ResponseID || !anchor.ActivityAt.Equal(expected.ActivityAt) {
		return errors.New("idle context tip changed before input commit")
	}
	if !eligible {
		return ErrIdleIneligible
	}
	return nil
}

// AdvanceIdle publishes a new idle boundary on the current writable schema.
func AdvanceIdle(ctx context.Context, conn *sql.Conn, sessionID string, start int, routing string) error {
	if err := Advance(ctx, conn, sessionID, start, routing, true, true); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `UPDATE sessions SET last_total_tokens = 0, last_message_count = 0, last_context_window = 0 WHERE id = ?`, sessionID)
	return err
}

// NextAppendSequence allocates the first sequence on the locked writer.
func NextAppendSequence(ctx context.Context, conn *sql.Conn, sessionID string) (int, error) {
	var next int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), -1) + 1 FROM messages WHERE session_id = ?`, sessionID).Scan(&next); err != nil {
		return 0, fmt.Errorf("get next sequence: %w", err)
	}
	return next, nil
}
