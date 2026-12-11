package branchtree

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// QueryExecer is the subset of *sql.Conn needed to inspect and copy branch rows
// inside CreateBranch's transaction.
type QueryExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// InheritProviderState carries fork-safe native provider session state into a
// tip-forked child so providers with native session forking (agy-bin safe mode
// and claude-bin) can branch from the parent session instead of replaying the
// full transcript. Earlier forks and opaque/non-forkable states are skipped.
func InheritProviderState(ctx context.Context, q QueryExecer, sourceID, childID string, anchorSequence int, hasCompactionTail bool) error {
	isTip, err := isTipAnchor(ctx, q, sourceID, childID, anchorSequence, hasCompactionTail)
	if err != nil || !isTip {
		return err
	}
	type row struct {
		key   string
		state []byte
	}
	rows, err := q.QueryContext(ctx, `SELECT provider_key, state FROM session_provider_state WHERE session_id = ?`, sourceID)
	if err != nil {
		return fmt.Errorf("query source provider state for branch: %w", err)
	}
	var candidates []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.key, &r.state); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan source provider state for branch: %w", err)
		}
		if forked, ok := ForkableTipProviderState(sourceID, r.state); ok {
			candidates = append(candidates, row{key: r.key, state: forked})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate source provider state for branch: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close source provider state for branch: %w", err)
	}
	for _, r := range candidates {
		if _, err := q.ExecContext(ctx, `
			INSERT INTO session_provider_state (session_id, provider_key, state, updated_at)
			VALUES (?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(session_id, provider_key) DO UPDATE SET
				state = excluded.state,
				updated_at = CURRENT_TIMESTAMP
		`, childID, r.key, r.state); err != nil {
			return fmt.Errorf("copy branch provider state: %w", err)
		}
	}
	return nil
}

func isTipAnchor(ctx context.Context, q QueryExecer, sourceID, childID string, anchorSequence int, hasCompactionTail bool) (bool, error) {
	nonTail := ""
	if hasCompactionTail {
		nonTail = " AND COALESCE(compaction_tail, FALSE) = FALSE"
	}
	var hasTrailing bool
	if err := q.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM messages
			WHERE session_id = ? AND sequence > ?
			  AND role IN ('user', 'assistant', 'tool')`+nonTail+`
		)
	`, sourceID, anchorSequence).Scan(&hasTrailing); err != nil {
		return false, fmt.Errorf("check trailing branch messages: %w", err)
	}
	if hasTrailing {
		return false, nil
	}
	var hasAssistant bool
	if err := q.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM messages m
			JOIN sessions child ON child.id = m.session_id
			WHERE m.session_id = ? AND m.role = 'assistant'
			  AND (child.compaction_seq < 0 OR m.sequence >= child.compaction_seq)
		)
	`, childID).Scan(&hasAssistant); err != nil {
		return false, fmt.Errorf("check child branch assistant messages: %w", err)
	}
	return hasAssistant, nil
}

// ForkableTipProviderState inspects a persisted provider state JSON blob and
// returns the child-ready fork state only for providers with explicit ownership
// and transcript-digest verification (agy-bin safe mode and claude-bin).
func ForkableTipProviderState(sourceID string, raw []byte) ([]byte, bool) {
	if len(raw) == 0 || strings.TrimSpace(sourceID) == "" {
		return nil, false
	}
	var agy struct {
		Format       string `json:"format"`
		SessionID    string `json:"sessionID"`
		SessionDir   string `json:"sessionDir"`
		TranscriptID string `json:"transcriptID"`
		MessagesSent int    `json:"messagesSent"`
		InFlight     bool   `json:"inFlight"`
		Owner        string `json:"owner"`
	}
	if json.Unmarshal(raw, &agy) == nil &&
		agy.Format == "acp" &&
		agy.SessionID != "" &&
		agy.SessionDir != "" &&
		agy.TranscriptID != "" &&
		agy.MessagesSent > 0 &&
		!agy.InFlight &&
		agy.Owner == sourceID {
		return append([]byte(nil), raw...), true
	}

	var claude struct {
		SessionID        string `json:"session_id"`
		Owner            string `json:"owner"`
		ForkSession      bool   `json:"fork_session"`
		InFlight         bool   `json:"in_flight"`
		MessagesSent     int    `json:"messages_sent"`
		TranscriptDigest string `json:"transcript_digest"`
	}
	if json.Unmarshal(raw, &claude) == nil &&
		strings.TrimSpace(claude.SessionID) != "" &&
		claude.MessagesSent > 0 &&
		strings.TrimSpace(claude.TranscriptDigest) != "" &&
		claude.Owner == sourceID &&
		!claude.ForkSession &&
		!claude.InFlight {
		var fields map[string]any
		if json.Unmarshal(raw, &fields) != nil {
			return nil, false
		}
		fields["fork_session"] = true
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, false
		}
		return encoded, true
	}
	return nil, false
}

// RowQuerier is the minimal query interface for checking branch tip state.
type RowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// IsBranchParentAtForkTip reports whether childSessionID's parent session still
// exists and has no non-compaction-tail conversational messages after the
// child's fork_after_sequence. Because serve persists new user messages before
// starting a turn, this detects parent turns that are already in progress as
// well as completed post-fork turns across processes.
func IsBranchParentAtForkTip(ctx context.Context, q RowQuerier, childSessionID string, hasCompactionTail bool) (bool, error) {
	nonTail := ""
	if hasCompactionTail {
		nonTail = " AND COALESCE(m.compaction_tail, FALSE) = FALSE"
	}
	var atTip bool
	err := q.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM session_branches b
			JOIN sessions parent ON parent.id = b.parent_session_id
			WHERE b.child_session_id = ?
			  AND NOT EXISTS (
				  SELECT 1 FROM messages m
				  WHERE m.session_id = b.parent_session_id
				    AND m.sequence > b.fork_after_sequence
				    AND m.role IN ('user', 'assistant', 'tool')`+nonTail+`
			  )
		)
	`, childSessionID).Scan(&atTip)
	if err != nil {
		return false, fmt.Errorf("check branch parent fork tip: %w", err)
	}
	return atTip, nil
}

// TipForkValidationDeps supplies store/runtime callbacks for validating an
// inherited pending fork state before importing it into a child provider.
type TipForkValidationDeps struct {
	SessionRunActive  func(sessionID string) bool
	ParentAtForkTip   func(ctx context.Context, childSessionID string) (bool, error)
	LoadProviderState func(ctx context.Context, sessionID, providerKey string) ([]byte, error)
}

// ValidateInheritedForkProviderState verifies that a pending tip-fork provider
// state (such as claude-bin's fork_session handoff) still matches its parent's
// persisted provider state and that the parent has neither started a new turn
// nor advanced past the branch point.
//
// Returns (valid, purge, err). When err != nil (a transient store failure),
// valid and purge are both false so the caller fails closed without destroying
// valid persisted state.
func ValidateInheritedForkProviderState(ctx context.Context, deps TipForkValidationDeps, sessionID, providerKey string, state []byte) (valid bool, purge bool, err error) {
	var child struct {
		SessionID        string `json:"session_id"`
		Owner            string `json:"owner"`
		ForkSession      bool   `json:"fork_session"`
		InFlight         bool   `json:"in_flight"`
		MessagesSent     int    `json:"messages_sent"`
		TranscriptDigest string `json:"transcript_digest"`
	}
	if json.Unmarshal(state, &child) != nil {
		return true, false, nil
	}
	if !child.ForkSession || child.Owner == "" || child.Owner == sessionID {
		return true, false, nil
	}
	if child.InFlight || child.SessionID == "" || child.MessagesSent <= 0 || child.TranscriptDigest == "" {
		return false, true, nil
	}
	if deps.SessionRunActive != nil && deps.SessionRunActive(child.Owner) {
		return false, true, nil
	}
	if deps.ParentAtForkTip != nil {
		atTip, err := deps.ParentAtForkTip(ctx, sessionID)
		if err != nil {
			return false, false, err
		}
		if !atTip {
			return false, true, nil
		}
	}
	if deps.LoadProviderState == nil {
		return false, false, nil
	}
	parentRaw, err := deps.LoadProviderState(ctx, child.Owner, providerKey)
	if err != nil {
		return false, false, err
	}
	if len(parentRaw) == 0 {
		return false, true, nil
	}
	var parent struct {
		SessionID        string `json:"session_id"`
		ForkSession      bool   `json:"fork_session"`
		InFlight         bool   `json:"in_flight"`
		MessagesSent     int    `json:"messages_sent"`
		TranscriptDigest string `json:"transcript_digest"`
	}
	if json.Unmarshal(parentRaw, &parent) != nil {
		return false, true, nil
	}
	matches := !parent.ForkSession &&
		!parent.InFlight &&
		parent.SessionID == child.SessionID &&
		parent.MessagesSent == child.MessagesSent &&
		parent.TranscriptDigest == child.TranscriptDigest
	return matches, !matches, nil
}

// InheritTipState runs both tip-fork inheritances (fork-safe provider state and
// approximate context estimate checkpoint) inside CreateBranch's transaction.
// Provider-state inheritance is best-effort and logged on failure.
func InheritTipState(ctx context.Context, q QueryExecer, sourceID, childID string, anchorSequence, parentCompactionSeq int, preserveCompactionTail, hasCompactionTail bool, estimateColumns []string, warn func(error)) error {
	if anchorSequence < 0 {
		return nil
	}
	if parentCompactionSeq < 0 || preserveCompactionTail {
		if err := InheritProviderState(ctx, q, sourceID, childID, anchorSequence, hasCompactionTail); err != nil && warn != nil {
			warn(err)
		}
	}
	if len(estimateColumns) == 0 {
		return nil
	}
	nonTail := ""
	if hasCompactionTail {
		nonTail = " AND COALESCE(compaction_tail, FALSE) = FALSE"
	}
	if _, err := q.ExecContext(ctx, InheritContextEstimateSQL(estimateColumns, nonTail), childID, sourceID, anchorSequence); err != nil {
		return fmt.Errorf("inherit branch context estimate: %w", err)
	}
	return nil
}
