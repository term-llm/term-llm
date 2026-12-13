// Package recall provides bounded, read-only views of a saved conversation and
// (on explicitly trusted personal hosts) other conversations with the same agent.
package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	Search      = core.SessionSearchToolName
	Read        = core.SessionReadToolName
	SearchBytes = 4096
	ReadBytes   = 12288
)

// Access is bound by the host, never deserialized from tool arguments.
type Access struct {
	SessionID, HistoryAgent string
	StoreIdentity           string // bound by SQLite, used only to namespace paging state
}

type Capabilities struct{ Current, History bool }
type Request struct {
	Tool, Scope, SessionID, Query, Role, At, View, Cursor string
	Limit, MaxBytes                                       int
}

// Store is optional; do not fall back to loading whole transcripts.
type Store interface {
	RecallCapabilities(context.Context, Access) (Capabilities, error)
	Recall(context.Context, Access, Request) (json.RawMessage, error)
}

func problem(code, hint string) json.RawMessage {
	b, _ := json.Marshal(struct {
		Error string `json:"error"`
		Hint  string `json:"hint"`
	}{code, hint})
	return b
}

const BudgetError = `{"error":"budget_too_small"}`

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// Execute rechecks authority in the very snapshot from which it reads. The
// earlier capability probe determines the advertised schema, not permission.
func Execute(ctx context.Context, db *sql.DB, a Access, req Request) (json.RawMessage, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	caps, err := Probe(ctx, tx, a)
	if err != nil {
		return nil, err
	}
	data, err := execute(ctx, tx, a, caps, req)
	if err == nil && req.MaxBytes > 0 && len(data) > req.MaxBytes {
		return json.RawMessage(BudgetError), nil
	}
	return data, err
}

func execute(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, req Request) (json.RawMessage, error) {
	if !caps.Current && !caps.History {
		return problem("unavailable", "Session recall is not available here."), nil
	}
	switch req.Tool {
	case Search:
		if req.MaxBytes <= 0 || req.MaxBytes > SearchBytes {
			req.MaxBytes = SearchBytes
		}
		return search(ctx, tx, a, caps, req)
	case Read:
		if req.MaxBytes <= 0 || req.MaxBytes > ReadBytes {
			req.MaxBytes = ReadBytes
		}
		return read(ctx, tx, a, caps, req)
	default:
		return problem("invalid_args", "Unknown recall tool."), nil
	}
}
