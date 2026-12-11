package proxy

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const removeProxyV13 = `ALTER TABLE grants DROP COLUMN client_values; `

const removeProxyV12 = `DROP TRIGGER money_rollup_insert; DROP TRIGGER money_rollup_update; DROP TRIGGER money_rollup_delete; DROP TABLE money_rollup; DROP TABLE money_rollup_dirty; `

func TestProxyV12MoneyRollupMigration(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	// The released v11 shape is identical to v9 plus the v10 indexes; v11
	// changed stored names, but no schema objects.
	createProxyV9Fixture(t, st)
	execProxySQL(t, st, requestFilterIndexesV10+`PRAGMA user_version=11;
 INSERT INTO money_history VALUES
 ('archive',-999999,'a','b','{}'),('before-epoch',-1,'a','b','{}'),
 ('a',0,'a','b','malformed'),('b',899999,'c','d','{}'),('c',21000000000,'c','d','{}');`)
	snapshot := func() string {
		return claudeSetupDBState(t, &Service{store: st}, "money_history", "requests", "configuration")
	}
	before := snapshot()
	// A conflicting trigger makes the migration fail after creating its tables.
	execProxySQL(t, st, `CREATE TRIGGER money_rollup_delete AFTER DELETE ON money_history BEGIN SELECT 1; END;`)
	if err := st.initialize(); err == nil {
		t.Fatal("expected conflicting trigger to fail migration")
	}
	if snapshot() != before || proxyCount(t, st, "PRAGMA user_version") != 11 || proxyCount(t, st, "SELECT count(*) FROM sqlite_schema WHERE name IN ('money_rollup','money_rollup_dirty','money_rollup_insert')") != 0 {
		t.Fatal("failed migration leaked schema, marker or data")
	}
	execProxySQL(t, st, `DROP TRIGGER money_rollup_delete`)
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before || proxyCount(t, st, "PRAGMA user_version") != schemaVersion {
		t.Fatal("migration changed retained evidence or failed to advance marker")
	}
	if proxyCount(t, st, `SELECT count(*) FROM money_rollup_dirty WHERE slot IN (-1,0,23333)`) != 3 || proxyCount(t, st, `SELECT count(*) FROM money_rollup_dirty`) != 3 {
		t.Fatal("incorrect initial dirty slots")
	}
	got, err := sqliteutil.SchemaSignature(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqliteutil.SchemaSignature(ctx, testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated schema differs from fresh: %v", err)
	}
}
