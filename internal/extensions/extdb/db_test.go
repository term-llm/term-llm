package extdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const queries = "database/queries.sql"
const initial = "database/migrations/001_initial.sql"
const upgrade = "database/migrations/002_notes.sql"

func promptFiles() map[string][]byte {
	return map[string][]byte{
		initial: []byte(`CREATE TABLE prompts(id INTEGER PRIMARY KEY, title TEXT NOT NULL UNIQUE);
 CREATE VIRTUAL TABLE ft USING fts5(title);
 CREATE TRIGGER added AFTER INSERT ON prompts BEGIN
   INSERT INTO ft(rowid,title) VALUES(new.id,new.title);
 END;
 CREATE TABLE favourites(id INTEGER PRIMARY KEY REFERENCES prompts(id));`),
		queries: []byte(`-- name: save :exec
 INSERT INTO prompts(id,title) VALUES(:id,:title);
 INSERT INTO favourites VALUES(:id);
 -- name: list :many
 SELECT id,title FROM prompts JOIN favourites USING(id) ORDER BY id;
 -- name: search :many
 SELECT rowid AS id,snippet(ft,0,'[',']','…',12) AS hit FROM ft WHERE ft MATCH :q ORDER BY rank, rowid LIMIT :limit;
 -- name: item :one
 SELECT title FROM prompts WHERE id=:id;
 -- name: conflict :exec
 INSERT INTO prompts(id,title) VALUES(:id,'not saved'); INSERT INTO favourites VALUES(1);
 `),
	}
}

func openTest(t *testing.T, path string, files map[string][]byte) *DB {
	t.Helper()
	d, err := Open(t.Context(), path, files)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func save(t *testing.T, d *DB, id int, title string) {
	t.Helper()
	changes, err := d.Execute(t.Context(), "save", map[string]any{"id": float64(id), "title": title})
	if err != nil || changes != 2 {
		t.Fatalf("save: changes=%d err=%v", changes, err)
	}
}

func TestNamedOperations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "my #db?.sqlite3")
	if os.PathSeparator == '\\' {
		path = filepath.Join(t.TempDir(), "my #db.sqlite3")
	}
	d := openTest(t, path, promptFiles())
	ctx := t.Context()
	save(t, d, 1, "Postgres Guide")
	r, err := d.Query(ctx, "search", map[string]any{"q": "postgres", "limit": float64(5)})
	if err != nil || r.Truncated || len(r.Rows) != 1 || string(r.Rows[0]) != `{"hit":"[Postgres] Guide","id":1}` {
		t.Fatalf("search: %s %v", r.Rows, err)
	}
	if _, err := d.Execute(ctx, "conflict", map[string]any{"id": float64(2)}); err == nil {
		t.Fatal("expected duplicate favourite to abort both writes")
	}
	r, err = d.Query(ctx, "item", map[string]any{"id": float64(2)})
	if err != nil || r.Rows == nil || len(r.Rows) != 0 {
		t.Fatalf("partial write %s %v", r.Rows, err)
	}
	for _, args := range []map[string]any{nil, {"id": true, "extra": nil}, {"id": []any{1}}, {"id": float64(1 << 54)}, {"other": nil}} {
		if _, err = d.Query(ctx, "item", args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err = d.Query(ctx, "save", nil); err == nil {
		t.Fatal("query ran write")
	}
	if _, err = d.Execute(ctx, "list", nil); err == nil {
		t.Fatal("execute accepted read")
	}
	if _, err = Open(ctx, path, promptFiles()); !errors.Is(err, filelock.ErrContended) {
		t.Fatalf("second owner: %v", err)
	}
	other := openTest(t, filepath.Join(t.TempDir(), "other.db"), promptFiles())
	r, err = other.Query(ctx, "list", nil)
	if err != nil || len(r.Rows) != 0 {
		t.Fatalf("independent DB: %s %v", r.Rows, err)
	}
}

func TestUpgradeAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := t.Context()
	v1 := promptFiles()
	t.Run("create", func(t *testing.T) { save(t, openTest(t, path, v1), 1, "Existing") })
	bad := maps.Clone(v1)
	bad[upgrade] = []byte(`ALTER TABLE prompts ADD COLUMN notes TEXT; INSERT INTO missing VALUES(1);`)
	fail := func(files map[string][]byte, want string) {
		t.Helper()
		d, err := Open(ctx, path, files)
		if err == nil {
			d.Close()
			t.Fatal("opened invalid program")
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %s", err, want)
		}
	}
	fail(bad, "missing")
	bad[upgrade] = []byte(`ALTER TABLE prompts ADD COLUMN notes TEXT`)
	bad[queries] = []byte("-- name: broken :exec\nDELETE FROM favourites; DELETE FROM missing;")
	fail(bad, "prepare broken")
	t.Run("retry original", func(t *testing.T) { save(t, openTest(t, path, v1), 2, "Before upgrade") })
	v2 := maps.Clone(bad)
	v2[queries] = []byte(string(v1[queries]) + "\n-- name: detail :many\n SELECT notes FROM prompts ORDER BY id;")
	t.Run("v2", func(t *testing.T) {
		d := openTest(t, path, v2)
		save(t, d, 3, "After upgrade")
		r, err := d.Query(ctx, "detail", nil)
		if err != nil || len(r.Rows) != 3 {
			t.Fatalf("detail %s: %v", r.Rows, err)
		}
	})
	fail(v1, "newer")
	bad = maps.Clone(v2)
	bad[initial] = []byte(string(v2[initial]) + "\n-- changed")
	fail(bad, "changed")
	t.Run("unchanged v2", func(t *testing.T) { openTest(t, path, v2) })
	db, err := sql.Open("sqlite", sqliteutil.FileURI(path+".previous")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count, ver int
	if err = db.QueryRow(`SELECT count(*),(SELECT max(version) FROM _term_migrations) FROM prompts`).Scan(&count, &ver); err != nil || count != 2 || ver != 1 {
		t.Fatalf("backup rows=%d version=%d: %v", count, ver, err)
	}
}

func TestPolicyAndParsing(t *testing.T) {
	for _, q := range []string{"SELECT 1", "-- name: a :many\nSELECT 1;SELECT 2", "-- name: a :many\nSELECT ?", "-- name: a :many\nSELECT 1\n-- name: a :exec\nDELETE FROM prompts", "-- name: a :exec\nBEGIN", "-- name: a :exec\nSELECT 1", "-- name: a :one\nSELECT 1 AS a,2 AS a", "-- name: a :many\nUPDATE prompts SET title='x'", "-- name: a :exec\nCREATE TABLE t(x)", "-- name: a :many\nSELECT * FROM _term_migrations"} {
		f := promptFiles()
		f[queries] = []byte(q)
		if d, err := Open(t.Context(), filepath.Join(t.TempDir(), "t.db"), f); err == nil {
			d.Close()
			t.Errorf("accepted %s", q)
		}
	}
	f := promptFiles()
	f[queries] = []byte(`-- name: text :one
 SELECT ';'';:ignored' AS [a;], /* ; */ :real AS b, 9007199254740993 AS c; -- :ignore
 `)
	d := openTest(t, filepath.Join(t.TempDir(), "test.db"), f)
	r, err := d.Query(t.Context(), "text", map[string]any{"real": nil})
	if err != nil || len(r.Rows) != 1 || string(r.Rows[0]) != `{"a;":";';:ignored","b":null,"c":"9007199254740993"}` {
		t.Fatalf("%s: %v", r.Rows, err)
	}
}

func TestLimits(t *testing.T) {
	f := promptFiles()
	f[queries] = []byte(`-- name: series :many
 WITH RECURSIVE s(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM s WHERE x<600) SELECT x FROM s;
 -- name: long :one
 WITH RECURSIVE s(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM s WHERE x<5000000) SELECT sum(x) AS total FROM s;
 -- name: large :many
 SELECT printf('%0600000d', 1) AS t UNION ALL SELECT printf('%0600000d', 2);
 -- name: tooBig :one
 SELECT hex(zeroblob(600000)) AS t;
 -- name: blob :one
 SELECT zeroblob(4);
 -- name: single :one
 SELECT 1 UNION ALL SELECT 2;
 -- name: late :many
 WITH RECURSIVE s(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM s WHERE x<5000000) SELECT 1 AS n UNION ALL SELECT sum(x) FROM s;`)
	d := openTest(t, filepath.Join(t.TempDir(), "test.db"), f)
	for _, key := range []string{"long", "late"} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		start := time.Now()
		_, err := d.Query(ctx, key, nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
			t.Fatalf("%s: expected prompt deadline, elapsed=%v: %v", key, time.Since(start), err)
		}
	}
	for k, n := range map[string]int{"series": maxRows, "large": 1} {
		r, err := d.Query(t.Context(), k, nil)
		if err != nil || !r.Truncated || len(r.Rows) != n {
			t.Errorf("%s: rows=%d truncated=%v err=%v", k, len(r.Rows), r.Truncated, err)
		}
	}
	for _, k := range []string{"tooBig", "blob", "single"} {
		if _, err := d.Query(t.Context(), k, nil); err == nil {
			t.Errorf("%s passed", k)
		}
	}
}

func TestConcurrentOperations(t *testing.T) {
	d := openTest(t, filepath.Join(t.TempDir(), "test.db"), promptFiles())
	ctx := t.Context()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if _, err := d.Execute(ctx, "save", map[string]any{"id": float64(i + 1), "title": fmt.Sprintf("Book %d", i)}); err != nil {
				t.Error(err)
			}
			if _, err := d.Query(ctx, "list", nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r, err := d.Query(ctx, "list", nil)
	if err != nil || len(r.Rows) != 16 {
		t.Fatalf("%d rows: %v", len(r.Rows), err)
	}
}

func TestRebuildPreservesChildren(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rebuild.db")
	f := map[string][]byte{
		initial: []byte(`CREATE TABLE parents(id INTEGER PRIMARY KEY);
			CREATE TABLE children(parent INTEGER REFERENCES parents(id) ON DELETE CASCADE);
			INSERT INTO parents VALUES(1); INSERT INTO children VALUES(1);`),
		queries: []byte(`-- name: list :many
			SELECT parent FROM children;
			-- name: orphan :exec
			INSERT INTO children VALUES(2);`),
	}
	check := func(t *testing.T) {
		d := openTest(t, path, f)
		if _, err := d.Execute(ctx, "orphan", nil); err == nil {
			t.Fatal("runtime writer did not enforce foreign keys")
		}
		r, err := d.Query(ctx, "list", nil)
		if err != nil || len(r.Rows) != 1 || string(r.Rows[0]) != `{"parent":1}` {
			t.Fatalf("lost child: %s, %v", r.Rows, err)
		}
	}
	t.Run("create", check)
	f[upgrade] = []byte(`CREATE TABLE parents_new(id INTEGER PRIMARY KEY, name TEXT);
		INSERT INTO parents_new(id) SELECT id FROM parents;
		DROP TABLE parents;
		ALTER TABLE parents_new RENAME TO parents;`)
	t.Run("rebuild", check)
	const broken = "database/migrations/003_broken.sql"
	f[broken] = []byte(`DELETE FROM parents;`)
	if d, err := Open(ctx, path, f); err == nil {
		d.Close()
		t.Fatal("accepted migration leaving an orphan")
	} else if !strings.Contains(err.Error(), "foreign key") {
		t.Fatal(err)
	}
	delete(f, broken)
	t.Run("original schema after failed migration", check)
}

func TestAlterColumns(t *testing.T) {
	f := map[string][]byte{
		initial: []byte(`CREATE TABLE notes(id INTEGER PRIMARY KEY, note TEXT, legacy TEXT);
			INSERT INTO notes VALUES(1, 'kept', 'retired');`),
		upgrade: []byte(`ALTER TABLE notes RENAME COLUMN note TO body;
			ALTER TABLE notes DROP COLUMN legacy;`),
		queries: []byte("-- name: list :many\nSELECT * FROM notes"),
	}
	d := openTest(t, filepath.Join(t.TempDir(), "alter.db"), f)
	r, err := d.Query(t.Context(), "list", nil)
	if err != nil || len(r.Rows) != 1 || string(r.Rows[0]) != `{"body":"kept","id":1}` {
		t.Fatalf("unexpected data after ALTER TABLE: %s, %v", r.Rows, err)
	}
}

func TestDateTextRoundTrip(t *testing.T) {
	f := map[string][]byte{
		initial: []byte(`CREATE TABLE times(d DATE, stamp DATETIME, t TIMESTAMP);
			INSERT INTO times VALUES ('2026-12-13', '2026-12-12 22:14:53', '2026-12-12 22:14:53.120');`),
		queries: []byte("-- name: read :one\nSELECT d, stamp, t FROM times"),
	}
	d := openTest(t, filepath.Join(t.TempDir(), "dates.db"), f)
	r, err := d.Query(t.Context(), "read", nil)
	const want = `{"d":"2026-12-13","stamp":"2026-12-12 22:14:53","t":"2026-12-12 22:14:53.120"}`
	if err != nil || len(r.Rows) != 1 || string(r.Rows[0]) != want {
		t.Fatalf("stored date text changed: %s, %v", r.Rows, err)
	}
}

func TestCurrentTimeDefaults(t *testing.T) {
	f := map[string][]byte{
		initial: []byte(`CREATE TABLE notes(body TEXT, created TIMESTAMP DEFAULT CURRENT_TIMESTAMP);`),
		queries: []byte(`-- name: save :exec
			INSERT INTO notes(body) VALUES('note');
			-- name: read :one
			SELECT length(created) AS ts, length(CURRENT_DATE) AS d, length(CURRENT_TIME) AS t FROM notes;`),
	}
	d := openTest(t, filepath.Join(t.TempDir(), "defaults.db"), f)
	if _, err := d.Execute(t.Context(), "save", nil); err != nil {
		t.Fatal(err)
	}
	r, err := d.Query(t.Context(), "read", nil)
	if err != nil || len(r.Rows) != 1 || string(r.Rows[0]) != `{"d":10,"t":8,"ts":19}` {
		t.Fatalf("timestamp defaults: %s, %v", r.Rows, err)
	}
}

func TestWatchScopes(t *testing.T) {
	for _, text := range []string{
		"-- scope: items\n-- name: lookup :one\nSELECT 1",
		"-- name: lookup :one\n-- scope: items :missing\nSELECT 1",
		"-- name: lookup :one\n-- scope: items :id extra\nSELECT :id",
		"-- name: lookup :one\n-- scope: items\n-- scope: other\nSELECT 1",
		"-- name: lookup :one\nSELECT 1\n-- scope: items",
	} {
		p := &program{ops: map[string]*operation{}}
		if err := p.parseOperations(text); err == nil {
			t.Errorf("accepted ambiguous scope %q", text)
		}
	}
	f := promptFiles()
	f[queries] = []byte(`-- name: lookup :one
 -- scope: items :id
 SELECT title FROM prompts WHERE id=:id;
 -- name: clear :exec
 -- scope: items
 DELETE FROM prompts;
 -- name: all :many
 SELECT '-- scope: private' AS literal;`)
	d := openTest(t, filepath.Join(t.TempDir(), "scope.db"), f)
	if d.Scope("clear", nil) != "items" || d.Scope("all", nil) != "" {
		t.Fatal("expected group and database scopes")
	}
	scope := func(v any) string { return d.Scope("lookup", map[string]any{"id": v}) }
	if scope(nil) != "items" || scope(false) != "items" || scope(1.5) != "items" || scope(1.0) != scope("1") || scope(1.0) == scope(2.0) {
		t.Fatal("expected opaque, canonical IDs and conservative non-ID fallback")
	}
}
