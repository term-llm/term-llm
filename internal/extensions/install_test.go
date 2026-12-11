package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParseSource(t *testing.T) {
	cases := []struct {
		in   string
		want Source
		err  bool
	}{
		{in: "keegangeorge/term-llm-varnish", want: Source{Owner: "keegangeorge", Repo: "term-llm-varnish"}},
		{in: "term-llm/extensions/dracula@v1", want: Source{Owner: "term-llm", Repo: "extensions", Path: "dracula", Ref: "v1"}},
		{in: "owner/repo@feature/x", want: Source{Owner: "owner", Repo: "repo", Ref: "feature/x"}},
		{in: "https://github.com/owner/repo.git", want: Source{Owner: "owner", Repo: "repo"}},
		{in: "https://github.com/term-llm/extensions/tree/main/themes/dracula", want: Source{Owner: "term-llm", Repo: "extensions", Ref: "main", Path: "themes/dracula"}},
		{in: "https://github.com/owner/repo/blob/main/x", err: true},
		{in: "http://github.com/owner/repo", err: true},
		{in: "https://gitlab.com/owner/repo", err: true},
		{in: "owner", err: true},
		{in: "owner/repo/../x", err: true},
		{in: "owner/repo/.hidden", err: true},
		{in: "owner/repo@", err: true},
		{in: "owner/repo@a..b", err: true},
	}
	for _, tc := range cases {
		got, err := ParseSource(tc.in)
		if tc.err {
			if err == nil {
				t.Errorf("ParseSource(%q) = %+v, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", tc.in, got, err, tc.want)
		}
		if again, err := ParseSource(got.String()); err != nil || again != got {
			t.Errorf("round trip of %q gave %+v, %v", got.String(), again, err)
		}
	}
}

func TestSourceDefaultID(t *testing.T) {
	for in, want := range map[string]string{
		"keegangeorge/term-llm-varnish":   "varnish",
		"arpitjalan/term-llm-hacker":      "hacker",
		"term-llm/extensions/dracula":     "dracula",
		"someone/My_Theme.v2":             "my-theme-v2",
		"someone/term-llm-extension-glow": "glow",
	} {
		src, err := ParseSource(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := src.DefaultID(); got != want {
			t.Errorf("DefaultID(%q) = %q, want %q", in, got, want)
		}
	}
}

type tarEntry struct {
	name     string
	body     string
	typeflag byte
	link     string
}

func makeTarball(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: "owner-repo-abc123/" + e.name, Mode: 0644, Size: int64(len(e.body)), Typeflag: e.typeflag, Linkname: e.link}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const cssManifest = "title: Theme\nformat_version: 1\ncss: style.css\n"
const jsManifest = "title: Theme\nformat_version: 1\ncss: style.css\njs: main.js\n"

func TestExtractTarballKeepsOnlyExtensionFiles(t *testing.T) {
	archive := makeTarball(t,
		tarEntry{name: "README.md", body: "root readme"},
		tarEntry{name: "themes/dracula/extension.yaml", body: cssManifest},
		tarEntry{name: "themes/dracula/style.css", body: "body{}"},
		tarEntry{name: "themes/dracula/fonts/a.woff2", body: "font"},
		tarEntry{name: "themes/dracula/LICENSE", body: "MIT"},
		tarEntry{name: "themes/dracula/build.sh", body: "rm -rf /"},
		tarEntry{name: "themes/dracula/.github/workflows/x.css", body: "hidden"},
		tarEntry{name: "themes/dracula/node_modules/", typeflag: tar.TypeDir},
		tarEntry{name: "themes/dracula/notes.sh", typeflag: tar.TypeSymlink, link: "/etc/passwd"},
		tarEntry{name: "themes/other/style.css", body: "other"},
	)
	files, err := ExtractTarball(bytes.NewReader(archive), "themes/dracula")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"LICENSE", "extension.yaml", "fonts/a.woff2", "style.css"}
	if got := sortedKeys(files); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

func TestExtractTarballRejectsLinksToUsableFiles(t *testing.T) {
	archive := makeTarball(t,
		tarEntry{name: "extension.yaml", body: cssManifest},
		tarEntry{name: "style.css", typeflag: tar.TypeSymlink, link: "../../secret.css"},
	)
	if _, err := ExtractTarball(bytes.NewReader(archive), ""); err == nil || !strings.Contains(err.Error(), "links are not supported") {
		t.Fatalf("err = %v, want link rejection", err)
	}
}

func TestExtractTarballRequiresManifest(t *testing.T) {
	archive := makeTarball(t, tarEntry{name: "style.css", body: "body{}"})
	if _, err := ExtractTarball(bytes.NewReader(archive), ""); err == nil || !strings.Contains(err.Error(), "no extension.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestExtractTarballEnforcesFileLimit(t *testing.T) {
	entries := []tarEntry{{name: "extension.yaml", body: cssManifest}}
	for i := 0; i <= MaxFiles; i++ {
		entries = append(entries, tarEntry{name: fmt.Sprintf("a/%d.css", i), body: "x"})
	}
	if _, err := ExtractTarball(bytes.NewReader(makeTarball(t, entries...)), ""); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubFetcherResolvesAndDownloads(t *testing.T) {
	archive := makeTarball(t, tarEntry{name: "ext/extension.yaml", body: cssManifest}, tarEntry{name: "ext/style.css", body: "body{}"})
	var auth []string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/commits/main", func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.Header.Get("Accept") != "application/vnd.github.sha" {
			http.Error(w, "bad accept", http.StatusBadRequest)
			return
		}
		w.Write([]byte(commitA))
	})
	mux.HandleFunc("/repos/owner/repo/tarball/"+commitA, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/codeload/"+commitA, http.StatusFound)
	})
	mux.HandleFunc("/codeload/"+commitA, func(w http.ResponseWriter, r *http.Request) { w.Write(archive) })
	mux.HandleFunc("/repos/owner/missing/commits/HEAD", http.NotFound)
	server := httptest.NewServer(mux)
	defer server.Close()

	f := &GitHubFetcher{HTTP: server.Client(), BaseURL: server.URL, Token: "secret"}
	src := Source{Owner: "owner", Repo: "repo", Ref: "main", Path: "ext"}
	commit, err := f.ResolveCommit(context.Background(), src)
	if err != nil || commit != commitA {
		t.Fatalf("ResolveCommit = %q, %v", commit, err)
	}
	if auth[0] != "Bearer secret" {
		t.Fatalf("Authorization = %q", auth[0])
	}
	files, err := f.Download(context.Background(), src, commit)
	if err != nil {
		t.Fatal(err)
	}
	if string(files["style.css"]) != "body{}" {
		t.Fatalf("files = %v", sortedKeys(files))
	}
	if _, err := f.Download(context.Background(), src, "main"); err == nil {
		t.Fatal("Download accepted a non-SHA commit")
	}
	if _, err := f.ResolveCommit(context.Background(), Source{Owner: "owner", Repo: "missing"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing repo err = %v", err)
	}
}

// fakeFetcher serves fixed file sets per commit and resolves every ref to head.
// Commits listed in forked are not on the default branch.
type fakeFetcher struct {
	head    string
	commits map[string]map[string][]byte
	forked  map[string]bool
}

func (f *fakeFetcher) OnDefaultBranch(_ context.Context, _ Source, commit string) (bool, error) {
	return !f.forked[commit], nil
}

func (f *fakeFetcher) ResolveCommit(context.Context, Source) (string, error) { return f.head, nil }
func (f *fakeFetcher) Download(_ context.Context, _ Source, commit string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for k, v := range f.commits[commit] {
		files[k] = append([]byte{}, v...)
	}
	return files, nil
}

func newTestInstaller(t *testing.T) (*Installer, *fakeFetcher) {
	t.Helper()
	f := &fakeFetcher{head: commitA, commits: map[string]map[string][]byte{
		commitA: {"extension.yaml": []byte(cssManifest), "style.css": []byte("a{}"), "old.css": []byte("old")},
		commitB: {"extension.yaml": []byte(jsManifest), "style.css": []byte("b{}"), "main.js": []byte("export function activate(){}")},
	}}
	return &Installer{Dir: filepath.Join(t.TempDir(), "extensions"), Fetcher: f, Now: func() time.Time { return time.Unix(0, 0) }}, f
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallUpdateRollbackRemove(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)

	plan, err := in.PlanInstall(ctx, "someone/term-llm-glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.ID != "glow" || plan.HasJS || plan.Current != nil || plan.Manifest.Title != "Theme" {
		t.Fatalf("plan = %+v", plan)
	}
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(in.Dir, "glow", "style.css")); got != "a{}" {
		t.Fatalf("style.css = %q", got)
	}
	items, enabledKnown, err := in.List()
	if err != nil || len(items) != 1 || items[0].Enabled || enabledKnown || items[0].Installed.Commit != commitA {
		t.Fatalf("List = %+v, %v, %v", items, enabledKnown, err)
	}

	if _, err := in.PlanInstall(ctx, "someone/term-llm-glow", ""); err == nil || !strings.Contains(err.Error(), "extensions update glow") {
		t.Fatalf("reinstall err = %v", err)
	}

	same, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil || !same.UpToDate {
		t.Fatalf("update at same commit = %+v, %v", same, err)
	}

	f.head = commitB
	update, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if !update.AddsJS() {
		t.Fatal("update from CSS-only to JS should report AddsJS")
	}
	want := &Changes{Added: []string{"main.js"}, Removed: []string{"old.css"}, Changed: []string{"extension.yaml", "style.css"}}
	if !reflect.DeepEqual(update.Changes, want) {
		t.Fatalf("Changes = %+v, want %+v", update.Changes, want)
	}
	if err := in.Apply(update); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(in.Dir, "glow", "old.css")); !os.IsNotExist(err) {
		t.Fatalf("old.css survived the update: %v", err)
	}
	if got := readFile(t, filepath.Join(in.Dir, previousDir, "glow", "style.css")); got != "a{}" {
		t.Fatalf("previous style.css = %q", got)
	}

	restored, err := in.Rollback("glow")
	if err != nil || restored.Commit != commitA || restored.Previous.Commit != commitB {
		t.Fatalf("Rollback = %+v, %v", restored, err)
	}
	if got := readFile(t, filepath.Join(in.Dir, "glow", "style.css")); got != "a{}" {
		t.Fatalf("rolled back style.css = %q", got)
	}
	if again, err := in.Rollback("glow"); err != nil || again.Commit != commitB {
		t.Fatalf("second Rollback = %+v, %v", again, err)
	}

	settings, _ := SettingsBytes(nil, []string{"local", "glow"})
	if err := WriteSettings(in.Dir, settings); err != nil {
		t.Fatal(err)
	}
	removed, err := in.Remove("glow")
	if err != nil || !removed.WasEnabled || removed.InConfig {
		t.Fatalf("Remove = %+v, %v", removed, err)
	}
	data, _, _ := ReadSettings(in.Dir)
	parsed, _ := ParseSettings(data)
	if !reflect.DeepEqual(parsed.Enabled, []string{"local"}) {
		t.Fatalf("enabled after remove = %v", parsed.Enabled)
	}
	for _, p := range []string{"glow", previousDir + "/glow"} {
		if _, err := os.Stat(filepath.Join(in.Dir, p)); !os.IsNotExist(err) {
			t.Fatalf("%s survived remove: %v", p, err)
		}
	}
	if lock, _ := ReadLock(in.Dir); len(lock) != 0 {
		t.Fatalf("lock after remove = %v", lock)
	}
}

func TestInstallNeverTouchesHandMadeExtensions(t *testing.T) {
	in, _ := newTestInstaller(t)
	local := filepath.Join(in.Dir, "glow")
	if err := os.MkdirAll(local, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "extension.yaml"), []byte(cssManifest), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := in.PlanInstall(context.Background(), "someone/glow", ""); err == nil || !strings.Contains(err.Error(), "local extension") {
		t.Fatalf("install over local err = %v", err)
	}
	if _, err := in.PlanUpdate(context.Background(), "glow", ""); err == nil {
		t.Fatal("update of a hand-made extension succeeded")
	}
	if _, err := in.Remove("glow"); err == nil {
		t.Fatal("remove of a hand-made extension succeeded")
	}
	if _, err := os.Stat(filepath.Join(local, "extension.yaml")); err != nil {
		t.Fatalf("local extension was touched: %v", err)
	}
}

func TestApplyRejectsStalePlan(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	plan, _ := in.PlanInstall(ctx, "someone/glow", "")
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	first, _ := in.PlanUpdate(ctx, "glow", "")
	second, _ := in.PlanUpdate(ctx, "glow", "")
	if err := in.Apply(first); err != nil {
		t.Fatal(err)
	}
	if err := in.Apply(second); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("stale Apply err = %v", err)
	}
}

func TestPlanRejectsInvalidExtension(t *testing.T) {
	in, f := newTestInstaller(t)
	f.commits[commitA] = map[string][]byte{"extension.yaml": []byte("title: Broken\nformat_version: 1\ncss: missing.css\n")}
	if _, err := in.PlanInstall(context.Background(), "someone/broken", ""); err == nil || !strings.Contains(err.Error(), "missing.css") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(in.Dir, "broken")); !os.IsNotExist(err) {
		t.Fatalf("invalid extension was written: %v", err)
	}
}

func TestPlanInstallRejectsInvalidID(t *testing.T) {
	in, _ := newTestInstaller(t)
	if _, err := in.PlanInstall(context.Background(), "someone/glow", "Bad_ID"); err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("err = %v", err)
	}
}

func TestPlanInstallRefusesIDAlreadyEnabled(t *testing.T) {
	in, _ := newTestInstaller(t)
	settings, _ := SettingsBytes(nil, []string{"glow"})
	if err := WriteSettings(in.Dir, settings); err != nil {
		t.Fatal(err)
	}
	if _, err := in.PlanInstall(context.Background(), "someone/glow", ""); err == nil || !strings.Contains(err.Error(), "enabled list") {
		t.Fatalf("err = %v", err)
	}
	if _, err := in.PlanInstall(context.Background(), "someone/glow", "glow-two"); err != nil {
		t.Fatalf("install under another name: %v", err)
	}
}

func TestConfigEnabledListCountsWithoutSettingsFile(t *testing.T) {
	ctx := context.Background()
	in, _ := newTestInstaller(t)
	in.ConfigEnabled = []string{"glow"}
	if _, err := in.PlanInstall(ctx, "someone/glow", ""); err == nil || !strings.Contains(err.Error(), "serve.extensions") {
		t.Fatalf("err = %v", err)
	}
	plan, err := in.PlanInstall(ctx, "someone/glow", "other")
	if err != nil {
		t.Fatal(err)
	}
	// A config change while the prompt waits is caught when applying.
	in.ConfigEnabled = []string{"other"}
	if err := in.Apply(plan); err == nil || !strings.Contains(err.Error(), "enabled list") {
		t.Fatalf("Apply err = %v", err)
	}
	in.ConfigEnabled = nil
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
	in.ConfigEnabled = []string{"other"}
	removed, err := in.Remove("other")
	if err != nil || removed.WasEnabled || !removed.InConfig {
		t.Fatalf("Remove = %+v, %v", removed, err)
	}
}

func TestUpdateReportsDroppedLocalFiles(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	plan, _ := in.PlanInstall(ctx, "someone/glow", "")
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(in.Dir, "glow")
	for name, body := range map[string]string{"src/theme.ts": "x", ".git/HEAD": "ref", "style.css": "edited"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	f.head = commitB
	update, err := in.PlanUpdate(ctx, "glow", "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(update.Changes.Dropped, []string{".git/", "src/theme.ts"}) {
		t.Fatalf("Dropped = %v", update.Changes.Dropped)
	}
	if !reflect.DeepEqual(update.Changes.Changed, []string{"extension.yaml", "style.css"}) {
		t.Fatalf("Changed = %v", update.Changes.Changed)
	}
}

func TestApplyFailureKeepsRollbackCopy(t *testing.T) {
	ctx := context.Background()
	in, f := newTestInstaller(t)
	plan, _ := in.PlanInstall(ctx, "someone/glow", "")
	if err := in.Apply(plan); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	update, _ := in.PlanUpdate(ctx, "glow", "")
	if err := in.Apply(update); err != nil {
		t.Fatal(err)
	}
	f.head = commitA
	back, _ := in.PlanUpdate(ctx, "glow", "")
	saved := lockWriter
	lockWriter = func(*os.Root, map[string]*Installed) error { return errors.New("disk full") }
	defer func() { lockWriter = saved }()
	if err := in.Apply(back); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Apply err = %v", err)
	}
	if _, err := in.Rollback("glow"); err == nil {
		t.Fatal("Rollback succeeded with an unwritable lock")
	}
	if got := readFile(t, filepath.Join(in.Dir, "glow", "style.css")); got != "b{}" {
		t.Fatalf("installed style.css = %q after failed Apply", got)
	}
	if got := readFile(t, filepath.Join(in.Dir, previousDir, "glow", "style.css")); got != "a{}" {
		t.Fatalf("rollback copy = %q after failed Apply", got)
	}
}

func TestReadLockRejectsTamperedRecords(t *testing.T) {
	dir := t.TempDir()
	bad := `{"version":1,"extensions":{"glow":{"source":{"owner":"o","repo":"r","path":"../x"},"commit":"` + commitA + `"}}}`
	if err := os.WriteFile(filepath.Join(dir, LockFile), []byte(bad), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLock(dir); err == nil {
		t.Fatal("ReadLock accepted a traversal path")
	}
}

func TestExtractTarballRejectsControlCharacters(t *testing.T) {
	archive := makeTarball(t, tarEntry{name: "extension.yaml", body: cssManifest}, tarEntry{name: "a\x1b[2Kb.css", body: "x"})
	archive = makeTarball(t, tarEntry{name: "extension.yaml", body: cssManifest}, tarEntry{name: "a\x1b[2Kb.css", body: "x"})
	_ = archive
	evil := makeTarball(t, tarEntry{name: "extension.yaml", body: cssManifest}, tarEntry{name: "a" + string(rune(0x1b)) + "[2Kb.css", body: "x"})
	if _, err := ExtractTarball(bytes.NewReader(evil), ""); err == nil || !strings.Contains(err.Error(), "control characters") {
		t.Fatalf("err = %v", err)
	}
}

func TestNewGitHubFetcherRefusesTokenOverPlainHTTP(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "secret")
	t.Setenv("GITHUB_API_URL", "http://example.com")
	if _, err := NewGitHubFetcher(); err == nil || !strings.Contains(err.Error(), "plain HTTP") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("GITHUB_API_URL", "http://127.0.0.1:9999")
	if _, err := NewGitHubFetcher(); err != nil {
		t.Fatalf("loopback: %v", err)
	}
}
