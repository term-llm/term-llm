package extensions

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const initialSQL = "database/migrations/001_Initial-A.sql"

func databaseFixture(query string) map[string][]byte {
	return map[string][]byte{
		"extension.yaml": []byte("title: Notes\nformat_version: 1\njs: main.js\ndatabase: true\n"),
		"main.js":        []byte("export function activate(){}"),
		queriesPath:      []byte(query),
		initialSQL:       []byte("CREATE TABLE notes (body TEXT);\n"),
	}
}

func writeLocalFiles(t *testing.T, dir, id string, files map[string][]byte) {
	t.Helper()
	for name, b := range files {
		file := filepath.Join(dir, id, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDatabaseLayoutValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string][]byte)
		want   string
	}{
		{"requires JS", func(f map[string][]byte) { f["extension.yaml"] = []byte(cssManifest + "database: true\n") }, "requires a js entry"},
		{"undeclared", func(f map[string][]byte) {
			f["extension.yaml"] = []byte("title: Notes\nformat_version: 1\njs: main.js\n")
		}, "files require database: true"},
		{"no queries", func(f map[string][]byte) { delete(f, queriesPath) }, "requires database/queries.sql"},
		{"no first migration", func(f map[string][]byte) {
			delete(f, initialSQL)
			f[migrationsDir+"/002_later.sql"] = []byte("wrong sequence for initial")
		}, "requires database/migrations/001_"},
		{"wrong name", func(f map[string][]byte) { f[migrationsDir+"/002_.sql"] = []byte("bad name") }, "unexpected database path"},
		{"zero migration", func(f map[string][]byte) { f[migrationsDir+"/000_zero.sql"] = []byte("zero") }, "unexpected database path"},
		{"private assets", func(f map[string][]byte) { f["database/private.json"] = []byte("{}") }, "unexpected database path"},
		{"non-text", func(f map[string][]byte) { f[queriesPath] = []byte{0xff, 0} }, "UTF-8 text"},
		{"total bytes", func(f map[string][]byte) { f[queriesPath] = bytes.Repeat([]byte{' '}, maxDatabaseBytes) }, "exceed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := databaseFixture("not parsed here")
			tc.change(files)
			if _, _, err := inspectFiles(files); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("plan validation: %v; want %s", err, tc.want)
			}
			dir := t.TempDir()
			writeLocalFiles(t, dir, "notes", files)
			m := NewManager()
			if err := m.Reload(dir, []string{"notes"}, "config", false, "", ""); err != nil {
				t.Fatal(err)
			}
			if got := m.Status().Entries[0].Error; !strings.Contains(got, tc.want) {
				t.Fatalf("snapshot validation: %s; want %s", got, tc.want)
			}
		})
	}
}

func TestExtractTarballKeepsOnlyDatabaseProgram(t *testing.T) {
	entries := []tarEntry{
		{name: "extension.yaml", body: string(databaseFixture("")["extension.yaml"])},
		{name: "main.js", body: "export function activate(){}"},
		{name: "database/", typeflag: tar.TypeDir},
		{name: "unrelated.sql", body: "not extension SQL"},
		{name: queriesPath, body: "SELECT 1;"},
		{name: initialSQL, body: "CREATE TABLE notes (body TEXT);"},
	}
	files, err := ExtractTarball(bytes.NewReader(makeTarball(t, entries...)), "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sortedKeys(files), []string{initialSQL, queriesPath, "extension.yaml", "main.js"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	for _, e := range []tarEntry{
		{name: "database/migrations/nested/002_bad.sql", body: "bad"},
		{name: "database/./migrations/002_bad.sql", body: "not a canonical path"},
		{name: queriesPath, body: "duplicate"},
		{name: migrationsDir + "/002_big.sql", body: strings.Repeat(" ", maxDatabaseBytes)},
		{name: migrationsDir + "/002_link.sql", typeflag: tar.TypeSymlink, link: "../../main.js"},
	} {
		if _, err := ExtractTarball(bytes.NewReader(makeTarball(t, append(entries, e)...)), ""); err == nil {
			t.Fatalf("accepted archive with invalid SQL entry: %s", e.name)
		}
	}
}

func TestDatabaseSnapshotNeedsExactLocalApproval(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	before, after := "SELECT 'server-only fixture';\n", "SELECT 'changed on disk';\n"
	writeLocalFiles(t, dir, "notes", databaseFixture(before))
	m := NewManager()
	reload := func(root string, ids []string, disabled bool) Snapshot {
		t.Helper()
		if err := m.Reload(root, ids, "config", disabled, "", ""); err != nil {
			t.Fatal(err)
		}
		return m.Status()
	}
	unapproved := reload(dir, []string{"notes"}, false)
	if !strings.Contains(unapproved.Entries[0].Error, "term-llm extensions approve-db notes --dir ") {
		t.Fatalf("missing approval command: %+v", unapproved)
	}
	if _, ok := m.Asset(unapproved.Generation, "notes/main.js"); ok {
		t.Fatal("unapproved extension loaded")
	}
	if _, ok := m.Database(unapproved.Generation, "notes"); ok {
		t.Fatal("unapproved SQL loaded")
	}

	ok, err := ApproveDatabase(dir, "notes", func(digest string, files map[string][]byte) (bool, error) {
		if digest != ContentHash(files) || string(files[queriesPath]) != before {
			t.Fatalf("did not present the captured SQL: %s %v", digest, sortedKeys(files))
		}
		writeLocalFiles(t, dir, "notes", map[string][]byte{queriesPath: []byte(after)})
		return true, nil
	})
	if err != nil || !ok {
		t.Fatalf("approval = %v, %v", ok, err)
	}
	if s := reload(dir, []string{"notes"}, false); s.Entries[0].Error == "" {
		t.Fatal("local edit during approval inherited approval")
	}
	writeLocalFiles(t, dir, "notes", map[string][]byte{queriesPath: []byte(before)})
	s := reload(dir, []string{"notes"}, false)
	program, ok := m.Database(s.Generation, "notes")
	if !ok || string(program[queriesPath]) != before || len(program) != 2 {
		t.Fatalf("approved program = %v, %v (%+v)", sortedKeys(program), ok, s)
	}
	if _, ok := m.Asset(s.Generation, "notes/main.js"); !ok {
		t.Fatal("approved JS is missing")
	}
	for name := range program {
		if _, ok := m.Asset(s.Generation, "notes/"+name); ok {
			t.Fatalf("private SQL %s served as an asset", name)
		}
	}
	data, err := json.Marshal(s)
	if err != nil || bytes.Contains(data, []byte("server-only fixture")) || bytes.Contains(data, []byte(queriesPath)) || !bytes.Contains(data, []byte(`"database":true`)) {
		t.Fatalf("status JSON = %s, %v", data, err)
	}
	program[queriesPath][0] = 'X'
	delete(program, initialSQL)
	writeLocalFiles(t, dir, "notes", map[string][]byte{queriesPath: []byte(after)})
	if got, _ := m.Database(s.Generation, "notes"); len(got) != 2 || string(got[queriesPath]) != before {
		t.Fatal("callers or on-disk edits mutated the active snapshot")
	}
	if s2 := reload(dir, []string{"notes"}, false); s2.Entries[0].Error == "" {
		t.Fatal("modified SQL loaded before reapproval")
	}
	if _, ok := m.Database(s.Generation, "notes"); ok {
		t.Fatal("old generation served")
	}
	approveLocalDatabase(t, dir, "notes")
	s2 := reload(dir, []string{"notes"}, false)
	if got, ok := m.Database(s2.Generation, "notes"); !ok || string(got[queriesPath]) != after || s.Generation == s2.Generation {
		t.Fatal("approved SQL-only edit did not create a new generation")
	}
	for _, disabled := range []bool{false, true} {
		s := reload(dir, nil, disabled)
		if _, ok := m.Database(s.Generation, "notes"); ok {
			t.Fatal("disabled SQL loaded")
		}
	}
	other := t.TempDir()
	writeLocalFiles(t, other, "notes", databaseFixture(after))
	writeLocalFiles(t, dir, "other", databaseFixture(after))
	if reload(other, []string{"notes"}, false).Entries[0].Error == "" || reload(dir, []string{"other"}, false).Entries[1].Error == "" {
		t.Fatal("approval was not bound to its root and ID")
	}
}

func TestInstallApprovalPersistsAcrossRollback(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx := context.Background()
	in, f := newTestInstaller(t)
	f.commits[commitA] = databaseFixture("SELECT 1;")
	f.commits[commitB] = databaseFixture("SELECT 2;")
	plan, err := in.PlanInstall(ctx, "someone/notes", "notes")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Apply(plan); err == nil {
		t.Fatal("Apply accepted an unapproved database plan")
	}
	files := maps.Clone(plan.files)
	plan.files[queriesPath] = []byte("not the reviewed SQL")
	if err := in.ApplyWithDatabaseApproval(plan); err == nil || !strings.Contains(err.Error(), "changed since the plan was reviewed") {
		t.Fatalf("modified staged files: %v", err)
	}
	plan.files = files
	if err := in.ApplyWithDatabaseApproval(plan); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	plan, err = in.PlanUpdate(ctx, "notes", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Changes.Changed, []string{queriesPath}) || len(plan.Changes.Dropped) != 0 {
		t.Fatalf("update didn't track installed SQL: %+v", plan.Changes)
	}
	if err := in.ApplyWithDatabaseApproval(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Rollback("notes"); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	if err := m.Reload(in.Dir, []string{"notes"}, "config", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Database(m.Status().Generation, "notes"); !ok || string(got[queriesPath]) != "SELECT 1;" {
		t.Fatalf("approved prior version was not restored: %+v", m.Status())
	}
}

func TestDatabaseApprovalsAndDataCannotBeInsideBuilderRoot(t *testing.T) {
	for _, name := range []string{"extension-approvals", "extension-data"} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			t.Setenv("XDG_DATA_HOME", data)
			if err := CheckDatabaseApprovalDirectory(data); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("accepted a root containing %s: %v", name, err)
			}
			store := filepath.Join(data, "term-llm", name)
			if err := CheckDatabaseApprovalDirectory(filepath.Join(store, "subdir")); err == nil {
				t.Fatalf("accepted a root inside %s", name)
			}
			if err := os.MkdirAll(filepath.Dir(store), 0755); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			hidden := filepath.Join(dir, ".hidden")
			if err := os.Mkdir(hidden, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(hidden, store); err != nil {
				t.Fatal(err)
			}
			if err := CheckDatabaseApprovalDirectory(dir); err == nil {
				t.Fatalf("accepted symlinked %s inside the builder root", name)
			}
			if err := CheckDatabaseApprovalDirectory(t.TempDir()); err != nil {
				t.Fatalf("rejected a separate builder root: %v", err)
			}
			writeLocalFiles(t, dir, "notes", databaseFixture("SELECT 1;"))
			if ok, err := ApproveDatabase(dir, "notes", func(string, map[string][]byte) (bool, error) {
				t.Fatal("overlapping root reached consent prompt")
				return true, nil
			}); err == nil || ok {
				t.Fatalf("overlapping root approved: %v, %v", ok, err)
			}
		})
	}
}

func approveLocalDatabase(t *testing.T, dir, id string) {
	t.Helper()
	if ok, err := ApproveDatabase(dir, id, func(string, map[string][]byte) (bool, error) { return true, nil }); err != nil || !ok {
		t.Fatalf("approve %s = %v, %v", id, ok, err)
	}
}
