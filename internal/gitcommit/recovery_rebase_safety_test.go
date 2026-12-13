package gitcommit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareRecoveryBlocksSymlinkConflicts(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	outside := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(outside, []byte("untouched\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(r.root, "link")
	if err := os.Symlink("base.txt", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	gitTest(t, r.root, "config", "core.symlinks", "true")
	recoveryTestCommit(t, r, "add link", nil)
	gitTest(t, r.root, "branch", "-M", "local")
	gitTest(t, r.root, "branch", "remote")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	local := recoveryTestCommit(t, r, "local link change", nil)
	gitTest(t, r.root, "checkout", "remote")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("different", link); err != nil {
		t.Fatal(err)
	}
	remote := recoveryTestCommit(t, r, "remote link change", nil)
	gitTest(t, r.root, "checkout", "local")
	src := Recovery{State: "behind", HeadOID: local, RemoteOID: remote}
	got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
		Resolve: func(_ context.Context, _ RecoveryPrompt) (RecoveryAnswer, error) {
			t.Fatal("resolver received a symlink conflict")
			return RecoveryAnswer{}, nil
		},
	})
	if err != nil || got.State != "blocked" || got.CandidateOID != "" {
		t.Fatalf("symlink recovery: %+v, %v", got, err)
	}
	if body, err := os.ReadFile(outside); err != nil || string(body) != "untouched\n" {
		t.Fatalf("recovery wrote through symlink: %q, %v", body, err)
	}
}

func TestPrepareRecoveryMergesRegularAddAddConflict(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"-new file": "local\n"}}, map[string]string{"-new file": "remote\n"})
	got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{
		Resolve: func(_ context.Context, prompt RecoveryPrompt) (RecoveryAnswer, error) {
			if len(prompt.Hunks) != 1 || prompt.Hunks[0].Base != "" || prompt.Hunks[0].Local != "local\n" || prompt.Hunks[0].Incoming != "remote\n" {
				t.Fatalf("unexpected add/add conflict: %+v", prompt.Hunks)
			}
			return RecoveryAnswer{Results: map[string]string{prompt.Hunks[0].ID: "local\nremote\n"}}, nil
		},
	})
	if err != nil || got.State != "review" || got.CandidateOID == "" {
		t.Fatalf("add/add recovery: %+v, %v", got, err)
	}
	if body := gitTest(t, r.root, "show", got.CandidateOID+":-new file"); body != "local\nremote" {
		t.Fatalf("add/add resolution = %q", body)
	}
}

func TestPrepareRecoveryDefersRequiredSigningUntilPublish(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"local": "local\n"}}, map[string]string{"remote": "remote\n"})
	gitTest(t, r.root, "config", "commit.gpgSign", "yes")
	got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{})
	if err != nil || got.State != "clean" || got.CandidateOID == "" {
		t.Fatalf("required signing: %+v, %v", got, err)
	}
	if policy := gitTest(t, r.root, "config", "--get", "commit.gpgSign"); policy != "yes" {
		t.Fatalf("recovery altered signing policy: %q", policy)
	}
}

func TestPrepareRecoveryReadsSignatureHeadersWithoutVerification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ header, want string }{
		{"gpgsig", "blocked"}, {"gpgsig-sha256", "blocked"}, {"", "clean"},
	} {
		t.Run(tc.want+tc.header, func(t *testing.T) {
			r := repoTest(t)
			src := recoveryTestDivergence(t, r, []map[string]string{{"local.txt": "local\n"}}, map[string]string{"remote.txt": "remote\n"})
			raw := gitTest(t, r.root, "cat-file", "commit", src.HeadOID)
			headers, message, _ := strings.Cut(raw, "\n\n")
			if tc.header != "" {
				headers += "\n" + tc.header + " -----BEGIN FAKE SIGNATURE-----\n dummy\n -----END FAKE SIGNATURE-----"
			}
			path := filepath.Join(t.TempDir(), "commit")
			if err := os.WriteFile(path, []byte(headers+"\n\n"+message+"\ngpgsig this is only commit message text\n"), 0600); err != nil {
				t.Fatal(err)
			}
			src.HeadOID = gitTest(t, r.root, "hash-object", "-t", "commit", "-w", "--", path)
			got, err := r.PrepareRecovery(context.Background(), src, RecoveryOptions{})
			if err != nil || got.State != tc.want || (got.CandidateOID == "") != (tc.want == "blocked") {
				t.Fatalf("signature headers: %+v, %v", got, err)
			}
		})
	}
}

func TestPrepareRecoveryAlreadyUpstreamRequiresReview(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	src := recoveryTestDivergence(t, r, []map[string]string{{"base.txt": "already applied\n"}}, map[string]string{"base.txt": "already applied\n", "other.txt": "upstream\n"})
	got, err := r.PrepareRecovery(t.Context(), src, RecoveryOptions{})
	if err != nil || got.State != "review" || got.CandidateOID == "" || !strings.Contains(got.Summary, "already upstream") || len(got.Hunks) != 0 {
		t.Fatalf("unexpected duplicate patch outcome: %+v, %v", got, err)
	}
}

func TestPrepareRecoveryAllowsDocumentFormatting(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	const heading = "Heading text\n============\n\n"
	recoveryTestCommit(t, r, "document", map[string]string{"doc.rst": heading + "old text\n"})
	src := recoveryTestDivergence(t, r, []map[string]string{{"doc.rst": heading + "my text\n", "notes.md": "a line break  \nnext line\n"}}, map[string]string{"doc.rst": heading + "new text\n"})
	got, err := r.PrepareRecovery(t.Context(), src, RecoveryOptions{Check: RecoveryChecks(nil), Resolve: func(_ context.Context, p RecoveryPrompt) (RecoveryAnswer, error) {
		return RecoveryAnswer{Summary: "Combined the text", Results: map[string]string{p.Hunks[0].ID: "combined text\n"}}, nil
	}})
	if err != nil || got.State != "review" || got.Tests != "not_run" || got.CandidateOID == "" {
		t.Fatalf("document formatting blocked review: %+v, %v", got, err)
	}
	if text := gitTest(t, r.root, "show", got.CandidateOID+":doc.rst"); text != heading+"combined text" {
		t.Fatalf("document changed: %q", text)
	}
}
