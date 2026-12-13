package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/sqlitefts"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// ErrStoreUnavailable reports a database that does not support fragment inspection.
var ErrStoreUnavailable = errors.New("memory store is unavailable")

// Inspection never clips a raw fragment body: either the entire text fits and
// can be checked by the caller's protection policy, or it isn't loaded at all.
const maxInspectFragmentBytes = 64 << 10
const maxInspectLabelBytes = 512

// OpenReadOnlyStore opens a current store without creating or migrating it.
// Use normal SQLite locking so readers see committed WAL data. SQLite may
// manage its WAL coordination sidecars, but this path never writes database rows.
func OpenReadOnlyStore(ctx context.Context, cfg Config) (*Store, error) {
	path, err := persistentFragmentPath(cfg)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteutil.FileURI(path)+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open read-only memory store: %w", err)
	}
	if err := checkInspectSchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func persistentFragmentPath(cfg Config) (string, error) {
	path, err := ResolveDBPath(cfg.Path)
	if err != nil {
		return "", fmt.Errorf("resolve memory store: %w", err)
	}
	if path == ":memory:" {
		return "", ErrStoreUnavailable
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve absolute memory store path: %w", err)
	}
	return path, nil
}

type fragmentQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkInspectSchema(ctx context.Context, db fragmentQueryer) error {
	var version, indexed string
	var tables int
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT value FROM memory_meta WHERE key = ?),
		(SELECT value FROM memory_meta WHERE key = 'fts_initialized'),
		(SELECT count(*) FROM sqlite_schema WHERE type = 'table'
		 AND name IN ('memory_fragments', 'memory_fts', 'memory_embeddings', 'memory_fragment_sources'))`,
		memorySchemaVersionKey).Scan(&version, &indexed, &tables)
	if err != nil {
		return fmt.Errorf("%w: read schema markers: %w", ErrStoreUnavailable, err)
	}
	if version != fmt.Sprint(memorySchemaVersion) || indexed != "1" || tables != 4 {
		return ErrStoreUnavailable
	}
	return nil
}

// FragmentMetadata is the bounded projection used when listing fragment paths.
type FragmentMetadata struct {
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updatedAt"`
	Pinned    bool      `json:"pinned"`
}

const fragmentMetadataColumns = `mf.path, length(CAST(mf.content AS BLOB)),
	CASE WHEN length(CAST(mf.source AS BLOB)) <= 512 THEN mf.source ELSE '' END, mf.updated_at, mf.pinned`

func fragmentMetadataScan(m *FragmentMetadata) []any {
	return []any{&m.Path, &m.Size, &m.Source, &m.UpdatedAt, &m.Pinned}
}

// ListFragmentMetadata returns a path-ordered page without hydrating bodies.
// include must be a pure path filter; hidden rows don't consume page slots.
func (s *Store) ListFragmentMetadata(ctx context.Context, agent, prefix, after string, limit int, include func(string) bool) ([]FragmentMetadata, error) {
	if strings.TrimSpace(agent) == "" || limit < 1 {
		return nil, errors.New("fragment listing requires an agent and a positive limit")
	}
	query := `SELECT ` + fragmentMetadataColumns + ` FROM memory_fragments mf
		WHERE mf.agent = ? AND mf.path > ? AND length(CAST(mf.path AS BLOB)) <= ?`
	args := []any{agent, after, maxInspectLabelBytes}
	if prefix != "" {
		query += ` AND mf.path >= ?`
		args = append(args, prefix)
		if end := sqlitePrefixRangeEnd(prefix); end != "" {
			query += ` AND mf.path < ?`
			args = append(args, end)
		}
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY mf.path`, args...)
	if err != nil {
		return nil, fmt.Errorf("list fragment metadata: %w", err)
	}
	defer rows.Close()
	items := make([]FragmentMetadata, 0, limit)
	for len(items) < limit && rows.Next() {
		var m FragmentMetadata
		if err := rows.Scan(fragmentMetadataScan(&m)...); err != nil {
			return nil, fmt.Errorf("scan fragment metadata: %w", err)
		}
		if include(m.Path) {
			items = append(items, m)
		}
	}
	return items, rows.Err()
}

// InspectedFragment holds one complete body (nil when oversized) and metadata.
type InspectedFragment struct {
	FragmentMetadata
	Content *string
	id      string
	rowID   int64
}

const inspectFragmentBody = `CASE WHEN length(CAST(mf.content AS BLOB)) <= ? THEN mf.content END`

func inspectFragment(ctx context.Context, db fragmentQueryer, agent, path string) (*InspectedFragment, error) {
	var f InspectedFragment
	args := append(fragmentMetadataScan(&f.FragmentMetadata), &f.Content, &f.id, &f.rowID)
	err := db.QueryRowContext(ctx, `SELECT `+fragmentMetadataColumns+`, `+inspectFragmentBody+`, mf.id, mf.rowid
		FROM memory_fragments mf WHERE mf.agent = ? AND mf.path = ?`, maxInspectFragmentBytes, agent, path).Scan(args...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect fragment: %w", err)
	}
	return &f, nil
}

// InspectFragment reads the body and a bounded page of sources in one snapshot,
// so deleting and recreating a path cannot pair text with another row's sources.
func (s *Store) InspectFragment(ctx context.Context, agent, path string, sourceLimit int) (*InspectedFragment, []FragmentSource, error) {
	if sourceLimit < 1 {
		return nil, nil, errors.New("fragment inspection requires a positive source limit")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("begin fragment inspection: %w", err)
	}
	defer tx.Rollback()
	f, err := inspectFragment(ctx, tx, agent, path)
	if f == nil || err != nil {
		return f, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, agent, path,
		CASE WHEN length(CAST(session_id AS BLOB)) <= ? THEN session_id ELSE '' END, turn_start, turn_end, created_at
		FROM memory_fragment_sources WHERE agent = ? AND path = ? ORDER BY id DESC LIMIT ?`,
		maxInspectLabelBytes, agent, path, sourceLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("query fragment sources: %w", err)
	}
	defer rows.Close()
	sources, err := scanFragmentSources(rows)
	return f, sources, err
}

// VisitFragmentMatches streams agent-scoped BM25 results to visit until it
// returns false. Only candidates with a complete, size-bounded body are read.
func (s *Store) VisitFragmentMatches(ctx context.Context, agent, query string, candidates int, visit func(path, content string, score float64) bool) error {
	if strings.TrimSpace(agent) == "" || candidates < 1 {
		return errors.New("fragment search requires an agent and a positive candidate limit")
	}
	ftsQuery := sqlitefts.LiteralQuery(query)
	if ftsQuery == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT mf.path, mf.content, -rank
		FROM memory_fts JOIN memory_fragments mf ON mf.rowid = memory_fts.rowid
		WHERE memory_fts MATCH ? AND mf.agent = ? AND length(CAST(mf.path AS BLOB)) <= ?
		AND length(CAST(mf.content AS BLOB)) <= ?
		ORDER BY rank LIMIT ?`, ftsQuery, agent, maxInspectLabelBytes, maxInspectFragmentBytes, candidates)
	if err != nil {
		return fmt.Errorf("search fragment matches: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var path, content string
		var score float64
		if err := rows.Scan(&path, &content, &score); err != nil {
			return fmt.Errorf("scan fragment match: %w", err)
		}
		if !visit(path, content, score) {
			break
		}
	}
	return rows.Err()
}
