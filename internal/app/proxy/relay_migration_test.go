package proxy

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func TestProxyV13RelayValuesMigration(t *testing.T) {
	st := createProxyV10Fixture(t)
	// Released v12 extends v10 with the v12 rollup objects; v11 did not
	// change the physical schema. The retained grant and callers are fixtures.
	const token = "synthetic-legacy-grant-token"
	execProxySQL(t, st, moneytimeline.RollupSchemaV12+`PRAGMA user_version=12;
		INSERT INTO callers(id,name,hash,created) VALUES('legacy','Existing',?,1);
		INSERT INTO grants(caller,route,authority) VALUES('legacy','api','unchanged');`, hashToken(token))
	ctx := t.Context()
	before, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	reject := errors.New("fixture failure after schema and marker writes")
	if err := sqliteutil.WithImmediateMigrationTx(ctx, st.db, func(tx sqliteutil.Executor) error {
		if err := migrateRelayValuesV13(tx); err != nil {
			return err
		}
		if _, err := tx.Exec("PRAGMA user_version=13"); err != nil {
			return err
		}
		return reject
	}); !errors.Is(err, reject) {
		t.Fatalf("unexpected migration result: %v", err)
	}
	after, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil || !reflect.DeepEqual(before, after) || proxyCount(t, st, "PRAGMA user_version") != 12 {
		t.Fatalf("rollback did not restore v12: %v", err)
	}
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	if proxyCount(t, st, "PRAGMA user_version") != schemaVersion || proxyCount(t, st, `SELECT count(*) FROM grants WHERE caller='legacy' AND route='api' AND authority='unchanged' AND client_values='{}'`) != 1 {
		t.Fatal("migration did not retain the existing grant")
	}
	got, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqliteutil.SchemaSignature(ctx, testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh and migrated schemas differ: %v", err)
	}
	t.Cleanup(func() { _ = st.close() })
	if err := st.prepareStatements(); err != nil {
		t.Fatal(err)
	}
	if c, err := st.authorize(token, activeRoute{Route: Route{Name: "api"}, authority: "unchanged"}); err != nil || c.ID != "legacy" {
		t.Fatalf("legacy token lost authority: %v, %v", c, err)
	}
	if _, err := st.authorize(token, activeRoute{Route: Route{Name: "api"}, authority: "changed"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("authority check was not preserved: %v", err)
	}
}
