package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/session/searchrank"
	"github.com/term-llm/term-llm/internal/sqlitefts"
)

const (
	searchTimeLimit    = 2 * time.Second
	searchRankLimit    = 512
	searchScanLimit    = 128
	searchRowLimit     = 512 << 10
	searchSourceLimit  = 2 << 20
	searchSnippetLimit = 240
	searchTitleLimit   = 140
	searchRetry        = "Scan incomplete. Retry or search within one known chat."
)

type searchConfig struct {
	history         bool
	id, role, match string
	limit           int
	terms           map[string]uint16
}

func (c searchConfig) listing() bool { return c.history && c.id == "" && c.match == "" }
func (c searchConfig) grouped() bool { return c.history && c.id == "" }

func searchArgs(req Request) (searchConfig, string) {
	c := searchConfig{history: req.Scope == "history", id: req.SessionID, role: req.Role, limit: req.Limit}
	if c.limit == 0 {
		c.limit = 5
	}
	if req.Scope != "" && req.Scope != "current" && !c.history {
		return c, "Choose current or history scope."
	}
	if req.At != "" || req.View != "" || c.limit < 1 || c.limit > 10 {
		return c, "Use search parameters and a limit from 1 to 10."
	}
	if (c.id != "" && !c.history) || (req.Query == "" && (!c.listing() || c.role != "")) {
		return c, "A query is required except when listing other chats; session_id is only for history."
	}
	if c.role != "" && c.role != "user" && c.role != "assistant" {
		return c, "Choose user or assistant for role."
	}
	if req.Query == "" {
		return c, ""
	}
	if len(req.Query) > 512 || !utf8.ValidString(req.Query) {
		return c, "Use valid UTF-8 up to 512 bytes."
	}
	c.terms = make(map[string]uint16)
	var literals []string
	for token := range searchrank.LiteralTokens(req.Query) {
		if _, ok := c.terms[token]; ok {
			continue
		}
		if len(literals) == 12 {
			return c, "Use at most 12 distinct search terms."
		}
		c.terms[token] = 1 << len(literals)
		literals = append(literals, sqlitefts.QuoteString(token))
	}
	if len(literals) == 0 {
		return c, "Use at least one literal search term."
	}
	c.match = strings.Join(literals, " AND ")
	return c, ""
}

type searchCursor struct {
	Snapshot uint64 `json:"s"`
	Position int    `json:"p"` // rank of the last delivered result, not the end of lookahead
	Digest   string `json:"d"`
	Seen     []byte `json:"g,omitempty"` // group bits only for history discovery
}

func search(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, req Request) (json.RawMessage, error) {
	var cur searchCursor
	var snap *searchSnapshot
	if req.Cursor != "" {
		if req.Scope != "" || req.SessionID != "" || req.Query != "" || req.Role != "" || req.At != "" || req.View != "" || req.Limit != 0 {
			return problem("invalid_args", "Send cursor alone."), nil
		}
		if decodeCursor(a, Search, req.Cursor, &cur) {
			snap = searchLoadSnapshot(cur.Snapshot, a)
		}
		if snap == nil || cur.Position < 0 || cur.Position >= len(snap.candidates) || len(cur.Seen) != (snap.groups+7)/8 {
			return searchStale(), nil
		}
	} else {
		if req.Scope == "current" && caps.Current && !caps.History {
			return problem("invalid_args", "Omit scope when only current recall is available."), nil
		}
		if (req.Scope == "" || req.Scope == "current") && !caps.Current && caps.History {
			return problem("invalid_args", "Select history scope."), nil
		}
		c, hint := searchArgs(req)
		if hint != "" {
			return problem("invalid_args", hint), nil
		}
		snap = &searchSnapshot{id: searchSnapshotID.Add(1), config: c, access: a}
		cur.Position = -1
	}
	return searchRun(ctx, tx, caps, snap, cur, req.MaxBytes)
}

func searchStale() json.RawMessage { return problem("stale_cursor", "Repeat the original search.") }

func searchRun(ctx context.Context, tx *sql.Tx, caps Capabilities, snap *searchSnapshot, cur searchCursor, budget int) (json.RawMessage, error) {
	c, a := snap.config, snap.access
	boundary, denial, err := searchAuthorize(ctx, tx, a, caps, c)
	if err != nil || denial != nil {
		return denial, err
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeLimit)
	defer cancel()
	filter, args := sessionFilter(a, caps, c.history, c.id)
	source := searchSource{tx: tx, filter: filter, args: args, config: c, boundary: boundary}
	if cur.Position < 0 {
		if err := searchRank(ctx, source, snap); err != nil {
			if ctx.Err() == nil {
				return nil, fmt.Errorf("rank recall candidates: %w", err)
			}
			return searchRender(snap, cur, nil, true, budget), nil
		}
		cur.Seen = make([]byte, (snap.groups+7)/8)
	}
	if len(snap.candidates) == 0 {
		return searchRender(snap, cur, nil, false, budget), nil
	}
	source.stmt, err = source.prepare(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return searchRender(snap, cur, nil, true, budget), nil
		}
		return nil, fmt.Errorf("prepare recall projection: %w", err)
	}
	defer source.stmt.Close()
	if cur.Position >= 0 {
		anchor, size, err := source.load(ctx, snap.candidates[cur.Position], searchRowLimit)
		if ctx.Err() != nil {
			return searchRender(snap, cur, nil, true, budget), nil
		}
		if err != nil {
			return nil, fmt.Errorf("check recall anchor: %w", err)
		}
		if size > searchRowLimit || anchor.digest == "" || anchor.digest != cur.Digest {
			return searchStale(), nil
		}
	}
	items, partial, err := searchCollect(ctx, source, snap, cur)
	if err != nil {
		return nil, fmt.Errorf("project recall candidates: %w", err)
	}
	return searchRender(snap, cur, items, partial, budget), nil
}

func searchAuthorize(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, c searchConfig) (int, json.RawMessage, error) {
	if c.history && !caps.History {
		return -1, problem("unavailable", "History recall is not available here."), nil
	}
	if !c.history && !caps.Current {
		return -1, problem("not_compacted", "This chat has no live compaction boundary."), nil
	}
	if c.grouped() {
		return -1, nil, nil
	}
	boundary, ok, err := target(ctx, tx, a, caps, c.history, c.id)
	if err != nil {
		return -1, nil, fmt.Errorf("check recall target: %w", err)
	}
	if !ok {
		return -1, problem("unavailable", "This chat is not available for recall."), nil
	}
	return boundary, nil, nil
}

type searchSource struct {
	tx       *sql.Tx
	stmt     *sql.Stmt
	filter   string
	args     []any
	config   searchConfig
	boundary int
}

func searchRank(ctx context.Context, src searchSource, snap *searchSnapshot) error {
	c := snap.config
	query, args := `SELECT 0, 0, `+searchSafeID+` FROM sessions s WHERE `+src.filter+` ORDER BY COALESCE(s.last_message_at, s.last_user_message_at, s.created_at) DESC, s.id DESC`, src.args
	if !c.listing() {
		// Start from the inverted index, then scope to eligible visible rows
		// before the ORDER BY and LIMIT. Only the rank IDs leave SQLite here.
		query = `SELECT m.id, s.rowid, '' FROM messages_fts
CROSS JOIN messages m ON m.id = messages_fts.rowid
CROSS JOIN sessions s ON s.id = m.session_id
WHERE messages_fts MATCH ? AND ` + src.filter + ` AND ` + visibleSQL()
		args = append([]any{c.match}, src.args...)
		if c.role != "" {
			query += ` AND m.role = ?`
			args = append(args, c.role)
		}
		query += ` ORDER BY bm25(messages_fts), m.created_at DESC, m.id DESC`
	}
	rows, err := src.tx.QueryContext(ctx, query+` LIMIT ?`, append(args, searchRankLimit+1)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return searchRankRows(rows, snap)
}

func searchRankRows(rows *sql.Rows, snap *searchSnapshot) error {
	var groups map[int64]int
	if snap.config.grouped() && !snap.config.listing() {
		groups = make(map[int64]int)
	}
	for rows.Next() {
		if len(snap.candidates) == searchRankLimit {
			snap.truncated = true
			break
		}
		var candidate searchCandidate
		var sessionRow int64
		if err := rows.Scan(&candidate.id, &sessionRow, &candidate.listingID); err != nil {
			return err
		}
		if groups != nil {
			group, ok := groups[sessionRow]
			if !ok {
				group = len(groups)
				groups[sessionRow] = group
			}
			candidate.group = group
		}
		snap.candidates = append(snap.candidates, candidate)
	}
	snap.groups = len(groups)
	return rows.Err()
}

// A complete page has either an eligible lookahead result or an exhausted
// snapshot. Hitting an inspection limit without lookahead is not a miss.
func searchCollect(ctx context.Context, src searchSource, snap *searchSnapshot, cur searchCursor) ([]searchResult, bool, error) {
	items := make([]searchResult, 0, snap.config.limit+1)
	seen := append([]byte(nil), cur.Seen...)
	pending, bytes := false, searchSourceLimit
	for i := cur.Position + 1; i < len(snap.candidates); i++ {
		if i-cur.Position > searchScanLimit || ctx.Err() != nil {
			return items, true, nil
		}
		key := snap.candidates[i]
		if src.config.listing() && key.listingID == "" {
			pending = true
			continue
		}
		if len(seen) > 0 && searchHasGroup(seen, key.group) {
			continue
		}
		item, size, err := src.load(ctx, key, min(searchRowLimit, bytes))
		if err != nil {
			if ctx.Err() != nil {
				return items, true, nil
			}
			return nil, false, err
		}
		if size > bytes {
			return items, true, nil
		}
		if size > searchRowLimit {
			pending = true
			continue
		}
		bytes -= size
		if item.digest == "" {
			continue
		}
		item.position = i
		items = append(items, item)
		if len(items) > snap.config.limit {
			return items, pending, nil
		}
		if len(seen) > 0 {
			searchSetGroup(seen, key.group)
		}
	}
	return items, pending || snap.truncated, nil
}

func searchHasGroup(bits []byte, group int) bool { return bits[group/8]&(1<<(group%8)) != 0 }
func searchSetGroup(bits []byte, group int)      { bits[group/8] |= 1 << (group % 8) }

const searchTitle = `COALESCE(NULLIF(TRIM(s.name),''),NULLIF(TRIM(s.generated_short_title),''),'')`

func (src searchSource) prepare(ctx context.Context) (*sql.Stmt, error) {
	if src.config.listing() {
		return src.tx.PrepareContext(ctx, `SELECT s.id, `+searchSafeTitle+`, s.updated_at FROM sessions s WHERE s.id = ? AND `+src.filter)
	}
	query := `SELECT m.id,m.sequence,m.role,m.created_at,
CASE WHEN ` + searchPayloadBytes + ` <= ? THEN m.parts ELSE '' END,
CASE WHEN ` + searchPayloadBytes + ` <= ? THEN m.text_content END,
COALESCE(m.client_message_id,''), ` + searchPayloadBytes + `, ` + searchSafeID + `, ` + searchSafeTitle + `, s.updated_at
FROM messages m JOIN sessions s ON s.id = m.session_id
WHERE m.id = ? AND ` + src.filter + ` AND ` + visibleSQL()
	if src.config.role != "" {
		query += ` AND m.role = ?`
	}
	return src.tx.PrepareContext(ctx, query)
}

func (src searchSource) load(ctx context.Context, key searchCandidate, maxBytes int) (searchResult, int, error) {
	if src.config.listing() {
		return src.loadListing(ctx, key.listingID)
	}
	args := append([]any{maxBytes, maxBytes, key.id}, src.args...)
	if src.config.role != "" {
		args = append(args, src.config.role)
	}
	var m row
	var meta searchMetadata
	var size int
	err := src.stmt.QueryRowContext(ctx, args...).Scan(&m.ID, &m.Sequence, &m.Role, &m.Time, &m.Parts, &m.Text, &m.ClientID, &size, &meta.id, &meta.title, &meta.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return searchResult{}, 0, nil
	}
	if err != nil || size > maxBytes {
		return searchResult{}, size, err
	}
	if meta.id == "" { // The stored ID is too large to include in a usable reference.
		return searchResult{}, searchRowLimit + 1, nil
	}
	return src.buildHit(m, meta), size, nil
}

const searchPayloadBytes = `(length(CAST(m.parts AS BLOB)) + COALESCE(length(CAST(m.text_content AS BLOB)),0))`
const searchSafeID = `CASE WHEN length(CAST(s.id AS BLOB)) <= 512 THEN s.id ELSE '' END`
const searchSafeTitle = `CASE WHEN length(CAST(` + searchTitle + ` AS BLOB)) <= 8192 THEN ` + searchTitle + ` ELSE '' END`

type searchMetadata struct {
	id, title string
	updated   time.Time
}

func (src searchSource) loadListing(ctx context.Context, id string) (searchResult, int, error) {
	var meta searchMetadata
	err := src.stmt.QueryRowContext(ctx, append([]any{id}, src.args...)...).Scan(&meta.id, &meta.title, &meta.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return searchResult{}, 0, nil
	}
	if err != nil {
		return searchResult{}, 0, err
	}
	return searchResult{session: meta.session(), digest: digest(meta.id)}, 0, nil
}

func (m searchMetadata) session() searchSession {
	title, _ := redact(m.title)
	return searchSession{ID: m.id, Title: clip(title, searchTitleLimit), Updated: stamp(m.updated)}
}

func (src searchSource) buildHit(m row, meta searchMetadata) searchResult {
	text, redacted := m.project()
	span, ok := searchMatch(src.config.terms, text)
	if !ok {
		return searchResult{}
	}
	var refSession string
	if src.config.history {
		refSession = meta.id
	}
	sample, minimum := searchPassage(text, span, searchSnippetLimit)
	ref := makeRef(refSession, m, text, span.Start)
	result := searchResult{
		hit: searchHit{Ref: ref, Role: m.Role, Time: stamp(m.Time),
			Before: !src.config.history && m.Sequence < src.boundary, Snippet: sample, Redacted: redacted},
		minimum: minimum, digest: digest(meta.id + "\x00" + m.Role + "\x00" + ref),
	}
	if src.config.grouped() {
		result.session = meta.session()
	}
	return result
}

func searchMatch(terms map[string]uint16, text string) (span searchrank.TokenSpan, ok bool) {
	want := uint16(1<<len(terms)) - 1
	var got uint16
	var last [12]int
	for token, pos := range searchrank.LiteralTokens(text) {
		term := terms[token]
		if term == 0 {
			continue
		}
		last[bits.TrailingZeros16(term)] = pos.Start
		got |= term
		if got == want {
			// Center on the first complete passage when terms are close.
			// For distant terms use the match that completed the query.
			start := pos.Start
			for _, prior := range last[:len(terms)] {
				start = min(start, prior)
			}
			if pos.End-start <= searchSnippetLimit {
				pos.Start = start
			}
			return pos, true
		}
	}
	return span, false
}

func searchPassage(text string, span searchrank.TokenSpan, limit int) (snippet, minimum string) {
	minimum = clip(text[span.Start:span.End], limit)
	start := max(0, span.Start-(limit-len(minimum))/2)
	// When close to the end, fill the remaining space on the left instead.
	start = min(start, max(0, len(text)-limit))
	for start < span.Start && !utf8.RuneStart(text[start]) {
		start++
	}
	return clip(text[start:], limit), minimum
}
