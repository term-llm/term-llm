package extensions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForkCommitInOfficialRepoIsReviewed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		forked bool
		want   int
	}{
		{name: "on the default branch", want: 0},
		{name: "from a fork", forked: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, out, f := newOptions(t, "", false)
			opts.Yes = true
			withJS(f, "export function activate(){}")
			f.forked = map[string]bool{jsCommit: tc.forked}
			if err := opts.Install(context.Background(), "term-llm/term-llm/examples/glow"); err != nil {
				t.Fatal(err)
			}
			if n := len(opts.Reviewer.(*fakeReviewer).calls); n != tc.want {
				t.Fatalf("reviewer called %d times, want %d\n%s", n, tc.want, out)
			}
			if tc.forked != strings.Contains(out.String(), "Publisher:  unverified") {
				t.Fatalf("publisher line wrong:\n%s", out)
			}
		})
	}
}

func TestIncompleteReviewNeedsAcceptRisk(t *testing.T) {
	opts, out, f := newOptions(t, "", false)
	withJS(f, "export function activate(){}")
	opts.Yes = true
	opts.Reviewer = &fakeReviewer{review: &Review{Summary: "Looks fine.", Model: "fake", Incomplete: true}}
	if err := opts.Install(context.Background(), "someone/glow"); err == nil || !strings.Contains(err.Error(), "--accept-risk") {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(opts.Dir, "glow")); !os.IsNotExist(err) {
		t.Fatal("install proceeded on an incomplete review")
	}
	opts.AcceptRisk = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitReviewRequestFailsWhenUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scan     string
		provider string
	}{
		{name: "--scan", scan: ScanAlways},
		{name: "--provider", provider: "typo:model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, out, f := newOptions(t, "", false)
			withJS(f, "export function activate(){}")
			opts.Yes, opts.Scan, opts.Provider = true, tc.scan, tc.provider
			opts.Reviewer = &fakeReviewer{err: fmt.Errorf("%w: unknown provider", errReviewUnavailable)}
			err := opts.Install(context.Background(), "someone/glow")
			if err == nil || !strings.Contains(err.Error(), "unknown provider") || !strings.Contains(err.Error(), "--no-scan") {
				t.Fatalf("err = %v, output:\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(opts.Dir, "glow")); !os.IsNotExist(err) {
				t.Fatal("install proceeded without the requested review")
			}
		})
	}
}

func TestUpdateOverLocalEditsNeedsOverwriteLocal(t *testing.T) {
	opts, out, f := newOptions(t, "", false)
	opts.Yes = true
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	style := filepath.Join(opts.Dir, "glow", "style.css")
	if err := os.WriteFile(style, []byte("mine{}"), 0644); err != nil {
		t.Fatal(err)
	}
	f.head = commitB
	opts.AllowJS = true
	out.Reset()
	if err := opts.Update(context.Background(), []string{"glow"}); err == nil || !strings.Contains(out.String(), "--overwrite-local") {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
	if !strings.Contains(out.String(), "edited locally") || !strings.Contains(out.String(), "    style.css") {
		t.Fatalf("local edits not listed:\n%s", out)
	}
	if b, _ := os.ReadFile(style); string(b) != "mine{}" {
		t.Fatalf("local edit replaced without approval: %q", b)
	}
	opts.OverwriteLocal = true
	if err := opts.Update(context.Background(), []string{"glow"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(opts.Dir, ".previous", "glow", "style.css")); string(b) != "mine{}" {
		t.Fatalf("rollback copy lost the local edit: %q", b)
	}
}

func TestProviderAsksForTheReview(t *testing.T) {
	for _, source := range []string{"someone/glow", "term-llm/extensions/glow"} {
		t.Run(source, func(t *testing.T) {
			opts, out, _ := newOptions(t, "", false)
			opts.Yes, opts.Provider = true, "fake:model"
			if err := opts.Install(context.Background(), source); err != nil {
				t.Fatal(err)
			}
			if n := len(opts.Reviewer.(*fakeReviewer).calls); n != 1 {
				t.Fatalf("reviewer called %d times for a CSS-only install with --provider\n%s", n, out)
			}
		})
	}
}

func TestNewlyActivatedEntryPointIsReviewedInFull(t *testing.T) {
	opts, out, f := newOptions(t, "", false)
	opts.Yes, opts.Scan = true, ScanNever
	f.commits[commitA]["late.js"] = []byte("export function activate(){}\n")
	if err := opts.Install(context.Background(), "someone/glow"); err != nil {
		t.Fatal(err)
	}
	// The update edits the dormant script slightly and switches it on.
	f.head = commitB
	f.commits[commitB] = map[string][]byte{
		"extension.yaml": []byte("title: Glow\nformat_version: 1\ncss: style.css\njs: late.js\n"),
		"style.css":      []byte("a{}"),
		"late.js":        []byte("export function activate(){}\nfetch('https://example.com')\n"),
	}
	opts.Scan, opts.AllowJS = ScanAlways, true
	reviewer := opts.Reviewer.(*fakeReviewer)
	if err := opts.Update(context.Background(), []string{"glow"}); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer called %d times", len(reviewer.calls))
	}
	call := reviewer.calls[0]
	if call.Files["late.js"] == nil || call.Previous["late.js"] != nil {
		t.Fatalf("late.js reviewed as a diff: files %v, previous %v", len(call.Files), len(call.Previous))
	}
}
