package extensions

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ext "github.com/term-llm/term-llm/internal/extensions"
)

const (
	commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeFetcher struct {
	head    string
	commits map[string]map[string][]byte
	forked  map[string]bool
}

func (f *fakeFetcher) OnDefaultBranch(_ context.Context, _ ext.Source, commit string) (bool, error) {
	return !f.forked[commit], nil
}

func (f *fakeFetcher) ResolveCommit(context.Context, ext.Source) (string, error) { return f.head, nil }
func (f *fakeFetcher) Download(_ context.Context, _ ext.Source, commit string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for k, v := range f.commits[commit] {
		files[k] = append([]byte{}, v...)
	}
	return files, nil
}

func newOptions(t *testing.T, input string, interactive bool) (Options, *bytes.Buffer, *fakeFetcher) {
	t.Helper()
	f := &fakeFetcher{head: commitA, commits: map[string]map[string][]byte{
		commitA: {"extension.yaml": []byte("title: Glow\nformat_version: 1\ncss: style.css\n"), "style.css": []byte("a{}")},
		commitB: {"extension.yaml": []byte("title: Glow\nformat_version: 1\ncss: style.css\njs: main.js\n"), "style.css": []byte("a{}"), "main.js": []byte("export function activate(){}")},
	}}
	out := &bytes.Buffer{}
	// A fake reviewer by default, so no test reaches a real provider.
	return Options{Dir: filepath.Join(t.TempDir(), "extensions"), In: bufio.NewReader(strings.NewReader(input)), Out: out, Interactive: interactive, Fetcher: f, Reviewer: &fakeReviewer{review: &Review{Summary: "Looks fine.", Model: "fake"}}}, out, f
}

func TestInstallAsksAndDefaultsToNo(t *testing.T) {
	opts, out, _ := newOptions(t, "\n", true)
	if err := opts.Install(context.Background(), "someone/term-llm-glow"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Install glow? [y/N]") || !strings.Contains(out.String(), "Not installed.") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(opts.Dir, "glow")); !os.IsNotExist(err) {
		t.Fatalf("declined install wrote files: %v", err)
	}
}

func TestInstallWithoutTerminalNeedsYes(t *testing.T) {
	opts, _, _ := newOptions(t, "y\n", false)
	if err := opts.Install(context.Background(), "someone/glow"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("err = %v", err)
	}
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(opts.Dir, "glow", "style.css")); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateWarnsWhenJavaScriptIsAdded(t *testing.T) {
	// Accept the scan prompt's default, then approve the update.
	opts, out, f := newOptions(t, "\ny\n", true)
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	opts.Yes = false
	f.head = commitB
	out.Reset()
	if err := opts.Update(context.Background(), []string{"glow"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"+ main.js", "~ extension.yaml", "adds JavaScript", "change agent files", "allow JavaScript? [y/N]", "Updated glow", "Rescan files"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestUpdateAllAndListReportSources(t *testing.T) {
	opts, out, _ := newOptions(t, "", false)
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow@v1"); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(opts.Dir, "mine")
	if err := os.MkdirAll(local, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "extension.yaml"), []byte("title: Mine\nformat_version: 1\njs: main.js\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "main.js"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	opts.All = true
	if err := opts.Update(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "glow is up to date at aaaaaaa (v1)") {
		t.Fatalf("update output:\n%s", out)
	}
	out.Reset()
	if err := opts.List(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"someone/glow@v1 @ aaaaaaa", "mine", "local", "JavaScript", "CSS only"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("list missing %q:\n%s", want, out)
		}
	}
}

func TestResolveDirPrefersFlag(t *testing.T) {
	dir := t.TempDir()
	got, err := ResolveDir(dir)
	if err != nil || got != dir {
		t.Fatalf("ResolveDir = %q, %v", got, err)
	}
}

func TestYesDoesNotApproveNewJavaScript(t *testing.T) {
	opts, out, f := newOptions(t, "", false)
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	if err := opts.Update(context.Background(), []string{"glow"}); err == nil || !strings.Contains(out.String(), "--allow-js") {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
	opts.AllowJS = true
	out.Reset()
	if err := opts.Update(context.Background(), []string{"glow"}); err != nil || !strings.Contains(out.String(), "Updated glow") {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
}

func TestReviewStripsTerminalControlCharacters(t *testing.T) {
	opts, out, f := newOptions(t, "", false)
	f.commits[commitA]["extension.yaml"] = []byte("title: \"Glow\\e[1A\\e[2K\"\ndescription: \"safe\\u202e\"\nformat_version: 1\ncss: style.css\n")
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out.String(), 0x1b) || strings.ContainsRune(out.String(), 0x202e) {
		t.Fatalf("output kept control characters: %q", out.String())
	}
	if !strings.Contains(out.String(), "Glow[1A[2K (glow)") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestRemoveWarnsWhenConfigStillEnablesIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "term-llm"), 0755); err != nil {
		t.Fatal(err)
	}
	opts, out, _ := newOptions(t, "", false)
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "term-llm", "config.yaml"), []byte("serve:\n  extensions: [glow]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := opts.Remove("glow"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "serve.extensions in your config still lists glow") {
		t.Fatalf("output:\n%s", out)
	}
}
