package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	readScanRows    = 256
	readSourceBytes = 4 << 20
	readRowBytes    = 1 << 20
)

type readSource struct {
	tx       *sql.Tx
	id       string
	req      readRequest
	boundary int
}

// Fetch only a bounded number of candidates from the session's sequence index.
// Gate payloads before copying them from SQLite, including for outcome lookups.
const readIndex = ` FROM messages m INDEXED BY idx_messages_session_sequence `
const readBounded = `length(CAST(m.parts AS BLOB)) <= ?`
const readNotTail = `COALESCE(m.compaction_tail, FALSE) = FALSE`

func (s readSource) columns() string {
	eligible := "TRUE"
	if s.req.View != readTools {
		eligible = visibleSQL()
	}
	return `SELECT m.id, m.sequence, m.role, m.created_at, CASE WHEN ` + readBounded + ` THEN m.parts END,
		COALESCE(m.client_message_id, ''), CASE WHEN length(CAST(m.text_content AS BLOB)) <= ? THEN ` + eligible + ` ELSE TRUE END`
}

func (s readSource) predicate() string {
	switch s.req.View {
	case readTools:
		return `m.role = 'assistant' AND ` + readNotTail
	case readPrompts:
		return `m.role = 'user' AND ` + readNotTail
	default:
		return `m.role IN ('user', 'assistant') AND ` + readNotTail
	}
}

type readRow struct {
	row
	eligible bool
	oversize bool
}

func readLoad(scanner interface{ Scan(...any) error }) (readRow, error) {
	var m readRow
	var parts sql.NullString
	err := scanner.Scan(&m.ID, &m.Sequence, &m.Role, &m.Time, &parts, &m.ClientID, &m.eligible)
	m.Parts, m.oversize = parts.String, !parts.Valid
	return m, err
}

func (s readSource) textEntry(m row) (readEntry, bool) {
	text, redacted := m.project()
	if text == "" {
		return readEntry{}, false
	}
	item := readItem{
		Ref: makeRef(s.req.SessionID, m, text, 0), Time: stamp(m.Time), Redacted: redacted,
		BeforeCompaction: s.req.SessionID == "" && m.Sequence < s.boundary,
	}
	if s.req.View == readPrompts {
		chars := utf8.RuneCountInString(text)
		item.Chars = &chars
		item.Preview = clip(text, 140)
		item.Clipped = len(item.Preview) < len(text)
	} else {
		item.Role, item.Text = m.Role, text
	}
	return readEntry{key: readKey{Sequence: m.Sequence, ID: m.ID}, item: item, digest: digest(text)}, true
}

func (s readSource) entries(m readRow) []readEntry {
	if !m.eligible || m.oversize {
		return nil
	}
	if s.req.View != readTools {
		if e, ok := s.textEntry(m.row); ok {
			return []readEntry{e}
		}
		return nil
	}
	var es []readEntry
	for _, r := range m.receipts() {
		if r.Status != "unknown" {
			continue
		}
		es = append(es, readEntry{
			key:    readKey{Sequence: m.Sequence, ID: m.ID, Part: r.Part},
			item:   readItem{Tool: r.Tool, Status: r.Status, Time: stamp(m.Time), BeforeCompaction: m.Sequence < s.boundary},
			digest: digest(r.Tool + "\x00" + r.CallID), callID: r.CallID,
		})
	}
	return es
}

func (s readSource) anchor(ctx context.Context) ([]readEntry, int, bool, error) {
	r := s.req
	id := r.ref.ID
	if r.cursor {
		id = r.Key.ID
	}
	query := s.columns() + ` FROM messages m WHERE m.id = ? AND m.session_id = ? AND ` + s.predicate()
	m, err := readLoad(s.tx.QueryRowContext(ctx, query, readRowBytes, readRowBytes, id, s.id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("load recall anchor: %w", err)
	}
	es := s.entries(m)
	for i, e := range es {
		if r.cursor {
			if e.key == r.Key && e.digest == r.Digest && e.validOffset(r.Offset) {
				return es, i, true, nil
			}
		} else if r.ref.matches(m.row, e.item.Text) && e.validOffset(r.ref.Offset) {
			return es, i, true, nil
		}
	}
	return nil, 0, false, nil
}

func (s readSource) scanRows(ctx context.Context, key *readKey, backward bool) (*sql.Rows, error) {
	args := []any{readRowBytes, readRowBytes, s.id}
	query := s.columns() + readIndex + `WHERE m.session_id = ? AND ` + s.predicate()
	order, op := ` ORDER BY m.sequence, m.id`, `>`
	if backward {
		order, op = ` ORDER BY m.sequence DESC, m.id DESC`, `<`
	}
	if key != nil {
		query += ` AND (m.sequence, m.id) ` + op + ` (?, ?)`
		args = append(args, key.Sequence, key.ID)
	}
	return s.tx.QueryContext(ctx, query+order+` LIMIT ?`, append(args, readScanRows+1)...)
}

func (s readSource) scan(ctx context.Context, key *readKey, backward bool, limit int) ([]readEntry, bool, error) {
	if limit == 0 {
		return nil, false, nil
	}
	rows, err := s.scanRows(ctx, key, backward)
	if err != nil {
		return nil, false, fmt.Errorf("seek recall read: %w", err)
	}
	defer rows.Close()
	var es []readEntry
	var bytes int
	for n := 0; len(es) < limit && rows.Next(); n++ {
		m, err := readLoad(rows)
		if err != nil {
			return nil, false, fmt.Errorf("load recall entry: %w", err)
		}
		bytes += len(m.Parts)
		if n == readScanRows || bytes > readSourceBytes || (m.eligible && m.oversize) {
			return es, true, nil
		}
		entries := s.entries(m)
		if backward {
			slices.Reverse(entries)
		}
		es = append(es, entries[:min(len(entries), limit-len(es))]...)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("scan recall read: %w", err)
	}
	return es, false, nil
}

func (s readSource) resolveOutcomes(ctx context.Context, w *readWindow) error {
	remaining := readSourceBytes
	for i := 0; i < len(w.entries); {
		j := i + 1
		for j < len(w.entries) && w.entries[j].key.ID == w.entries[i].key.ID {
			j++
		}
		partial, err := s.outcomes(ctx, w.entries[i:j], &remaining)
		if err != nil {
			return err
		}
		if partial {
			// Don't claim an unresolved call had no recorded outcome when we
			// could not verify the batch within the scan budget.
			w.entries, w.partial = nil, true
			return nil
		}
		i = j
	}
	return nil
}

// A call batch is followed by its tool messages before the next genuine
// conversation item. Compaction can insert a summary and replay rows between
// a call already persisted by streaming and its eventual result.
func (s readSource) outcomes(ctx context.Context, entries []readEntry, remaining *int) (bool, error) {
	const lookahead = 128
	q := `SELECT m.role,
		CASE WHEN m.role = 'tool' AND ` + readBounded + ` THEN m.parts END,
		CASE WHEN m.role <> 'tool' THEN substr(m.text_content, 1, 1024) END,
		COALESCE(m.client_message_id, '')` + readIndex + `
		WHERE m.session_id = ? AND m.sequence > ? AND m.role IN ('tool', 'assistant', 'user') AND ` + readNotTail + `
		ORDER BY m.sequence, m.id LIMIT ?`
	rows, err := s.tx.QueryContext(ctx, q, min(readRowBytes, *remaining), s.id, entries[0].key.Sequence, lookahead+1)
	if err != nil {
		return false, fmt.Errorf("seek recall tool outcomes: %w", err)
	}
	defer rows.Close()
	pending := 0
	for _, e := range entries {
		if e.callID != "" {
			pending++
		}
	}
	for n := 0; pending > 0 && rows.Next(); n++ {
		var m row
		var parts sql.NullString
		if err := rows.Scan(&m.Role, &parts, &m.Text, &m.ClientID); err != nil {
			return false, fmt.Errorf("load recall tool outcome: %w", err)
		}
		if n == lookahead {
			return true, nil
		}
		if m.Role != "tool" {
			if m.synthetic(m.Text.String) {
				continue
			}
			break
		}
		if !parts.Valid || len(parts.String) > *remaining {
			return true, nil
		}
		*remaining -= len(parts.String)
		pending -= readApplyOutcomes(entries, parts.String)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("scan recall tool outcomes: %w", err)
	}
	return false, nil
}

// The result may omit its name (e.g. a client continuation); the receipt's
// safe display name comes from the recorded call, not its output message.
func readApplyOutcomes(entries []readEntry, parts string) int {
	var results []struct {
		Type       core.PartType
		ToolResult *struct {
			ID, Name string
			IsError  bool
		}
	}
	if json.Unmarshal([]byte(parts), &results) != nil {
		return 0
	}
	var resolved int
	for _, p := range results {
		r := p.ToolResult
		if p.Type != core.PartToolResult || r == nil || r.ID == "" || r.Name == Read || r.Name == Search {
			continue
		}
		for i := range entries {
			if entries[i].callID == r.ID && entries[i].item.Status == "unknown" {
				entries[i].item.Status = "completed"
				if r.IsError {
					entries[i].item.Status = "reported_error"
				}
				resolved++
			}
		}
	}
	return resolved
}
