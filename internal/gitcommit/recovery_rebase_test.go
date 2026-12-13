package gitcommit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func recoveryTestCommit(t *testing.T, r *Repository, subject string, files map[string]string) string {
	t.Helper()
	for name, text := range files {
		writeTest(t, r.root, name, text)
	}
	gitTest(t, r.root, "add", "-A")
	gitTest(t, r.root, "commit", "-qm", subject)
	return gitTest(t, r.root, "rev-parse", "HEAD")
}

func recoveryTestDivergence(t *testing.T, r *Repository, local []map[string]string, remote map[string]string) Recovery {
	t.Helper()
	gitTest(t, r.root, "branch", "-M", "local")
	gitTest(t, r.root, "branch", "remote")
	for i, files := range local {
		recoveryTestCommit(t, r, "local "+string(rune('A'+i)), files)
	}
	head := gitTest(t, r.root, "rev-parse", "HEAD")
	gitTest(t, r.root, "checkout", "remote")
	tip := recoveryTestCommit(t, r, "remote", remote)
	gitTest(t, r.root, "checkout", "local")
	return Recovery{State: "behind", Branch: "local", HeadOID: head, RemoteOID: tip, Ahead: len(local), Behind: 1}
}

func TestPrepareRecoveryCleanLeavesOriginalCheckoutAlone(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	recoveryTestCommit(t, r, "attrs", map[string]string{".gitattributes": "*.txt filter=recovery\n"})
	src := recoveryTestDivergence(t, r, []map[string]string{{"local.txt": "first\n"}, {"local.txt": "second\n"}}, map[string]string{"remote.txt": "remote\n"})
	hooks := t.TempDir()
	writeTest(t, hooks, "pre-commit", "#!/bin/sh\nexit 40\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-commit"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTest(t, r.root, "untracked", "leave this alone\n")
	gitTest(t, r.root, "add", "untracked")
	gitTest(t, r.root, "config", "core.hooksPath", hooks)
	gitTest(t, r.root, "config", "filter.recovery.clean", "false")
	gitTest(t, r.root, "config", "filter.recovery.smudge", "false")
	gitTest(t, r.root, "config", "filter.recovery.required", "true")
	gitTest(t, r.root, "config", "rerere.enabled", "true")
	gitTest(t, r.root, "config", "rebase.updateRefs", "true")
	refs := gitTest(t, r.root, "show-ref")
	index := gitTest(t, r.root, "ls-files", "--stage")
	trees := gitTest(t, r.root, "worktree", "list", "--porcelain")
	got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
		Resolve: func(context.Context, RecoveryPrompt) (RecoveryAnswer, error) {
			t.Fatal("resolver called for a clean replay")
			return RecoveryAnswer{}, nil
		},
		Check: func(context.Context, string, string, string) (string, string) {
			t.Fatal("check called for a clean replay")
			return "", ""
		},
	})
	if err != nil || got.State != "clean" || got.CandidateOID == "" || got.CandidateOID == src.HeadOID {
		t.Fatalf("prepare clean: %+v, %v", got, err)
	}
	if heads := gitTest(t, r.root, "log", "--format=%s", src.RemoteOID+".."+got.CandidateOID); heads != "local B\nlocal A" {
		t.Fatalf("replayed commits = %q", heads)
	}
	if gitTest(t, r.root, "rev-parse", got.CandidateOID+"~2") != src.RemoteOID {
		t.Fatal("candidate was not replayed onto the pinned remote")
	}
	if gitTest(t, r.root, "show-ref") != refs || gitTest(t, r.root, "ls-files", "--stage") != index || gitTest(t, r.root, "worktree", "list", "--porcelain") != trees {
		t.Fatal("recovery changed the original refs, index, or worktree registrations")
	}
}

func TestPrepareRecoveryReviewAndManualRevision(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	between := strings.Repeat("stable line\n", 16)
	recoveryTestCommit(t, r, "files", map[string]string{"first file": "base A\n" + between + "base B\n", "second": "base", "third": "base\n"})
	src := recoveryTestDivergence(t, r, []map[string]string{
		{"first file": "local A\n" + between + "local B\n", "second": "local"},
		{"third": "local third\n"},
	}, map[string]string{"first file": "remote A\n" + between + "remote B\n", "second": "remote", "third": "remote third\n"})
	var checkPath string
	check := func(ctx context.Context, dir, remote, candidate string) (string, string) {
		checkPath = dir
		if dir == r.root || remote != src.RemoteOID || candidate == src.HeadOID || !matchesCandidate(ctx, dir, candidate) {
			t.Fatal("check did not see a clean isolated candidate")
		}
		writeTest(t, dir, "check-artifact", "should be cleaned up\n")
		return "passed", "test result"
	}
	var subjects []string
	got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
		Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
			subjects = append(subjects, p.Subject)
			ans := RecoveryAnswer{Summary: "Handled " + p.Subject, Losses: []string{"Removed " + p.Subject}, Results: map[string]string{}}
			for _, h := range p.Hunks {
				if h.Path == "second" && (h.Local != "local" || h.Base != "base" || h.Incoming != "remote") {
					t.Fatalf("wrong conflict sides, or final newline invented: %+v", h)
				}
				ans.Results[h.ID] = strings.Replace(h.Local, "local", "resolved", 1)
			}
			return ans, nil
		}, Check: check,
	})
	if err != nil || got.State != "review" || len(got.Hunks) != 4 || got.Tests != "passed" || got.TestMessage != "test result" {
		t.Fatalf("review: %+v, %v", got, err)
	}
	if !reflect.DeepEqual(subjects, []string{"local A", "local B"}) || !reflect.DeepEqual(got.Losses, []string{"Removed local A", "Removed local B"}) {
		t.Fatalf("didn't track all commits or losses: %v, %+v", subjects, got)
	}
	if _, err := os.Stat(checkPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary checkout still exists at %q: %v", checkPath, err)
	}
	body, err := r.git(context.Background(), nil, "show", got.CandidateOID+":second")
	if err != nil || string(body) != "resolved" {
		t.Fatalf("candidate blob changed the original EOF state: %q, %v", body, err)
	}
	edits := map[string]string{got.Hunks[0].ID: "manual A\n", got.Hunks[2].ID: ""}
	revised, err := r.PrepareRecovery(context.Background(), got, RecoveryOptions{
		Edits: edits, Check: check,
		Resolve: func(context.Context, RecoveryPrompt) (RecoveryAnswer, error) {
			t.Fatal("manual-only revision called the resolver")
			return RecoveryAnswer{}, nil
		},
	})
	if err != nil || revised.State != "review" || len(revised.Hunks) != len(got.Hunks) || revised.CandidateOID == got.CandidateOID {
		t.Fatalf("manual revision: %+v, %v", revised, err)
	}
	if !strings.Contains(revised.Summary, "Updated 2 conflict hunks manually") || strings.Contains(revised.Summary, got.Summary) || len(revised.Losses) != 2 ||
		!strings.Contains(revised.Losses[0], `"second" was removed entirely`) || !strings.Contains(revised.Losses[1], "Review") {
		t.Fatalf("manual revision did not reset stale explanations: summary %q, losses %q", revised.Summary, revised.Losses)
	}
	for i, h := range revised.Hunks {
		old := got.Hunks[i]
		want := *old.Result
		if edit, ok := edits[old.ID]; ok {
			want = edit
		}
		if h.ID != old.ID || h.Result == nil || *h.Result != want {
			t.Fatalf("hunk %d was not preserved/edited: %+v", i, h)
		}
	}
	if text := gitTest(t, r.root, "show", revised.CandidateOID+":first file"); text != "manual A\n"+between+"resolved B" {
		t.Fatalf("manual revision changed unedited text: %q", text)
	}
	if text := gitTest(t, r.root, "show", revised.CandidateOID+":second"); text != "" {
		t.Fatalf("explicit empty replacement was not applied: %q", text)
	}
}

func TestPrepareRecoveryQuestionThenSteering(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"base.txt": "local\n", "also": "local clean\n"}}, map[string]string{"base.txt": "remote\n"})
	const question = "Which label should we keep?"
	ask, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
		Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
			return RecoveryAnswer{Question: question, Summary: "Ambiguous naming", Results: map[string]string{p.Hunks[0].ID: "suggestion\n"}}, nil
		},
	})
	if err != nil || ask.State != "question" || ask.Question != question || ask.CandidateOID != "" {
		t.Fatalf("question: %+v, %v", ask, err)
	}
	got, err := r.PrepareRecovery(context.Background(), ask, RecoveryOptions{
		Instruction: "Keep the already public label",
		Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
			h := p.Hunks[0]
			if !strings.Contains(p.Instruction, "answer to the previous question") || !strings.HasSuffix(p.Instruction, "Keep the already public label") ||
				p.PreviousSummary != ask.Summary || p.PreviousQuestion != question || h.ID != ask.Hunks[0].ID || h.Result == nil || *h.Result != "suggestion\n" {
				t.Fatalf("steering context lost: %+v / %+v", p, h)
			}
			return RecoveryAnswer{Summary: "Kept the already public label", Results: map[string]string{h.ID: h.Incoming}}, nil
		},
	})
	if err != nil || got.State != "review" || got.Tests != "not_run" || got.Summary != "Kept the already public label" {
		t.Fatalf("steered resolution: %+v, %v", got, err)
	}
	if len(got.Losses) != 1 || !strings.Contains(got.Losses[0], "only the incoming version") {
		t.Fatalf("one-sided result not disclosed: %v", got.Losses)
	}
}

func TestPrepareRecoveryUnsupportedAndInvalidProposals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, local, remote, want string }{
		{"binary", "one\x00\n", "two\x00\n", "blocked"},
		{"literal diff3 markers", strings.Join(recoveryDiff3Markers[:], "\n") + "\n", "remote\n", "blocked"},
		{"oversized", strings.Repeat("a", maxRecoveryBlob) + "\n", "remote\n", "blocked"},
		{"invalid model output", "local\n", "remote\n", "manual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := repoTest(t)
			src := recoveryTestDivergence(t, r, []map[string]string{{"base.txt": tc.local}}, map[string]string{"base.txt": tc.remote})
			got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
				Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
					if tc.want == "blocked" {
						t.Fatal("passed unsupported file to resolver")
					}
					return RecoveryAnswer{Results: map[string]string{p.Hunks[0].ID: "<<<<<<< unresolved\n"}}, nil
				},
			})
			if err != nil || got.State != tc.want || got.CandidateOID != "" || got.Summary == "" {
				t.Fatalf("got %+v, %v; want %s with no candidate", got, err, tc.want)
			}
		})
	}
}

func TestPrepareRecoveryCleansUpOnCheckCancellation(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"base.txt": "local\n"}}, map[string]string{"base.txt": "remote\n"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var checkout string
	got, err := r.PrepareRecovery(ctx, src, RecoveryOptions{
		Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
			return RecoveryAnswer{Results: map[string]string{p.Hunks[0].ID: "combined\n"}}, nil
		},
		Check: func(_ context.Context, dir, _, _ string) (string, string) {
			checkout = dir
			cancel()
			return "not_run", "cancelled"
		},
	})
	if !errors.Is(err, context.Canceled) || checkout == "" || got.CandidateOID != "" {
		t.Fatalf("cancelled preparation returned %+v, %v, checkout %q", got, err, checkout)
	}
	if _, err := os.Stat(checkout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancel left temporary checkout at %q: %v", checkout, err)
	}
}

func TestPrepareRecoveryAnswerKeepsEarlierChoices(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"a": "first\n"}, {"b": "second\n"}}, map[string]string{"a": "other\n", "b": "other\n"})
	ask, err := r.PrepareRecovery(t.Context(), src, RecoveryOptions{Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
		h := p.Hunks[0]
		if h.Path == "a" {
			return RecoveryAnswer{Summary: "Kept both settings.", Results: map[string]string{h.ID: "both\n"}}, nil
		}
		return RecoveryAnswer{Question: "Which name?"}, nil
	}})
	if err != nil || ask.State != "question" {
		t.Fatalf("question: %+v, %v", ask, err)
	}
	got, err := r.PrepareRecovery(t.Context(), ask, RecoveryOptions{Instruction: "Use B", Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
		h := p.Hunks[0]
		if h.Path != "b" {
			t.Fatal("answer was sent to an earlier commit")
		}
		return RecoveryAnswer{Summary: "Named it B.", Results: map[string]string{h.ID: "B\n"}}, nil
	}})
	if err != nil || got.State != "review" || got.Summary != "Kept both settings.\n\nNamed it B." || gitTest(t, r.root, "show", got.CandidateOID+":a") != "both" {
		t.Fatalf("answer: %+v, %v", got, err)
	}
}
