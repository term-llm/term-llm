package gitcommit

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type publishRecoveryFixture struct {
	repo *Repository
	bare string
	peer string
}

func newPublishRecoveryFixture(t *testing.T, splitPushURL bool) publishRecoveryFixture {
	t.Helper()
	r, bare := publishRepoTest(t)
	peer := filepath.Join(t.TempDir(), "peer")
	gitTest(t, r.root, "clone", "-q", "--branch", "main", bare, peer)
	gitTest(t, peer, "config", "user.name", "Peer")
	gitTest(t, peer, "config", "user.email", "peer@example.com")
	f := publishRecoveryFixture{repo: r, bare: bare, peer: peer}
	if splitPushURL {
		// Same configured remote name, different repositories and branch names.
		gitTest(t, peer, "push", "-q", "origin", "HEAD:refs/heads/release")
		gitTest(t, r.root, "remote", "set-url", "origin", copyBareRepoTemplate(t))
		gitTest(t, r.root, "remote", "set-url", "--push", "origin", bare)
		gitTest(t, r.root, "config", "branch.main.remote", "origin")
		gitTest(t, r.root, "config", "branch.main.merge", "refs/heads/release")
	}
	return f
}

func recoveryWrite(t *testing.T, root, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func recoveryCommitFile(t *testing.T, root, path string) string {
	t.Helper()
	recoveryWrite(t, root, path, path+"\n")
	gitTest(t, root, "add", "--", path)
	gitTest(t, root, "commit", "-qm", path)
	return gitTest(t, root, "rev-parse", "HEAD")
}

func (f publishRecoveryFixture) reject(t *testing.T, branch string) Recovery {
	t.Helper()
	plan := publishPlanTest(t, f.repo, false)
	if plan.Target != branch || plan.URL != f.bare {
		t.Fatalf("unexpected publish destination: %+v", plan)
	}
	result, err := f.repo.Publish(context.Background(), "push", PublishRequest{Plan: plan, Branch: branch})
	if !IsKind(err, errPushRejected) || result.Pushed || result.Recovery == nil || result.HeadOID != plan.HeadOID {
		t.Fatalf("push outcome: %+v, %v", result, err)
	}
	if got := gitTest(t, f.repo.root, "for-each-ref", "--format=%(refname)", "refs/term-llm"); got != "" {
		t.Fatalf("recovery leaked temporary refs: %s", got)
	}
	return *result.Recovery
}

func (f publishRecoveryFixture) candidate(t *testing.T) Recovery {
	t.Helper()
	return f.candidateWithFile(t, "upstream.txt")
}

func (f publishRecoveryFixture) candidateWithFile(t *testing.T, path string) Recovery {
	t.Helper()
	recoveryCommitFile(t, f.repo.root, "local.txt")
	recoveryCommitFile(t, f.peer, path)
	gitTest(t, f.peer, "push", "-q", "origin", "main")
	src := f.reject(t, "main")
	if src.State != "behind" {
		t.Fatalf("expected diverged recovery: %+v", src)
	}
	// Create an independently replayed candidate; PublishRecovery never runs
	// replay itself. Remove the worktree before adoption, as the host does.
	wt := filepath.Join(t.TempDir(), "replay")
	gitTest(t, f.repo.root, "worktree", "add", "--detach", wt, src.RemoteOID)
	gitTest(t, wt, "cherry-pick", src.HeadOID)
	src.CandidateOID = gitTest(t, wt, "rev-parse", "HEAD")
	gitTest(t, f.repo.root, "worktree", "remove", wt)
	src.State, src.Tests = "review", "not_run"
	return src
}

func TestRecoveryPublishFetchesExactPushDestination(t *testing.T) {
	t.Parallel()
	f := newPublishRecoveryFixture(t, true)
	local := recoveryCommitFile(t, f.repo.root, "local.txt")
	remote := recoveryCommitFile(t, f.peer, "upstream.txt")
	gitTest(t, f.peer, "push", "-q", "origin", "HEAD:refs/heads/release")
	// The fetched tip isn't in the local object database yet, and the legacy
	// FETCH_HEAD and configured remote-tracking refs must not be overwritten.
	recoveryWrite(t, f.repo.gitDir, "FETCH_HEAD", "previous fetch\n")
	src := f.reject(t, "release")
	if src.State != "behind" || src.Ahead != 2 || src.Behind != 1 || src.HeadOID != local || src.RemoteOID != remote || src.Branch != "main" || src.Target != "release" || src.Remote != "origin" {
		t.Fatalf("unexpected divergence: %+v", src)
	}
	if got, err := os.ReadFile(filepath.Join(f.repo.gitDir, "FETCH_HEAD")); err != nil || string(got) != "previous fetch\n" {
		t.Fatalf("FETCH_HEAD changed: %q, %v", got, err)
	}
	if err := f.repo.ValidateRecovery(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, f.bare, "rev-parse", "refs/heads/release"); got != remote {
		t.Fatalf("remote changed: %s", got)
	}
}

func TestRecoveryPublishAdoptsApprovedCandidate(t *testing.T) {
	t.Parallel()
	f := newPublishRecoveryFixture(t, false)
	src := f.candidate(t)
	recoveryWrite(t, f.repo.gitDir, "info/exclude", "ignored.txt\n")
	recoveryWrite(t, f.repo.root, "ignored.txt", "keep me\n")
	ctx := context.Background()
	result, err := f.repo.PublishRecovery(ctx, src)
	if err != nil || !result.Pushed || result.HeadOID != src.CandidateOID || result.Recovery != nil {
		t.Fatalf("recovery outcome: %+v, %v", result, err)
	}
	if got := gitTest(t, f.repo.root, "rev-parse", "HEAD"); got != src.CandidateOID {
		t.Fatalf("local HEAD=%s", got)
	}
	if got := gitTest(t, f.bare, "rev-parse", "refs/heads/main"); got != src.CandidateOID {
		t.Fatalf("remote HEAD=%s", got)
	}
	if got := gitTest(t, f.repo.root, "status", "--porcelain"); got != "" {
		t.Fatalf("adoption left a dirty checkout: %s", got)
	}
	if contents, err := os.ReadFile(filepath.Join(f.repo.root, "ignored.txt")); err != nil || string(contents) != "keep me\n" {
		t.Fatalf("discarded unrelated ignored file: %q %v", contents, err)
	}
	if _, err := f.repo.PublishRecovery(ctx, src); !IsKind(err, ErrStale) {
		t.Fatalf("approved stale candidate unexpectedly reusable: %v", err)
	}
}

func TestRecoveryPublishRejectsStaleWithoutChangingCheckout(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*testing.T, publishRecoveryFixture, *Recovery)
	}{
		{"remote advanced", func(t *testing.T, f publishRecoveryFixture, _ *Recovery) {
			recoveryCommitFile(t, f.peer, "later.txt")
			gitTest(t, f.peer, "push", "-q", "origin", "main")
		}},
		{"signing enabled after review", func(t *testing.T, f publishRecoveryFixture, _ *Recovery) {
			gitTest(t, f.repo.root, "config", "commit.gpgSign", "true")
		}},
		{"push destination changed", func(t *testing.T, f publishRecoveryFixture, _ *Recovery) {
			gitTest(t, f.repo.root, "remote", "set-url", "--push", "origin", copyBareRepoTemplate(t))
		}},
		{"different checkout", func(t *testing.T, f publishRecoveryFixture, src *Recovery) {
			wt := filepath.Join(t.TempDir(), "linked")
			gitTest(t, f.repo.root, "worktree", "add", "--detach", wt, src.HeadOID)
			other, err := Open(context.Background(), wt)
			if err != nil {
				t.Fatal(err)
			}
			if err := other.ValidateRecovery(context.Background(), *src); !IsKind(err, ErrStale) {
				t.Fatalf("different checkout accepted: %v", err)
			}
			src.PlanHash += "x"
		}},
		{"dirty", func(t *testing.T, f publishRecoveryFixture, _ *Recovery) {
			recoveryWrite(t, f.repo.root, "local.txt", "unstaged work\n")
		}},
		{"ignored collision", func(t *testing.T, f publishRecoveryFixture, _ *Recovery) {
			recoveryWrite(t, f.repo.gitDir, "info/exclude", "upstream.txt\n")
			recoveryWrite(t, f.repo.root, "upstream.txt", "ignored local work\n")
		}},
		{"in progress", func(t *testing.T, f publishRecoveryFixture, src *Recovery) {
			recoveryWrite(t, f.repo.gitDir, "CHERRY_PICK_HEAD", src.RemoteOID+"\n")
		}},
		{"wrong candidate", func(_ *testing.T, _ publishRecoveryFixture, src *Recovery) {
			src.CandidateOID = src.HeadOID
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPublishRecoveryFixture(t, false)
			src := f.candidate(t)
			tt.edit(t, f, &src)
			beforeStatus := gitTest(t, f.repo.root, "status", "--porcelain", "--ignored")
			beforeRemote := gitTest(t, f.bare, "rev-parse", "refs/heads/main")
			beforeDiff := gitTest(t, f.repo.root, "diff", "HEAD")
			result, err := f.repo.PublishRecovery(context.Background(), src)
			if err == nil || result.Pushed || result.HeadOID != "" {
				t.Fatalf("approved stale candidate: %+v %v", result, err)
			}
			if got := gitTest(t, f.repo.root, "rev-parse", "HEAD"); got != src.HeadOID {
				t.Fatalf("changed local HEAD to %s", got)
			}
			if got := gitTest(t, f.bare, "rev-parse", "refs/heads/main"); got != beforeRemote {
				t.Fatalf("changed remote HEAD to %s", got)
			}
			if got := gitTest(t, f.repo.root, "status", "--porcelain", "--ignored"); got != beforeStatus {
				t.Fatalf("changed working tree status from %q to %q", beforeStatus, got)
			}
			if got := gitTest(t, f.repo.root, "diff", "HEAD"); got != beforeDiff {
				t.Fatalf("changed working tree patch from %q to %q", beforeDiff, got)
			}
		})
	}
}

func TestRecoveryPublishPreservesIgnoredPathPrefixes(t *testing.T) {
	for _, tt := range []struct {
		name, candidateFile, blockerFile string
	}{
		{"candidate directory", "collision/upstream.txt", "collision"},
		{"candidate file", "collision", "collision/private.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPublishRecoveryFixture(t, false)
			src := f.candidateWithFile(t, tt.candidateFile)
			recoveryWrite(t, f.repo.gitDir, "info/exclude", "/collision\n")
			recoveryWrite(t, f.repo.root, tt.blockerFile, "keep ignored data\n")
			result, err := f.repo.PublishRecovery(context.Background(), src)
			if !IsKind(err, ErrStale) || result.Pushed || result.HeadOID != "" {
				t.Fatalf("blocked path overwritten: %+v %v", result, err)
			}
			if got, err := os.ReadFile(filepath.Join(f.repo.root, tt.blockerFile)); err != nil || string(got) != "keep ignored data\n" {
				t.Fatalf("blocked path data lost: %q %v", got, err)
			}
			if got := gitTest(t, f.repo.root, "rev-parse", "HEAD"); got != src.HeadOID {
				t.Fatalf("unexpected local HEAD=%s", got)
			}
		})
	}
}

func TestRecoveryPublishBlocksRewrittenRemoteAndLocalMerge(t *testing.T) {
	t.Run("rewrite", func(t *testing.T) {
		t.Parallel()
		f := newPublishRecoveryFixture(t, false)
		base := gitTest(t, f.peer, "rev-parse", "HEAD")
		recoveryCommitFile(t, f.peer, "previous.txt")
		gitTest(t, f.peer, "push", "-q", "origin", "main")
		gitTest(t, f.repo.root, "fetch", "-q", "origin")
		gitTest(t, f.peer, "reset", "--keep", base)
		recoveryCommitFile(t, f.peer, "rewritten.txt")
		gitTest(t, f.peer, "push", "-q", "--force", "origin", "main")
		if src := f.reject(t, "main"); src.State != "blocked" || !strings.Contains(src.Summary, "rewritten") {
			t.Fatalf("did not identify remote rewrite: %+v", src)
		}
	})
	t.Run("local rewind including a published ancestor", func(t *testing.T) {
		t.Parallel()
		f := newPublishRecoveryFixture(t, false)
		base := gitTest(t, f.repo.root, "rev-parse", "HEAD^")
		// Only the intermediate local commit was published. Its reflog entry
		// can expire; an older branch tip which *contains* it is enough.
		published := recoveryCommitFile(t, f.repo.root, "published.txt")
		gitTest(t, f.repo.root, "push", "-q", "origin", "main")
		recoveryCommitFile(t, f.repo.root, "previously-local.txt")
		gitTest(t, f.repo.root, "reflog", "delete", "refs/heads/main@{1}")
		gitTest(t, f.repo.root, "reset", "--keep", base)
		recoveryCommitFile(t, f.repo.root, "rewound.txt")
		if src := f.reject(t, "main"); src.State != "blocked" || src.RemoteOID != published || !strings.Contains(src.Summary, "rewritten published") {
			t.Fatalf("did not identify published local history rewrite: %+v", src)
		}
	})
	t.Run("local merge", func(t *testing.T) {
		t.Parallel()
		f := newPublishRecoveryFixture(t, false)
		gitTest(t, f.repo.root, "checkout", "-qb", "side", "HEAD^")
		recoveryCommitFile(t, f.repo.root, "side.txt")
		gitTest(t, f.repo.root, "checkout", "-q", "main")
		gitTest(t, f.repo.root, "merge", "--no-ff", "-qm", "merge side", "side")
		recoveryCommitFile(t, f.peer, "upstream.txt")
		gitTest(t, f.peer, "push", "-q", "origin", "main")
		if src := f.reject(t, "main"); src.State != "blocked" || !strings.Contains(src.Summary, "merge commits") {
			t.Fatalf("did not protect local merge topology: %+v", src)
		}
	})
}

func recoveryHook(t *testing.T, dir, name, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell Git hook fixture")
	}
	path := filepath.Join(dir, "hooks", name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryPublishKeepsCandidateOnFreshRejection(t *testing.T) {
	f := newPublishRecoveryFixture(t, false)
	src := f.candidate(t)
	latest := recoveryCommitFile(t, f.peer, "racing.txt")
	t.Setenv("RECOVERY_TEST_PEER", f.peer)
	// Deterministically advance the remote after the successful local ref
	// transaction, but before the publisher advertises refs for its push.
	recoveryHook(t, f.repo.gitDir, "reference-transaction", `
if [ "$1" = committed ]; then
  while read old new ref; do
    case "$ref" in
      refs/heads/main) git -C "$RECOVERY_TEST_PEER" push -q origin main || exit 1 ;;
    esac
  done
fi`)
	result, err := f.repo.PublishRecovery(context.Background(), src)
	if !IsKind(err, errPushRejected) || result.Pushed || result.HeadOID != src.CandidateOID || result.Recovery == nil {
		t.Fatalf("lost adopted candidate or fresh rejection: %+v, %v", result, err)
	}
	next := result.Recovery
	if next.State != "behind" || next.HeadOID != src.CandidateOID || next.RemoteOID != latest || next.CandidateOID != "" || next.Ahead != 1 || next.Behind != 1 {
		t.Fatalf("unexpected fresh recovery: %+v", next)
	}
	if got := gitTest(t, f.repo.root, "rev-parse", "HEAD"); got != src.CandidateOID {
		t.Fatalf("lost adopted local commit: %s", got)
	}
	if got := gitTest(t, f.bare, "rev-parse", "refs/heads/main"); got != latest {
		t.Fatalf("overwrote latest remote tip: %s", got)
	}
}

func TestRecoveryPublishRechecksCheckoutAroundAdoption(t *testing.T) {
	for _, phase := range []string{"prepared", "committed"} {
		t.Run(phase, func(t *testing.T) {
			f := newPublishRecoveryFixture(t, false)
			src := f.candidate(t)
			t.Setenv("RECOVERY_TEST_PHASE", phase)
			recoveryHook(t, f.repo.gitDir, "reference-transaction", `
if [ "$1" = "$RECOVERY_TEST_PHASE" ]; then
  while read old new ref; do
    case "$ref" in
      refs/heads/main) printf 'concurrent work\n' >local.txt ;;
    esac
  done
fi`)
			result, err := f.repo.PublishRecovery(context.Background(), src)
			wantHead, wantResultHead := src.HeadOID, ""
			if phase == "committed" {
				wantHead, wantResultHead = src.CandidateOID, src.CandidateOID
			}
			if !IsKind(err, ErrStale) || result.Pushed || result.HeadOID != wantResultHead {
				t.Fatalf("unexpected result after concurrent edit: %+v %v", result, err)
			}
			if got := gitTest(t, f.repo.root, "rev-parse", "HEAD"); got != wantHead {
				t.Fatalf("local HEAD=%s want %s", got, wantHead)
			}
			if got := gitTest(t, f.bare, "rev-parse", "refs/heads/main"); got != src.RemoteOID {
				t.Fatalf("remote HEAD changed: %s", got)
			}
		})
	}
}

func TestRecoveryPublishKeepsVerbatimPushTargetForHook(t *testing.T) {
	r, bare := publishRepoTest(t)
	t.Setenv("RECOVERY_TEST_PUSH_URL", bare)
	recoveryHook(t, r.gitDir, "pre-push", `test "$1" = "$RECOVERY_TEST_PUSH_URL" && test "$2" = "$RECOVERY_TEST_PUSH_URL"`)
	plan := publishPlanTest(t, r, false)
	if result, err := r.Publish(context.Background(), "push", PublishRequest{Plan: plan, Branch: plan.Target}); err != nil || !result.Pushed {
		t.Fatalf("changed ordinary push hook arguments: %+v %v", result, err)
	}
}

func TestRecoveryPublishIgnoresIncidentalRejectionText(t *testing.T) {
	r, bare := publishRepoTest(t)
	recoveryHook(t, bare, "pre-receive", `echo '[rejected] (non-fast-forward)' >&2; exit 1`)
	plan := publishPlanTest(t, r, false)
	result, err := r.Publish(context.Background(), "push", PublishRequest{Plan: plan, Branch: plan.Target})
	if !IsKind(err, ErrUncertain) || result.Pushed || result.Recovery != nil {
		t.Fatalf("misidentified hook rejection: %+v %v", result, err)
	}
}

func TestRecoveryPublishParsesOnlyExactRejectionRecord(t *testing.T) {
	t.Parallel()
	ref := strings.Repeat("a", 40) + ":refs/heads/main"
	for _, tt := range []struct {
		line string
		want bool
	}{
		{"!\t" + ref + "\t[rejected] (non-fast-forward)", true},
		{"!\t" + ref + "\t[rejected] (fetch first)", true},
		{"!\t" + ref + "\t[rejected] (non-fast-forward) extra", false},
		{"!\t" + ref + "\t[remote rejected] (non-fast-forward)", false},
		{"!\t" + ref + "-other\t[rejected] (fetch first)", false},
		{"remote: !\t" + ref + "\t[rejected] (fetch first)", false},
	} {
		if got := nonFastForwardStatus([]byte(tt.line+"\n"), ref); got != tt.want {
			t.Errorf("%q: got %v; want %v", tt.line, got, tt.want)
		}
	}
}
