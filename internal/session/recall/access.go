package recall

import (
	"context"
	"database/sql"
	"errors"

	"github.com/term-llm/term-llm/internal/session/searchindex"
)

// Read-only equivalent of the store's active-context boundary check. A stale
// boundary must not advertise recovery or be repaired by this reader.
const boundarySQL = `CASE WHEN (s.compaction_seq > 0 OR (s.compaction_seq = 0 AND s.compaction_count > 0))
 AND EXISTS (SELECT 1 FROM messages WHERE session_id=s.id AND sequence >= s.compaction_seq)
 THEN s.compaction_seq ELSE -1 END`

// Both ends must belong to the same opted-in agent on a personal store.
// Attribution can veto history, never authorize it. Jobs also persist as
// tui/ask, so CLI ask can request history but ask rows are not sources.
const personalSession = `s.parent_id IS NULL AND s.archived = FALSE AND s.share IS NULL AND s.agent = ?
 AND s.origin IN ('web','tui') AND s.created_by = '' AND NOT EXISTS (SELECT 1 FROM authors)`
const personalChat = personalSession + ` AND s.mode = 'chat'`
const requester = personalSession + ` AND (s.mode = 'chat' OR (s.mode = 'ask' AND s.origin = 'tui'))`

// Probe checks the destination independently of every source lookup.
func Probe(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, a Access) (Capabilities, error) {
	var c Capabilities
	if a.SessionID == "" {
		return c, nil
	}
	// Do not touch the author directory for current-only agents or legacy stores.
	historySQL := "FALSE"
	args := []any{a.SessionID}
	if a.HistoryAgent != "" {
		historySQL = `COALESCE((` + requester + `), FALSE)`
		args = []any{a.HistoryAgent, a.SessionID}
	}
	var boundary int
	err := db.QueryRowContext(ctx, `SELECT `+boundarySQL+`, `+historySQL+` FROM sessions s WHERE s.id=? AND s.origin <> 'telegram'`, args...).Scan(&boundary, &c.History)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return Capabilities{}, err
	}
	c.Current = boundary >= 0
	return c, nil
}

// sessionFilter applies identically to discovery, cursors and direct reads.
func sessionFilter(a Access, caps Capabilities, history bool, id string) (string, []any) {
	if !history && caps.Current && (id == "" || id == a.SessionID) {
		return `s.id = ?`, []any{a.SessionID}
	}
	if !history || !caps.History || a.HistoryAgent == "" {
		return `0`, nil
	}
	filter := personalChat + ` AND s.id <> ?`
	args := []any{a.HistoryAgent, a.SessionID}
	if id != "" {
		filter += ` AND s.id = ?`
		args = append(args, id)
	}
	return filter, args
}

func target(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, history bool, id string) (int, bool, error) {
	if history && id == "" {
		return -1, false, nil
	}
	filter, args := sessionFilter(a, caps, history, id)
	var seq int
	err := tx.QueryRowContext(ctx, `SELECT `+boundarySQL+` FROM sessions s WHERE `+filter, args...).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, false, nil
	}
	return seq, err == nil, err
}

func visibleSQL() string { return searchindex.VisibleSQL("m", true, true) }
