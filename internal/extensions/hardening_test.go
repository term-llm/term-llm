package extensions

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOfficialRequiresCommitOnDefaultBranch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		source     string
		forked     bool
		official   bool
		unverified string
	}{
		{name: "default branch", source: "term-llm/extensions/glow", official: true},
		{name: "fork commit", source: "term-llm/extensions/glow", forked: true, unverified: "may come from a fork"},
		{name: "community", source: "someone/glow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, f := newTestInstaller(t)
			f.forked = map[string]bool{commitA: tc.forked}
			plan, err := in.PlanInstall(ctx, tc.source, "")
			if err != nil {
				t.Fatal(err)
			}
			if plan.Official != tc.official || !strings.Contains(plan.OfficialUnverified, tc.unverified) || (tc.unverified == "" && plan.OfficialUnverified != "") {
				t.Fatalf("Official = %v, OfficialUnverified = %q", plan.Official, plan.OfficialUnverified)
			}
		})
	}
}

func TestGitHubFetcherOnDefaultBranch(t *testing.T) {
	var status string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/term-llm/extensions/compare/HEAD..."+commitA, func(w http.ResponseWriter, r *http.Request) {
		// The commits and file list come after the status; a large tail
		// must not be needed to answer.
		body := `{"url":"x","base_commit":{"sha":"` + commitB + `","commit":{"message":"m"}},"merge_base_commit":{}`
		if status != "" {
			body += `,"status":"` + status + `"`
		}
		w.Write([]byte(body + `,"files":[` + strings.Repeat(`{"filename":"f"},`, 10) + `{}]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	f := &GitHubFetcher{HTTP: server.Client(), BaseURL: server.URL}
	src := Source{Owner: "term-llm", Repo: "extensions"}
	for _, tc := range []struct {
		status string
		want   bool
		err    bool
	}{
		{status: "behind", want: true},
		{status: "identical", want: true},
		{status: "diverged"},
		{status: "ahead"},
		{status: "", err: true},
	} {
		status = tc.status
		got, err := f.OnDefaultBranch(context.Background(), src, commitA)
		if got != tc.want || (err != nil) != tc.err {
			t.Errorf("status %q: got %v, %v", tc.status, got, err)
		}
	}
	if _, err := f.OnDefaultBranch(context.Background(), src, "main"); err == nil {
		t.Fatal("OnDefaultBranch accepted a non-SHA commit")
	}
}

func installGlow(t *testing.T, in *Installer) {
	t.Helper()
	plan, err := in.PlanInstall(context.Background(), "someone/glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
}

func writeExtFile(t *testing.T, in *Installer, name, body string) {
	t.Helper()
	p := filepath.Join(in.Dir, "glow", name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateReportsLocalEdits(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	installGlow(t, in)
	if lock, _ := ReadLock(in.Dir); len(lock["glow"].Files) != 3 {
		t.Fatalf("lock Files = %v", lock["glow"].Files)
	}
	f.head = commitB
	clean, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil || clean.OverwritesLocalEdits() {
		t.Fatalf("unedited update = %+v, %v", clean.Changes, err)
	}

	writeExtFile(t, in, "old.css", "edited")       // the update removes it
	writeExtFile(t, in, "notes.md", "mine")        // added locally
	writeExtFile(t, in, "style.css", "b{}")        // already matches the update
	writeExtFile(t, in, "build/out.bin", "binary") // not an extension file
	update, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"notes.md", "old.css"}; !reflect.DeepEqual(update.Changes.Edited, want) || update.Changes.EditedUnknown {
		t.Fatalf("Edited = %v (unknown %v), want %v", update.Changes.Edited, update.Changes.EditedUnknown, want)
	}
	if !update.OverwritesLocalEdits() {
		t.Fatal("OverwritesLocalEdits = false")
	}
}

func TestUpdateDetectsEditsUnderLegacyRecords(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	installGlow(t, in)
	// Records written before per-file hashes carry only the content hash.
	lockPath := filepath.Join(in.Dir, LockFile)
	var doc map[string]any
	if err := json.Unmarshal([]byte(readFile(t, lockPath)), &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["extensions"].(map[string]any)["glow"].(map[string]any), "files")
	data, _ := json.Marshal(doc)
	if err := os.WriteFile(lockPath, data, 0644); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	if plan, err := in.PlanUpdate(ctx, "glow", ""); err != nil || plan.OverwritesLocalEdits() {
		t.Fatalf("unedited legacy update = %+v, %v", plan.Changes, err)
	}
	writeExtFile(t, in, "style.css", "edited")
	plan, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil || !plan.Changes.EditedUnknown || len(plan.Changes.Edited) != 0 {
		t.Fatalf("edited legacy update = %+v, %v", plan.Changes, err)
	}
}

// snapshotDir copies dir as a crash at that moment would leave it.
func snapshotDir(t *testing.T, dir string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "crashed")
	if err := os.CopyFS(dst, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestRecoveryAfterCrash(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lockWritten crashes after the lock file records the update.
		lockWritten bool
		want        string
		wantCommit  string
	}{
		{name: "before the lock is written", want: "a{}", wantCommit: commitA},
		{name: "after the lock is written", lockWritten: true, want: "b{}", wantCommit: commitB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			in, f := newTestInstaller(t)
			installGlow(t, in)
			f.head = commitB
			update, err := in.PlanUpdate(ctx, "glow", "")
			if err != nil {
				t.Fatal(err)
			}
			var crashed string
			saved := lockWriter
			t.Cleanup(func() { lockWriter = saved })
			lockWriter = func(root *os.Root, lock map[string]*Installed) error {
				if tc.lockWritten {
					if err := writeLock(root, lock); err != nil {
						return err
					}
				}
				crashed = snapshotDir(t, in.Dir)
				return errors.New("crash")
			}
			err = in.Apply(update)
			lockWriter = saved
			if err == nil {
				t.Fatal("Apply succeeded through a crash")
			}

			after := &Installer{Dir: crashed, Fetcher: f, Now: in.Now}
			if _, err := os.Stat(filepath.Join(crashed, journalFile)); err != nil {
				t.Fatalf("crash left no journal: %v", err)
			}
			if err := after.recoverInterrupted(); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, filepath.Join(crashed, "glow", "style.css")); got != tc.want {
				t.Fatalf("style.css = %q, want %q", got, tc.want)
			}
			lock, err := ReadLock(crashed)
			if err != nil || lock["glow"].Commit != tc.wantCommit {
				t.Fatalf("lock = %+v, %v", lock["glow"], err)
			}
			entries, _ := os.ReadDir(crashed)
			for _, e := range entries {
				if n := e.Name(); strings.HasPrefix(n, ".staging-") || strings.HasPrefix(n, ".discard-") || n == journalFile {
					t.Fatalf("recovery left %s", n)
				}
			}
			if tc.lockWritten {
				if got := readFile(t, filepath.Join(crashed, previousDir, "glow", "style.css")); got != "a{}" {
					t.Fatalf("rollback copy = %q", got)
				}
			} else if _, err := os.Stat(filepath.Join(crashed, previousDir, "glow")); !os.IsNotExist(err) {
				t.Fatalf("undone update left a rollback copy: %v", err)
			}
		})
	}
}

func TestRecoverySweepsOnlyItsOwnLeftovers(t *testing.T) {
	in, _ := newTestInstaller(t)
	installGlow(t, in)
	ours := []string{".staging-glow-0123456789abcdef"}
	// An installer from before journals left its rollback copy in a discard
	// directory when interrupted, so unjournaled ones are kept.
	theirs := []string{".staging-backup", ".discard-glow-fedcba9876543210"}
	for _, dir := range append(append([]string{}, ours...), theirs...) {
		if err := os.MkdirAll(filepath.Join(in.Dir, dir, "x"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	tmp := ".extensions.lock.json-0123456789abcdef.tmp"
	if err := os.WriteFile(filepath.Join(in.Dir, tmp), []byte("{"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := in.PlanUpdate(context.Background(), "glow", ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(ours, tmp) {
		if _, err := os.Stat(filepath.Join(in.Dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s survived: %v", name, err)
		}
	}
	for _, name := range theirs {
		if _, err := os.Stat(filepath.Join(in.Dir, name)); err != nil {
			t.Fatalf("%s was deleted: %v", name, err)
		}
	}
}

func TestRecoveryRejectsJournalNamingOtherPaths(t *testing.T) {
	in, _ := newTestInstaller(t)
	installGlow(t, in)
	for _, j := range []journal{
		{ID: "glow", Staging: "other"},
		{ID: "glow", Steps: [][2]string{{"other", ".discard-glow-0123456789abcdef"}}},
		{ID: "glow", Steps: [][2]string{{"glow", ".discard-glow-x/../other"}}},
		{ID: "../x"},
	} {
		data, _ := json.Marshal(j)
		if err := os.WriteFile(filepath.Join(in.Dir, journalFile), data, 0644); err != nil {
			t.Fatal(err)
		}
		if err := in.recoverInterrupted(); err == nil || !strings.Contains(err.Error(), "not a valid change record") {
			t.Fatalf("journal %+v: err = %v", j, err)
		}
	}
}

type crashed struct{}

// runUntilCrash runs op and stops it at crash point n, returning a copy of
// dir as the crash left it, or "" when op finished first.
func runUntilCrash(t *testing.T, dir string, n int, op func()) (snapshot string) {
	t.Helper()
	count := 0
	crashPoint = func() {
		if count++; count == n {
			crashPoint = nil
			snapshot = snapshotDir(t, dir)
			panic(crashed{})
		}
	}
	defer func() {
		crashPoint = nil
		if r := recover(); r != nil {
			if _, ok := r.(crashed); !ok {
				panic(r)
			}
		}
	}()
	op()
	return snapshot
}

// checkConsistent asserts the lock file describes what is on disk, with no
// change in progress.
func checkConsistent(t *testing.T, dir, id string) {
	t.Helper()
	lock, err := ReadLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if n := e.Name(); n == journalFile || leftover.MatchString(n) || strings.HasPrefix(n, ".rollback-") || strings.HasPrefix(n, ".discard-") {
			t.Fatalf("recovery left %s", n)
		}
	}
	matches := func(where string, want *Installed) {
		t.Helper()
		installed, _, err := readInstalled(root, where)
		if err != nil {
			t.Fatal(err)
		}
		if want == nil {
			if len(installed) != 0 {
				t.Fatalf("%s holds files the lock does not record", where)
			}
			return
		}
		got := map[string]string{}
		for name, sum := range installed {
			got[name] = hex.EncodeToString(sum[:])
		}
		if !reflect.DeepEqual(got, want.Files) {
			t.Fatalf("%s holds %v, lock records %v (commit %s)", where, got, want.Files, want.Commit)
		}
	}
	entry := lock[id]
	matches(id, entry)
	if entry != nil {
		matches(previousDir+"/"+id, entry.Previous)
	}
}

func TestEveryCrashPointRecovers(t *testing.T) {
	ctx := context.Background()
	updated := func(t *testing.T) (*Installer, *fakeFetcher) {
		in, f := newTestInstaller(t)
		installGlow(t, in)
		f.head = commitB
		plan, err := in.PlanUpdate(ctx, "glow", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := in.Apply(plan); err != nil {
			t.Fatal(err)
		}
		return in, f
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Installer, func())
	}{
		{"install", func(t *testing.T) (*Installer, func()) {
			in, _ := newTestInstaller(t)
			plan, err := in.PlanInstall(ctx, "someone/glow", "")
			if err != nil {
				t.Fatal(err)
			}
			return in, func() { _ = in.Apply(plan) }
		}},
		{"update", func(t *testing.T) (*Installer, func()) {
			in, f := updated(t)
			f.head = commitA
			plan, err := in.PlanUpdate(ctx, "glow", "")
			if err != nil {
				t.Fatal(err)
			}
			return in, func() { _ = in.Apply(plan) }
		}},
		{"rollback", func(t *testing.T) (*Installer, func()) {
			in, _ := updated(t)
			return in, func() { _, _ = in.Rollback("glow") }
		}},
		{"remove", func(t *testing.T) (*Installer, func()) {
			in, _ := updated(t)
			return in, func() { _, _ = in.Remove("glow") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for n := 1; ; n++ {
				in, op := tc.setup(t)
				crashedDir := runUntilCrash(t, in.Dir, n, op)
				if crashedDir == "" {
					checkConsistent(t, in.Dir, "glow")
					if n < 3 {
						t.Fatalf("only %d crash points", n-1)
					}
					return
				}
				// Recovery itself can be interrupted at any of its own points.
				for m := 1; ; m++ {
					again := snapshotDir(t, crashedDir)
					recovering := &Installer{Dir: again}
					interrupted := runUntilCrash(t, again, m, func() { _ = recovering.recoverInterrupted() })
					if interrupted == "" {
						break
					}
					if err := (&Installer{Dir: interrupted}).recoverInterrupted(); err != nil {
						t.Fatalf("crash %d, recovery crash %d: %v", n, m, err)
					}
					checkConsistent(t, interrupted, "glow")
				}
				if err := (&Installer{Dir: crashedDir}).recoverInterrupted(); err != nil {
					t.Fatalf("crash %d: %v", n, err)
				}
				checkConsistent(t, crashedDir, "glow")
			}
		})
	}
}

func TestOfficialCheckRefusesRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/term-llm/moved/compare/HEAD..."+commitA, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/repositories/42/compare/HEAD..."+commitA, http.StatusMovedPermanently)
	})
	mux.HandleFunc("/repositories/42/compare/HEAD..."+commitA, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"identical"}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	f := &GitHubFetcher{HTTP: server.Client(), BaseURL: server.URL}
	if ok, err := f.OnDefaultBranch(context.Background(), Source{Owner: "term-llm", Repo: "moved"}, commitA); ok || err == nil {
		t.Fatalf("redirected check = %v, %v; want an error", ok, err)
	}
}

func TestUpdateRefusesFilesChangedAfterPlanning(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	installGlow(t, in)
	f.head = commitB
	update, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil || update.OverwritesLocalEdits() {
		t.Fatalf("plan = %+v, %v", update, err)
	}
	writeExtFile(t, in, "style.css", "edited after review")
	if err := in.Apply(update); err == nil || !strings.Contains(err.Error(), "changed since this was planned") {
		t.Fatalf("Apply err = %v", err)
	}
	if got := readFile(t, filepath.Join(in.Dir, "glow", "style.css")); got != "edited after review" {
		t.Fatalf("style.css = %q", got)
	}
}

func TestUpdateReportsLocalDeletions(t *testing.T) {
	in, f := newTestInstaller(t)
	installGlow(t, in)
	if err := os.Remove(filepath.Join(in.Dir, "glow", "style.css")); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	plan, err := in.PlanUpdate(context.Background(), "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.Changes.Edited, []string{"style.css"}) {
		t.Fatalf("Edited = %v", plan.Changes.Edited)
	}
}

func TestChangesWaitForTheDirectoryLock(t *testing.T) {
	in, f := newTestInstaller(t)
	installGlow(t, in)
	f.head = commitB
	update, err := in.PlanUpdate(context.Background(), "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := LockDir(in.Dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- in.Apply(update) }()
	select {
	case err := <-done:
		t.Fatalf("Apply finished while another process held the lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUndoStopsWhenBothCopiesExist(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	installGlow(t, in)
	f.head = commitB
	update, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	// Crash once the installed copy is moved aside.
	crashedDir := runUntilCrash(t, in.Dir, 2, func() { _ = in.Apply(update) })
	if crashedDir == "" {
		t.Fatal("Apply finished before the crash point")
	}
	if _, err := os.Stat(filepath.Join(crashedDir, previousDir, "glow")); err != nil {
		t.Fatalf("crash point did not move glow aside: %v", err)
	}
	// Something recreates the extension before recovery runs.
	if err := os.MkdirAll(filepath.Join(crashedDir, "glow"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crashedDir, "glow", "new.css"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	after := &Installer{Dir: crashedDir}
	if err := after.recoverInterrupted(); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("recovery err = %v", err)
	}
	for _, p := range []string{journalFile, previousDir + "/glow/style.css", "glow/new.css"} {
		if _, err := os.Stat(filepath.Join(crashedDir, p)); err != nil {
			t.Fatalf("%s lost: %v", p, err)
		}
	}
}

func TestReadersFallBackWhenTheLockCannotBeTaken(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "extensions")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
	ran := false
	if err := WithDirLock(dir, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("read-only directory: ran = %v, err = %v", ran, err)
	}
}
