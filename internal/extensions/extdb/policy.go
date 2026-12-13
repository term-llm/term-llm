package extdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

type phase int

const (
	read phase = iota
	write
	migrate
)

// SQL is trusted, reviewed server code. These per-connection restrictions are
// additional containment, not a sandbox or a process-wide CPU/memory quota.
var functions = func() map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Fields(`abs avg ceil ceiling changes char coalesce concat concat_ws count current_date current_time current_timestamp date datetime dense_rank
 first_value floor format glob group_concat hex ifnull iif instr julianday lag last_insert_rowid last_value lead length like
 likelihood likely lower ltrim max min nth_value ntile nullif octet_length percent_rank printf quote random randomblob rank
 replace round row_number rtrim sign strftime substr substring sum time timediff total trim typeof unicode unixepoch unlikely upper zeroblob
 json json_array json_array_length json_extract json_group_array json_group_object json_insert json_object json_patch json_quote
 json_remove json_replace json_set json_type json_valid -> ->> match bm25 snippet highlight`) {
		set[name] = true
	}
	return set
}()

func (p phase) authorize(a sqlite.AuthorizerActionCode, x, y, db, source string) sqlite.AuthorizerReturnCode {
	if strings.EqualFold(x, history) || strings.EqualFold(y, history) {
		return sqlite.AuthorizerDeny
	}
	switch a {
	case sqlite.AuthSelect, sqlite.AuthRead, sqlite.AuthRecursive:
		return sqlite.AuthorizerOK
	case sqlite.AuthFunction:
		fn := strings.ToLower(y)
		if functions[fn] {
			return sqlite.AuthorizerOK
		}
		// ALTER TABLE invokes these SQLite schema helpers internally.
		if p == migrate {
			switch fn {
			case "sqlite_rename_table", "sqlite_rename_test", "sqlite_rename_quotefix", "sqlite_rename_column", "sqlite_drop_column":
				return sqlite.AuthorizerOK
			}
		}
	case sqlite.AuthPragma:
		if strings.EqualFold(x, "data_version") && y == "" {
			return sqlite.AuthorizerOK
		} // FTS5
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if p != read {
			return sqlite.AuthorizerOK
		}
	case sqlite.AuthCreateIndex, sqlite.AuthCreateTable, sqlite.AuthCreateView, sqlite.AuthCreateTrigger, sqlite.AuthAlterTable, sqlite.AuthDropIndex, sqlite.AuthDropTable, sqlite.AuthDropView, sqlite.AuthDropTrigger, sqlite.AuthReindex:
		if p == migrate {
			return sqlite.AuthorizerOK
		}
	case sqlite.AuthCreateVTable, sqlite.AuthDropVTable:
		if p == migrate && strings.EqualFold(y, "fts5") {
			return sqlite.AuthorizerOK
		}
	}
	return sqlite.AuthorizerDeny
}

// Take a dedicated lease and configure every physical connection, including
// replacements after cancellation. Never execute extension SQL through *sql.DB.
func checkout(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	for id, limit := range map[int]int{
		lib.SQLITE_LIMIT_ATTACHED: 0, lib.SQLITE_LIMIT_LENGTH: 1 << 20, lib.SQLITE_LIMIT_SQL_LENGTH: 256 << 10,
		lib.SQLITE_LIMIT_COLUMN: 64, lib.SQLITE_LIMIT_VARIABLE_NUMBER: 64, lib.SQLITE_LIMIT_EXPR_DEPTH: 100,
		lib.SQLITE_LIMIT_LIKE_PATTERN_LENGTH: 1024, lib.SQLITE_LIMIT_TRIGGER_DEPTH: 16, lib.SQLITE_LIMIT_COMPOUND_SELECT: 16,
	} {
		if _, err := sqlite.Limit(c, id, limit); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

func setPolicy(c *sql.Conn, f sqlite.AuthorizerFn) error {
	return c.Raw(func(v any) error {
		a, ok := v.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("SQLite authorizer unavailable")
		}
		return a.RegisterAuthorizer(f)
	})
}

// Only host-owned statements (transaction control and the migration ledger)
// run outside a policy. Keep it installed through stepping and closing rows.
func (p phase) run(c *sql.Conn, fn func() error) (err error) {
	if err = setPolicy(c, p.authorize); err != nil {
		return err
	}
	defer func() {
		if clearErr := setPolicy(c, nil); clearErr != nil && err == nil {
			err = clearErr
		}
	}()
	return fn()
}
