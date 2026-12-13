package gitcommit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Generate a disposable signer and verification policy in the test fixture.
// No agent, user identity or network is needed.
func configureRecoverySigner(t *testing.T, root string) {
	t.Helper()
	bin, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("SSH signing requires ssh-keygen")
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "fixture")
	if out, err := exec.Command(bin, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("create test signer: %v %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, dir, "allowed", "fixture@example.com "+string(pub))
	gitTest(t, root, "config", "gpg.format", "ssh")
	gitTest(t, root, "config", "gpg.ssh.program", bin)
	gitTest(t, root, "config", "gpg.ssh.allowedSignersFile", filepath.Join(dir, "allowed"))
	gitTest(t, root, "config", "user.signingKey", key)
	gitTest(t, root, "config", "commit.gpgSign", "true")
}

func TestRecoverySignedChain(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"clean", "review"} {
		t.Run(mode, func(t *testing.T) {
			f := newPublishRecoveryFixture(t, false)
			r := f.repo
			configureRecoverySigner(t, r.root)
			writeTest(t, r.root, "local.txt", "ours\n")
			gitTest(t, r.root, "add", "local.txt")
			gitTest(t, r.root, "commit", "--author=Other Person <other@example.com>", "--date=2021-06-03T04:05:06+1030", "-qm", "First change", "-m", "Details here.")
			recoveryCommitFile(t, r.root, "second.txt")
			path := "remote.txt"
			if mode == "review" {
				path = "local.txt"
			}
			recoveryCommitFile(t, f.peer, path)
			gitTest(t, f.peer, "push", "-q", "origin", "main")
			src := f.reject(t, "main")
			candidate, err := r.PrepareRecovery(t.Context(), src, RecoveryOptions{
				Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
					return RecoveryAnswer{Summary: "Combined both edits.", Results: map[string]string{p.Hunks[0].ID: "combined\n"}}, nil
				},
				Check: RecoveryChecks([]string{"git", "grep", "-q", "combined", "--", "local.txt"}),
			})
			if err != nil || candidate.State != mode || candidate.SigningPolicy == "" || mode == "review" && candidate.Tests != "passed" {
				t.Fatalf("prepare: %+v %v", candidate, err)
			}
			if gitTest(t, r.root, "rev-parse", "HEAD") != src.HeadOID || gitTest(t, f.bare, "rev-parse", "main") != src.RemoteOID {
				t.Fatal("preview moved a branch")
			}
			for _, suffix := range []string{"", "^", "~2"} {
				if raw := gitTest(t, r.root, "cat-file", "commit", candidate.CandidateOID+suffix); strings.Contains(raw, "\ngpgsig ") {
					t.Fatal("signed before approval")
				}
			}
			if mode == "review" {
				failed := candidate
				failed.Tests = "failed"
				if _, err := r.PublishRecovery(t.Context(), failed); !IsKind(err, ErrUnsupportedOperation) {
					t.Fatalf("failed checks must prevent signing: %v", err)
				}
			}
			result, err := r.PublishRecovery(t.Context(), candidate)
			if err != nil || !result.Pushed || result.HeadOID == candidate.CandidateOID {
				t.Fatalf("publish: %+v %v", result, err)
			}
			if gitTest(t, r.root, "rev-parse", "HEAD") != result.HeadOID || gitTest(t, f.bare, "rev-parse", "main") != result.HeadOID || gitTest(t, r.root, "rev-parse", "HEAD~3") != src.RemoteOID {
				t.Fatal("published unexpected chain")
			}
			for _, suffix := range []string{"", "^", "~2"} {
				gitTest(t, r.root, "verify-commit", "HEAD"+suffix)
				const format = "--format=%T%n%an %ae %aI%n%cn %ce %cI%n%B"
				if gitTest(t, r.root, "show", "-s", format, "HEAD"+suffix) != gitTest(t, r.root, "show", "-s", format, candidate.CandidateOID+suffix) {
					t.Fatal("signed commit differs from preview")
				}
			}
		})
	}
}

func TestRecoverySigningFailureLeavesBranchAlone(t *testing.T) {
	t.Parallel()
	f := newPublishRecoveryFixture(t, false)
	r := f.repo
	recoveryCommitFile(t, r.root, "local.txt")
	recoveryCommitFile(t, f.peer, "remote.txt")
	gitTest(t, f.peer, "push", "-q", "origin", "main")
	gitTest(t, r.root, "config", "commit.gpgSign", "true")
	gitTest(t, r.root, "config", "gpg.program", filepath.Join(t.TempDir(), "missing"))
	src := f.reject(t, "main")
	candidate, err := r.PrepareRecovery(t.Context(), src, RecoveryOptions{})
	if err != nil || candidate.State != "clean" || candidate.SigningPolicy == "" {
		t.Fatalf("signer needed during preparation: %+v %v", candidate, err)
	}
	for _, tc := range []struct {
		name string
		want ErrorKind
	}{{"missing signer", ErrSigning}, {"signing disabled", ErrStale}, {"different signing key", ErrStale}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "signing disabled" {
				gitTest(t, r.root, "config", "commit.gpgSign", "false")
			}
			if tc.name == "different signing key" {
				gitTest(t, r.root, "config", "commit.gpgSign", "true")
				gitTest(t, r.root, "config", "user.signingKey", "changed")
			}
			result, err := r.PublishRecovery(t.Context(), candidate)
			if !IsKind(err, tc.want) || result.Pushed || result.HeadOID != "" {
				t.Fatalf("unexpected outcome: %+v %v", result, err)
			}
			if gitTest(t, r.root, "rev-parse", "HEAD") != src.HeadOID || gitTest(t, f.bare, "rev-parse", "main") != src.RemoteOID || gitTest(t, r.root, "status", "--porcelain") != "" {
				t.Fatal("failure altered checkout or remote")
			}
		})
	}
}
