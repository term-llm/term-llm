package extensions

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ext "github.com/term-llm/term-llm/internal/extensions"
)

const (
	testQueries   = "database/queries.sql"
	testMigration = "database/migrations/001_initial.sql"
)

func useDatabase(f *fakeFetcher, query string) {
	withJS(f, "export function activate(){}")
	files := f.commits[f.head]
	files["extension.yaml"] = append(files["extension.yaml"], "database: true\n"...)
	files[testQueries] = []byte(query)
	files[testMigration] = []byte("CREATE TABLE notes (body TEXT);\n")
}

func TestInstallDatabaseNeedsAllowDBAndAcceptRiskSeparately(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	opts, _, f := newOptions(t, "", false)
	useDatabase(f, "SELECT 1;\n")
	opts.Yes = true
	ctx := context.Background()
	if err := opts.Install(ctx, "someone/notes"); err == nil || !strings.Contains(err.Error(), "--allow-db") {
		t.Fatalf("--yes accepted server SQL: %v", err)
	}
	f.commits[f.head][testQueries] = []byte("-- Mentions ATTACH for the static scan fixture\nSELECT 1;\n")
	opts.AllowDB = true
	if err := opts.Install(ctx, "someone/notes"); err == nil || !strings.Contains(err.Error(), "--accept-risk") {
		t.Fatalf("--allow-db bypassed the SQL static finding: %v", err)
	}
	opts.AcceptRisk = true
	if err := opts.Install(ctx, "someone/notes"); err != nil {
		t.Fatal(err)
	}
	reviewer := opts.Reviewer.(*fakeReviewer)
	in := reviewer.calls[len(reviewer.calls)-1]
	if !in.Manifest.Database || string(in.Files[testQueries]) != string(f.commits[f.head][testQueries]) || len(in.Files[testMigration]) == 0 {
		t.Fatalf("review did not see complete SQL: %v", in.Files)
	}
	m := ext.NewManager()
	if err := m.Reload(opts.Dir, []string{"notes"}, "config", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Database(m.Status().Generation, "notes"); !ok {
		t.Fatalf("explicitly approved SQL was not available after reload: %+v", m.Status())
	}
}

func TestUpdateDatabaseNeedsAllowDBAndAllowJSSeparately(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	opts, out, f := newOptions(t, "", false)
	opts.Yes = true
	ctx := context.Background()
	if err := opts.Install(ctx, "someone/notes"); err != nil {
		t.Fatal(err)
	}
	useDatabase(f, "SELECT 1;\n")
	in := &ext.Installer{Dir: opts.Dir, Fetcher: f}
	if changed, err := opts.updateOne(ctx, in, "notes"); changed || err == nil || !strings.Contains(err.Error(), "--allow-db") || !strings.Contains(err.Error(), "--allow-js") {
		t.Fatalf("update = %v, %v; wanted both consent flags", changed, err)
	}
	opts.AllowDB, opts.AllowJS = true, true
	if changed, err := opts.updateOne(ctx, in, "notes"); !changed || err != nil {
		t.Fatalf("update = %v, %v", changed, err)
	}
	files := f.commits[f.head]
	f.head = commitB
	f.commits[f.head] = files
	files[testQueries] = []byte("SELECT 2;\n")
	if changed, err := opts.updateOne(ctx, in, "notes"); !changed || err != nil {
		t.Fatalf("SQL-only update = %v, %v", changed, err)
	}
	reviewer := opts.Reviewer.(*fakeReviewer)
	review := reviewer.calls[len(reviewer.calls)-1]
	if !review.Update || review.Files["main.js"] != nil || string(review.Files[testQueries]) != "SELECT 2;\n" || len(review.Files[testMigration]) == 0 {
		t.Fatalf("SQL-only update review input = %+v", review)
	}
	out.Reset()
	if err := opts.Rollback("notes"); err != nil || !strings.Contains(out.String(), "not database contents") {
		t.Fatalf("missing code-only rollback warning: %s, %v", out, err)
	}
}

func TestApproveDBRequiresInteractiveConsentForEditedSQL(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	opts, out, f := newOptions(t, "", false)
	useDatabase(f, "SELECT 1;")
	opts.Yes, opts.AllowDB = true, true
	if err := opts.Install(context.Background(), "someone/notes"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.Dir, "notes", testQueries), []byte("SELECT 42;"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := opts.ApproveDatabase("notes"); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("approve-db accepted no terminal: %v", err)
	}
	opts.Interactive = true
	opts.In = bufio.NewReader(strings.NewReader("\n"))
	if err := opts.ApproveDatabase("notes"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "SELECT 42;") || !strings.Contains(out.String(), "Not approved.") {
		t.Fatalf("approve-db did not show the SQL and require consent:\n%s", out)
	}
	m := ext.NewManager()
	reload := func() string {
		t.Helper()
		if err := m.Reload(opts.Dir, []string{"notes"}, "config", false, "", ""); err != nil {
			t.Fatal(err)
		}
		return m.Status().Generation
	}
	if _, ok := m.Database(reload(), "notes"); ok {
		t.Fatal("declined SQL was approved")
	}
	opts.In = bufio.NewReader(strings.NewReader("yes\n"))
	if err := opts.ApproveDatabase("notes"); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Database(reload(), "notes"); !ok || string(got[testQueries]) != "SELECT 42;" {
		t.Fatal("explicit approval did not load edited SQL")
	}
}

func TestReviewPromptPrioritizesCompleteServerSQL(t *testing.T) {
	sql := "-- SQL begins\n" + strings.Repeat("\n", 60000) + "SELECT 123;\n\n"
	in := ReviewInput{
		Update:   true,
		Manifest: ext.Manifest{JS: "main.js", Database: true},
		Files: map[string][]byte{
			"main.js":     []byte(strings.Repeat("x", maxReviewBytes)),
			testQueries:   []byte(sql),
			testMigration: []byte("CREATE TABLE notes (body TEXT);\n"),
		},
		Previous: map[string][]byte{testQueries: []byte(sql + "-- previous SQL\n")},
	}
	prompt, omitted := buildReviewPrompt(in, maxReviewBytes)
	if !slices.Equal(omitted, []string{"main.js"}) || !strings.Contains(prompt, sql) || strings.Contains(prompt, "previous SQL") {
		t.Fatalf("review had missing or diffed SQL, omitted = %v", omitted)
	}
}
