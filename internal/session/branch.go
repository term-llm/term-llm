package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/branchtree"
)

// GetBranchByIdempotencyKey returns an already-materialized child without
// repeating any helper work associated with the original branch request.
func (s *SQLiteStore) GetBranchByIdempotencyKey(ctx context.Context, sourceSessionID, idempotencyKey string) (BranchResult, bool, error) {
	if s == nil || !s.hasSessionBranches {
		return BranchResult{}, false, ErrBranchingUnsupported
	}
	sourceSessionID = strings.TrimSpace(sourceSessionID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if sourceSessionID == "" || idempotencyKey == "" {
		return BranchResult{}, false, nil
	}
	var childID string
	var forkAfterMessageID sql.NullInt64
	var anchorSequence int
	err := s.queryDB().QueryRowContext(ctx, branchtree.LookupBranchSQL, sourceSessionID, idempotencyKey).Scan(&childID, &forkAfterMessageID, &anchorSequence)
	if errors.Is(err, sql.ErrNoRows) {
		return BranchResult{}, false, nil
	}
	if err != nil {
		return BranchResult{}, false, fmt.Errorf("lookup idempotent branch: %w", err)
	}
	child, err := s.Get(ctx, childID)
	if err != nil {
		return BranchResult{}, false, err
	}
	result := BranchResult{Session: child, ForkAfterMessageID: forkAfterMessageID.Int64, Reused: true}
	if anchorSequence >= 0 {
		err := s.queryDB().QueryRowContext(ctx, branchtree.CopiedAnchorSQL, childID, anchorSequence).Scan(&result.AnchorMessageID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BranchResult{}, false, fmt.Errorf("load idempotent branch anchor: %w", err)
		}
	}
	return result, true, nil
}

// IsBranchableMessage reports whether message may be used as a durable branch
// anchor. Provider-context-only rows (system, developer, and events) and
// compaction artifacts are not continuation boundaries.
func IsBranchableMessage(message Message) bool {
	if message.CompactionTail || message.IsHiddenHarnessPrompt() || engine.IsInternalCompactionSummaryText(message.TextContent) {
		return false
	}
	for _, part := range message.Parts {
		if part.Type == core.PartText && engine.IsInternalCompactionSummaryText(part.Text) {
			return false
		}
	}
	switch message.Role {
	case core.RoleUser, core.RoleAssistant, core.RoleTool:
		return true
	default:
		return false
	}
}

// CreateBranch materializes a normal linear child session containing the source
// transcript prefix through opts.AnchorMessageID. The dedicated edge table is
// metadata only; provider state, redo state, plans, goals, and cumulative usage
// are not copied. Tip forks can inherit the parent's context estimate checkpoint.
func (s *SQLiteStore) CreateBranch(ctx context.Context, sourceSessionID string, opts CreateBranchOptions) (BranchResult, error) {
	if s == nil || !s.hasSessionBranches || !s.hasTranscriptRev || !s.hasMessageStreamIdentity || !s.hasMessageClientID {
		return BranchResult{}, ErrBranchingUnsupported
	}
	sourceSessionID = strings.TrimSpace(sourceSessionID)
	if sourceSessionID == "" || opts.AnchorMessageID < 0 {
		return BranchResult{}, ErrNotFound
	}
	opts.IdempotencyKey = strings.TrimSpace(opts.IdempotencyKey)

	var childID string
	var forkAfterMessageID int64
	var copiedAnchorID int64
	var reused bool
	err := retryOnBusy(ctx, 5, func() error {
		conn, err := s.beginImmediate(ctx)
		if err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				rollbackImmediate(conn)
				return
			}
			_ = conn.Close()
		}()

		if opts.IdempotencyKey != "" {
			var replayForkAfterMessageID sql.NullInt64
			var replayAnchorSequence int
			err := conn.QueryRowContext(ctx, branchtree.LookupBranchSQL, sourceSessionID, opts.IdempotencyKey).
				Scan(&childID, &replayForkAfterMessageID, &replayAnchorSequence)
			if err == nil {
				forkAfterMessageID = replayForkAfterMessageID.Int64
				if forkAfterMessageID != opts.AnchorMessageID {
					return ErrBranchIdempotencyConflict
				}
				if replayAnchorSequence >= 0 {
					err := conn.QueryRowContext(ctx, branchtree.CopiedAnchorSQL, childID, replayAnchorSequence).Scan(&copiedAnchorID)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("resolve idempotent branch anchor: %w", err)
					}
				}
				if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
					return fmt.Errorf("commit branch replay: %w", err)
				}
				committed = true
				reused = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lookup idempotent branch: %w", err)
			}
		}

		actual, err := transcriptMutationState(ctx, conn, sourceSessionID)
		if err != nil {
			return err
		}
		if opts.ExpectedState != nil && actual != *opts.ExpectedState {
			return ErrBranchConflict
		}
		if opts.ExpectedRev != nil && actual.Rev != *opts.ExpectedRev {
			return ErrBranchConflict
		}

		anchorSequence := -1
		var nullableAnchor any
		if opts.AnchorMessageID > 0 {
			var anchorCompactionTail bool
			var anchorRole, anchorText string
			if err := conn.QueryRowContext(ctx, branchtree.ResolveAnchorSQL, opts.AnchorMessageID, sourceSessionID).
				Scan(&anchorSequence, &anchorRole, &anchorText, &anchorCompactionTail); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return fmt.Errorf("resolve branch anchor: %w", err)
			}
			anchor := Message{Role: core.Role(anchorRole), TextContent: anchorText, CompactionTail: anchorCompactionTail}
			if !IsBranchableMessage(anchor) {
				return ErrNotFound
			}
			if err := conn.QueryRowContext(ctx, branchtree.TurnEndSQL, anchorSequence, sourceSessionID, anchorSequence, sourceSessionID, anchorSequence).Scan(&anchorSequence); err != nil {
				return fmt.Errorf("resolve branch turn end: %w", err)
			}
			nullableAnchor = opts.AnchorMessageID
		}

		var parentCompactionSeq, parentCompactionCount int
		if err := conn.QueryRowContext(ctx, `SELECT compaction_seq, compaction_count FROM sessions WHERE id = ?`, sourceSessionID).Scan(&parentCompactionSeq, &parentCompactionCount); err != nil {
			return fmt.Errorf("load branch source compaction: %w", err)
		}
		childCompactionSeq, childCompactionCount := -1, 0
		preserveCompactionTail := false
		if parentCompactionSeq >= 0 && anchorSequence >= parentCompactionSeq {
			childCompactionSeq = parentCompactionSeq
			childCompactionCount = parentCompactionCount
			preserveCompactionTail = true
		}

		forkAfterMessageID = opts.AnchorMessageID
		childID = NewID()
		now := time.Now()
		if err := s.insertBranchSession(ctx, conn, sourceSessionID, childID, now, childCompactionSeq, childCompactionCount); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, branchtree.CopyWorkspaceGrantsSQL, childID, sourceSessionID); err != nil {
			return fmt.Errorf("copy branch workspace grants: %w", err)
		}

		if anchorSequence >= 0 {
			copyMessages := branchtree.CopyMessagesSQL(preserveCompactionTail, trimmedMessageTextSQL(""), internalCompactionSummarySQLPrefix)
			if _, err := conn.ExecContext(ctx, copyMessages, childID, sourceSessionID, anchorSequence); err != nil {
				return fmt.Errorf("copy branch messages: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE sessions SET created_by = ? WHERE id = ?`, opts.CreatedBy, childID); err != nil {
			return fmt.Errorf("set branch starter: %w", err)
		}
		pathNoteInserted := false
		if opts.PathNote != nil && strings.TrimSpace(opts.PathNote.Text) != "" {
			provenance := opts.PathNote.Provenance
			provenance.SourceSessionID = sourceSessionID
			provenance.AnchorMessageID = opts.AnchorMessageID
			note := NewPathNoteMessage(childID, opts.PathNote.Text, provenance, -1)
			partsJSON, err := json.Marshal(note.Parts)
			if err != nil {
				return fmt.Errorf("encode branch path note: %w", err)
			}
			var noteSequence int
			if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), -1) + 1 FROM messages WHERE session_id = ?`, childID).Scan(&noteSequence); err != nil {
				return fmt.Errorf("allocate branch path note sequence: %w", err)
			}
			if _, err := conn.ExecContext(ctx, branchtree.InsertPathNoteSQL,
				childID, string(note.Role), string(partsJSON), note.TextContent, note.CreatedAt, noteSequence); err != nil {
				return fmt.Errorf("insert branch path note: %w", err)
			}
			pathNoteInserted = true
		}
		if anchorSequence >= 0 || pathNoteInserted {
			if _, err := conn.ExecContext(ctx, `UPDATE sessions SET transcript_rev = 1 WHERE id = ?`, childID); err != nil {
				return fmt.Errorf("initialize branch transcript revision: %w", err)
			}
		}
		if err := s.finalizeBranchTranscript(ctx, conn, sourceSessionID, childID, anchorSequence, parentCompactionSeq, preserveCompactionTail); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, branchtree.InsertEdgeSQL, childID, sourceSessionID, nullableAnchor, anchorSequence, opts.IdempotencyKey, now); err != nil {
			return fmt.Errorf("insert branch edge: %w", err)
		}
		copiedAnchorID = 0
		if anchorSequence >= 0 {
			err := conn.QueryRowContext(ctx, branchtree.CopiedAnchorSQL, childID, anchorSequence).Scan(&copiedAnchorID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("resolve copied branch anchor: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return fmt.Errorf("commit branch: %w", err)
		}
		committed = true
		return nil
	})
	if err != nil {
		return BranchResult{}, err
	}
	// Keep reads after COMMIT outside retryOnBusy. Retrying the whole transaction
	// after a transient post-commit read failure could materialize another child
	// when the caller did not supply an idempotency key.
	child, err := s.Get(ctx, childID)
	if err != nil {
		return BranchResult{}, err
	}
	return BranchResult{Session: child, ForkAfterMessageID: forkAfterMessageID, AnchorMessageID: copiedAnchorID, Reused: reused}, nil
}

func (s *SQLiteStore) insertBranchSession(ctx context.Context, q sqliteExecer, sourceSessionID, childID string, now time.Time, childCompactionSeq, childCompactionCount int) error {
	insertSession := branchtree.InsertSessionSQL
	if s.hasProjectID {
		insertSession = branchtree.InsertProjectSessionSQL
	}
	inserted, err := q.ExecContext(ctx, insertSession, childID, now, now, childCompactionSeq, childCompactionCount, sourceSessionID)
	if err == nil && s.hasModelPolicy {
		_, err = q.ExecContext(ctx, `UPDATE sessions SET model_policy = (SELECT model_policy FROM sessions WHERE id = ?) WHERE id = ?`, sourceSessionID, childID)
	}

	if err != nil {
		return fmt.Errorf("insert branch session: %w", err)
	}
	if rows, _ := inserted.RowsAffected(); rows != 1 {
		return ErrNotFound
	}
	return nil
}

// MessagesAfterBranchAnchor returns the visible conversation suffix omitted by
// CreateBranch for the given source anchor. Anchor zero selects the full transcript.
func MessagesAfterBranchAnchor(messages []Message, anchorMessageID int64) ([]core.Message, error) {
	anchorSequence := -1
	if anchorMessageID > 0 {
		i := slices.IndexFunc(messages, func(m Message) bool { return m.ID == anchorMessageID })
		if i < 0 {
			return nil, ErrNotFound
		}
		anchorSequence = branchtree.TurnEnd(messages[i].Sequence, func(yield func(int, bool) bool) {
			for j := 0; j < len(messages) && yield(messages[j].Sequence, messages[j].Role == core.RoleTool); j++ {
			}
		})
	}
	out := make([]core.Message, 0, len(messages))
	for i := range messages {
		message := &messages[i]
		if message.Sequence <= anchorSequence || message.CompactionTail || message.IsHiddenHarnessPrompt() || message.isInternalCompactionSummary() {
			continue
		}
		switch message.Role {
		case core.RoleUser, core.RoleAssistant, core.RoleTool:
			out = append(out, message.ToLLMMessage())
		case core.RoleDeveloper:
			provenance, ok := message.PathNoteProvenance()
			if !ok {
				continue
			}
			// Preserve only the trusted persistence marker long enough for the
			// isolated path-note helper to distinguish inherited notes from arbitrary
			// developer instructions. Send display text rather than the provider-facing
			// wrapper so nested branches do not repeatedly summarize the safety preamble.
			provenanceCopy := *provenance
			provenanceCopy.ReadFiles = append([]string(nil), provenance.ReadFiles...)
			provenanceCopy.ModifiedFiles = append([]string(nil), provenance.ModifiedFiles...)
			out = append(out, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{
				{Type: core.PartPathNote, PathNote: &provenanceCopy},
				{Type: core.PartText, Text: message.PathNoteDisplayText()},
			}})
		}
	}
	return out, nil
}

// GetBranchTree returns all surviving sessions connected to sessionID. Parent
// IDs intentionally are not foreign keys, so a deleted parent simply makes its
// surviving child the root of a smaller tree.
func (s *SQLiteStore) GetBranchTree(ctx context.Context, sessionID string) (BranchTree, error) {
	if s == nil || !s.hasSessionBranches {
		return BranchTree{}, ErrBranchingUnsupported
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return BranchTree{}, ErrNotFound
	}
	rows, err := s.queryDB().QueryContext(ctx, branchtree.ConnectedTreeSQL, sessionID)
	if err != nil {
		return BranchTree{}, fmt.Errorf("query branch tree: %w", err)
	}
	defer rows.Close()

	byID := make(map[string]BranchTreeNode)
	for rows.Next() {
		var node BranchTreeNode
		if err := rows.Scan(&node.SessionID, &node.SessionNumber, &node.ParentSessionID,
			&node.ForkAfterMessageID, &node.ForkAfterSequence, &node.CopiedAnchorMessageID, &node.Title,
			&node.AnchorRole, &node.AnchorPreview, &node.CreatedAt); err != nil {
			return BranchTree{}, fmt.Errorf("scan branch tree: %w", err)
		}
		node.AnchorPreview = TruncateSummary(node.AnchorPreview)
		byID[node.SessionID] = node
	}
	if err := rows.Err(); err != nil {
		return BranchTree{}, err
	}
	if _, ok := byID[sessionID]; !ok {
		return BranchTree{}, ErrNotFound
	}

	return branchtree.Order(sessionID, byID), nil
}
