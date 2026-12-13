package extdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"modernc.org/sqlite"
)

const history = "_term_migrations"

// The writer holds BEGIN IMMEDIATE throughout backup, DDL, history updates
// and validation. A failed program never publishes a partial schema.
func (d *DB) upgrade(ctx context.Context, c *sql.Conn, path string, list []migration) error {
	if _, err := c.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _term_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, digest TEXT NOT NULL)`); err != nil {
		return err
	}
	n, err := applied(ctx, c, list)
	if err != nil || n == len(list) {
		return err
	}
	if n > 0 {
		if err := d.backup(ctx, path); err != nil {
			return fmt.Errorf("backup before migration: %w", err)
		}
	}
	for i, m := range list[n:] {
		err = migrate.run(c, func() error { _, err := c.ExecContext(ctx, m.sql); return err })
		if err != nil {
			return fmt.Errorf("%s: %w", m.name, err)
		}
		if _, err = c.ExecContext(ctx, "INSERT INTO _term_migrations VALUES(?,?,?)", n+i+1, m.name, m.digest); err != nil {
			return err
		}
	}
	// Check once, after all pending migrations, while rollback is still possible.
	var child, parent string
	var rowid sql.NullInt64 // NULL for WITHOUT ROWID tables.
	var key int
	err = c.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&child, &rowid, &parent, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check migrated foreign keys: %w", err)
	}
	return fmt.Errorf("foreign key %d from %q to %q violated after migration", key, child, parent)
}

func applied(ctx context.Context, c *sql.Conn, list []migration) (int, error) {
	rows, err := c.QueryContext(ctx, "SELECT version,name,digest FROM _term_migrations ORDER BY version")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var version int
		var name, digest string
		if err := rows.Scan(&version, &name, &digest); err != nil {
			return 0, err
		}
		if n >= len(list) {
			return 0, fmt.Errorf("database is newer than this extension; update the code or restore a matching backup offline")
		}
		if version != n+1 || list[n].name != name || list[n].digest != digest {
			return 0, fmt.Errorf("migration %03d changed; restore its original contents and add a new migration", n+1)
		}
		n++
	}
	return n, rows.Err()
}

// Preparing a script only checks its first statement in modernc. Check each
// statement individually against the new schema, with its runtime policy.
func (d *DB) validate(ctx context.Context, c *sql.Conn) error {
	for name, op := range d.ops {
		p := read
		if op.kind == "exec" {
			p = write
		}
		if err := p.run(c, func() error { return op.prepare(ctx, c) }); err != nil {
			return fmt.Errorf("prepare %s: %w", name, err)
		}
	}
	return nil
}

func (op *operation) prepare(ctx context.Context, c *sql.Conn) error {
	for _, q := range op.statements {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.Raw(func(raw any) error {
			metadata, ok := raw.(interface {
				ColumnInfo(string) ([]sqlite.ColumnInfo, error)
			})
			if !ok {
				return fmt.Errorf("SQLite column metadata unavailable")
			}
			cols, err := metadata.ColumnInfo(q)
			if err != nil {
				return err
			}
			if (len(cols) == 0) != (op.kind == "exec") {
				return fmt.Errorf("only :many and :one must return rows")
			}
			seen := map[string]bool{}
			for _, col := range cols {
				if seen[col.Name] {
					return fmt.Errorf("duplicate result column %q; use an alias", col.Name)
				}
				seen[col.Name] = true
				op.columns = append(op.columns, col.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if op.kind == "exec" {
		return nil
	}
	// modernc interrupts QueryContext during its first step, but Rows.Next
	// only cancels lock waits. Materialize a bounded page on that first step:
	// even a costly *second* row must be covered by the query deadline.
	limit := maxRows + 1
	if op.kind == "one" {
		limit = 2
	}
	// SQLite's unary + is a value-preserving expression: it removes the
	// declared type so modernc won't parse DATE/TIMESTAMP text into Go times.
	// Keep the original JSON keys separately, never splice names into SQL.
	aliases := make([]string, len(op.columns))
	for i := range aliases {
		aliases[i] = fmt.Sprintf("c%d", i)
	}
	page := fmt.Sprintf("WITH _term_page(%s) AS MATERIALIZED (SELECT * FROM (%s) LIMIT %d) SELECT +%s FROM _term_page",
		strings.Join(aliases, ","), op.statements[0], limit, strings.Join(aliases, ",+"))
	stmt, err := c.PrepareContext(ctx, page)
	if err != nil {
		return err
	}
	op.statements[0] = page
	return stmt.Close()
}

// Copy the last committed state from a separate reader (including WAL pages),
// never the writer's uncommitted schema. Replace the previous backup only
// after SQLite finishes and closes the new file.
func (d *DB) backup(ctx context.Context, path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".backup-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Close(); err != nil {
		return err
	}
	c, err := checkout(ctx, d.reader)
	if err != nil {
		return err
	}
	defer c.Close()
	err = c.Raw(func(raw any) (err error) {
		src, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return fmt.Errorf("SQLite backup unavailable")
		}
		b, err := src.NewBackup(sqliteutil.FileURI(tmp))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, b.Finish()) }()
		for more := true; more; {
			if err = ctx.Err(); err != nil {
				return err
			}
			more, err = b.Step(128)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.Rename(tmp, path+".previous")
}
