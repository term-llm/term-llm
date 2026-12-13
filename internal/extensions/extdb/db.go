package extdb

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// DB belongs to one approved program generation. Its owner drains requests
// before Close so no older generation can write after an upgrade.
type DB struct {
	ops            map[string]*operation
	reader, writer *sql.DB
	unlock         func() error
	scopeKey       []byte
}

// Open never touches the session database. The caller supplies a host-owned
// path (not a value from the manifest) and a private, approved SQL snapshot.
func Open(ctx context.Context, path string, files map[string][]byte) (*DB, error) {
	prog, err := parse(files)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	unlock, err := filelock.TryLock(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("extension database needs an exclusive serve owner: %w", err)
	}
	d := &DB{ops: prog.ops, unlock: unlock, scopeKey: []byte(rand.Text())}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err = d.open(ctx, path, prog.migrations); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) open(ctx context.Context, path string, migrations []migration) error {
	// Apply the file cap to every writer, not just the first connection. The
	// file uses SQLite's default 4 KiB pages (16,384 pages = 64 MiB).
	uri := sqliteutil.FileURI(path) + "?_defensive=1&_pragma=trusted_schema(0)&_pragma=foreign_keys(1)&_busy_timeout=500"
	var err error
	d.writer, err = sql.Open("sqlite", uri+"&_journal_mode=WAL&_pragma=max_page_count(16384)")
	if err != nil {
		return err
	}
	d.writer.SetMaxOpenConns(1)
	d.reader, err = sql.Open("sqlite", uri+"&mode=ro&_query_only=1")
	if err != nil {
		return err
	}
	d.reader.SetMaxOpenConns(3)
	d.reader.SetConnMaxIdleTime(time.Minute)
	c, err := checkout(ctx, d.writer)
	if err != nil {
		return err
	}
	defer c.Close()
	// A table rebuild drops the old parent. With enforcement enabled, that
	// DROP can silently cascade into its children. SQLite requires switching
	// enforcement outside the transaction; upgrade checks the final state.
	if _, err := c.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	if err := sqliteutil.WithImmediateConnTx(ctx, c, func() error {
		if err := d.upgrade(ctx, c, path, migrations); err != nil {
			return err
		}
		return d.validate(ctx, c)
	}); err != nil {
		return err
	}
	// Open closes the unpublished pool on any failure. All subsequent
	// connections start with enforcement enabled via the DSN.
	_, err = c.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON")
	return err
}

// Close releases the reader pool, writer and cross-process ownership lock.
func (d *DB) Close() error {
	var err error
	if d.reader != nil {
		err = d.reader.Close()
	}
	if d.writer != nil {
		err = errors.Join(err, d.writer.Close())
	}
	return errors.Join(err, d.unlock())
}

// Scope returns the approved invalidation group for a successful operation.
// Never broadcast a bound value. A per-open key keeps even low-entropy IDs
// opaque; the host also changes the revision epoch whenever this DB reopens.
func (d *DB) Scope(name string, params map[string]any) string {
	op := d.ops[name]
	if op == nil {
		return ""
	}
	if op.key == "" {
		return op.scope
	}
	// Use canonical text or integral IDs. Other bindings may represent
	// multiple rows (e.g. NULL for all projects); invalidate the whole group.
	var key string
	switch v := params[op.key].(type) {
	case string:
		key = v
	case float64:
		if math.Trunc(v) != v {
			return op.scope
		}
		key = strconv.FormatInt(int64(v), 10)
	default:
		return op.scope
	}
	mac := hmac.New(sha256.New, d.scopeKey)
	fmt.Fprintf(mac, "%s\x00%s", op.scope, key)
	return op.scope + ":" + hex.EncodeToString(mac.Sum(nil)[:16])
}

const maxRows = 500
const maxBytes = 1 << 20

// Result is a bounded page; pagination and ordering belong to the named SQL.
type Result struct {
	Rows      []json.RawMessage `json:"rows"`
	Truncated bool              `json:"truncated"`
}

// Query only uses a read-only physical connection, even for a mislabelled op.
func (d *DB) Query(ctx context.Context, name string, params map[string]any) (Result, error) {
	op := d.ops[name]
	if op == nil || op.kind == "exec" {
		return Result{}, fmt.Errorf("unknown query %q", name)
	}
	args, err := op.bind(params)
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := checkout(ctx, d.reader)
	if err != nil {
		return Result{}, err
	}
	defer c.Close()
	var out Result
	err = read.run(c, func() error {
		rows, err := c.QueryContext(ctx, op.statements[0], args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return out.collect(rows, op)
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// Execute applies a whole named block or none of it. Never retry a write.
func (d *DB) Execute(ctx context.Context, name string, params map[string]any) (int64, error) {
	op := d.ops[name]
	if op == nil || op.kind != "exec" {
		return 0, fmt.Errorf("unknown write %q", name)
	}
	args, err := op.bind(params)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := checkout(ctx, d.writer)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	var changes int64
	err = sqliteutil.WithImmediateConnTx(ctx, c, func() error {
		return write.run(c, func() error {
			for _, stmt := range op.statements {
				result, err := c.ExecContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				changes += n
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	return changes, nil
}

const maxSafeInt = 1<<53 - 1

func (op *operation) bind(params map[string]any) ([]any, error) {
	if len(params) != len(op.params) {
		return nil, fmt.Errorf("expected %d parameters", len(op.params))
	}
	args := make([]any, 0, len(params))
	for k, v := range params {
		if !op.params[k] {
			return nil, fmt.Errorf("unknown parameter %.64s", k)
		}
		switch n := v.(type) {
		case nil, string, bool:
		case float64:
			if math.Trunc(n) == n {
				if math.Abs(n) > maxSafeInt {
					return nil, fmt.Errorf("use a string for large integers")
				}
				v = int64(n)
			}
		default:
			return nil, fmt.Errorf("%s: expected a JSON scalar", k)
		}
		args = append(args, sql.Named(k, v))
	}
	return args, nil
}

func (r *Result) collect(rows *sql.Rows, op *operation) error {
	cols := op.columns
	vals := make([]any, len(cols))
	dest := make([]any, len(cols))
	row := make(map[string]any, len(cols))
	for i := range cols {
		dest[i] = &vals[i]
	}
	r.Rows = []json.RawMessage{}
	size := 0
	for rows.Next() {
		if op.kind == "one" && len(r.Rows) > 0 {
			return fmt.Errorf(":one query returned multiple rows")
		}
		if len(r.Rows) == maxRows {
			r.Truncated = true
			break
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		for i, v := range vals {
			switch n := v.(type) {
			case []byte:
				return fmt.Errorf("BLOB results are unsupported")
			case int64:
				if n > maxSafeInt || n < -maxSafeInt {
					v = strconv.FormatInt(n, 10)
				}
			}
			row[cols[i]] = v
		}
		b, err := json.Marshal(row)
		if err != nil {
			return err
		}
		size += len(b) + 1
		if size > maxBytes {
			if len(r.Rows) == 0 {
				return fmt.Errorf("result row exceeds 1 MiB")
			}
			r.Truncated = true
			break
		}
		r.Rows = append(r.Rows, b)
	}
	return rows.Err()
}
