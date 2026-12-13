package commitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/gitcommit"
	runpkg "github.com/term-llm/term-llm/internal/run"
)

type recoveryHost struct {
	*testHost
	start   chan struct{}
	command []string
}

func (h *recoveryHost) RecoveryTestCommand(string) []string { return h.command }
func (h *recoveryHost) ChildRunner(context.Context, string) (runpkg.ChildRunner, error) {
	return h, nil
}
func (h *recoveryHost) RunChild(ctx context.Context, req runpkg.ChildRunRequest, _ runpkg.ChildRunEventCallback) (runpkg.ChildRunResult, error) {
	if h.start != nil {
		close(h.start)
		<-ctx.Done()
		return runpkg.ChildRunResult{}, ctx.Err()
	}
	var input gitcommit.RecoveryPrompt
	_, data, _ := strings.Cut(req.Prompt, "\n")
	if err := json.Unmarshal([]byte(data), &input); err != nil || len(input.Hunks) != 1 || !req.DisableTools || req.ParentSessionID != "commit-session" {
		return runpkg.ChildRunResult{}, fmt.Errorf("unexpected resolver request: %v", err)
	}
	answer := gitcommit.RecoveryAnswer{Summary: "I kept both changes.", Losses: []string{}, Results: map[string]string{input.Hunks[0].ID: "combined\n"}}
	if input.Instruction == "keep mine" {
		answer.Summary = "I kept your original."
		answer.Losses = []string{"The incoming behavior was dropped."}
		answer.Results[input.Hunks[0].ID] = input.Hunks[0].Local
	}
	return runpkg.ChildRunResult{Output: commitTestJSON(answer)}, nil
}

type recoveryFixture struct {
	*Component
	t           *testing.T
	dir, remote string
	h           *recoveryHost
	initial     serveCommitOperation
}

func recoverySetup(t *testing.T, conflict bool) *recoveryFixture {
	t.Helper()
	srv, _, dir := commitAPIServer(t)
	h := &recoveryHost{testHost: srv.host.(*testHost), command: []string{"git", "grep", "-q", "combined", "--", "base.txt"}}
	srv.host = h
	f := &recoveryFixture{Component: srv, t: t, dir: dir, remote: t.TempDir(), h: h}
	commitAPIGit(t, f.remote, "init", "--bare", "-q")
	commitAPIGit(t, dir, "branch", "-M", "main")
	commitAPIGit(t, dir, "remote", "add", "origin", f.remote)
	commitAPIGit(t, dir, "push", "-qu", "origin", "main")
	other := t.TempDir()
	commitAPIGit(t, other, "clone", "-qb", "main", f.remote, ".")
	commitAPIGit(t, other, "config", "user.name", "Incoming")
	commitAPIGit(t, other, "config", "user.email", "other@example.com")
	file := "other.txt"
	if conflict {
		file = "base.txt"
	}
	for _, change := range []struct{ dir, path, text string }{{dir, "base.txt", "local"}, {other, file, "incoming"}} {
		if err := os.WriteFile(filepath.Join(change.dir, change.path), []byte(change.text+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		commitAPIGit(t, change.dir, "add", "-A")
		commitAPIGit(t, change.dir, "commit", "-qm", change.text)
	}
	commitAPIGit(t, other, "push", "-q", "origin", "main")
	preview := httptest.NewRecorder()
	srv.HandleCommitPublishPlan(preview, httptest.NewRequest("GET", "/?kind=push", nil), "commit-session")
	plan := decodeBody[gitcommit.PublishPlan](t, preview)
	f.initial = f.finish(f.post("push", commitOperationBody{Kind: "push", Publish: &gitcommit.PublishRequest{Plan: plan, Branch: plan.Target}}, http.StatusAccepted))
	f.expect(f.initial, "behind")
	return f
}

func (f *recoveryFixture) expect(op serveCommitOperation, state string) *gitcommit.Recovery {
	f.t.Helper()
	if op.PublishResult == nil || op.PublishResult.Pushed || op.PublishResult.Recovery == nil || op.PublishResult.Recovery.State != state {
		f.t.Fatalf("expected %s; got %s", state, commitTestJSON(op))
	}
	return op.PublishResult.Recovery
}
func (f *recoveryFixture) post(key string, body commitOperationBody, want int) string {
	f.t.Helper()
	req := httptest.NewRequest("POST", "/", strings.NewReader(commitTestJSON(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	f.HandleCreateCommitOperation(w, req, "commit-session")
	if w.Code != want {
		f.t.Fatalf("operation %s: %d %s", key, w.Code, w.Body.String())
	}
	if want != http.StatusAccepted {
		return ""
	}
	return decodeBody[serveCommitOperation](f.t, w).ID
}
func (f *recoveryFixture) finish(id string) serveCommitOperation {
	f.t.Helper()
	f.commitOperationsWG.Wait()
	w := httptest.NewRecorder()
	f.HandleGetCommitOperation(w, httptest.NewRequest("GET", "/", nil), "commit-session", id)
	return decodeBody[serveCommitOperation](f.t, w)
}
func (f *recoveryFixture) recover(key string, req recoveryRequest) serveCommitOperation {
	f.t.Helper()
	return f.finish(f.post(key, commitOperationBody{Kind: "recovery", Recovery: &req}, http.StatusAccepted))
}
func (f *recoveryFixture) tip(dir string) string {
	f.t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "refs/heads/main").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestPushRecoveryCleanPublishesOnce(t *testing.T) {
	t.Parallel()
	f := recoverySetup(t, false)
	req := recoveryRequest{SourceID: f.initial.ID, Action: "rebase"}
	op := f.recover("clean", req)
	if op.Status != "succeeded" || !op.PublishResult.Pushed || op.PublishResult.HeadOID != f.tip(f.remote) || f.tip(f.dir) != f.tip(f.remote) {
		t.Fatal(commitTestJSON(op))
	}
	if replay := f.recover("clean", req); replay.ID != op.ID {
		t.Fatal("repeated clean recovery")
	}
}

func TestPushRecoveryApprovalAfterSteering(t *testing.T) {
	t.Parallel()
	f := recoverySetup(t, true)
	original := f.expect(f.initial, "behind")
	first := f.recover("prepare", recoveryRequest{SourceID: f.initial.ID, Action: "rebase"})
	proposal := f.expect(first, "review")
	if proposal.Tests != "passed" || proposal.Summary != "I kept both changes." {
		t.Fatal(commitTestJSON(proposal))
	}
	revised := f.recover("steer", recoveryRequest{SourceID: first.ID, Action: "revise", Instruction: "keep mine"})
	failed := f.expect(revised, "review")
	if failed.Tests != "failed" || len(failed.Losses) == 0 {
		t.Fatal(commitTestJSON(failed))
	}
	for _, id := range []string{first.ID, revised.ID} {
		f.post("reject-"+id, commitOperationBody{Kind: "recovery", Recovery: &recoveryRequest{SourceID: id, Action: "approve"}}, http.StatusConflict)
	}
	manual := f.recover("edit", recoveryRequest{SourceID: revised.ID, Action: "revise", Edits: map[string]string{failed.Hunks[0].ID: "combined manually\n"}})
	final := f.expect(manual, "review")
	if final.Tests != "passed" || f.tip(f.dir) != original.HeadOID || f.tip(f.remote) != original.RemoteOID {
		t.Fatalf("preparation changed checkout or skipped checks: %s", commitTestJSON(final))
	}
	// The approved snapshot survives a reconnect to a restarted server.
	f.Component = New(f.h, nil)
	approved := f.recover("approve", recoveryRequest{SourceID: manual.ID, Action: "approve"})
	if approved.Status != "succeeded" || !approved.PublishResult.Pushed || f.tip(f.dir) != final.CandidateOID || f.tip(f.remote) != final.CandidateOID {
		t.Fatal(commitTestJSON(approved))
	}
}

func TestPushRecoveryRetainsReviewOnSigningFailure(t *testing.T) {
	t.Parallel()
	f := recoverySetup(t, true)
	original := f.expect(f.initial, "behind")
	commitAPIGit(t, f.dir, "config", "commit.gpgSign", "true")
	commitAPIGit(t, f.dir, "config", "gpg.program", filepath.Join(t.TempDir(), "missing"))
	first := f.recover("prepare", recoveryRequest{SourceID: f.initial.ID, Action: "rebase"})
	proposal := f.expect(first, "review")
	f.Component = New(f.h, nil)
	failed := f.recover("approve", recoveryRequest{SourceID: first.ID, Action: "approve"})
	retry := f.expect(failed, "review")
	if failed.ErrorKind != gitcommit.ErrSigning || proposal.SigningPolicy == "" || retry.CandidateOID != proposal.CandidateOID || retry.SigningPolicy != proposal.SigningPolicy {
		t.Fatal(commitTestJSON(failed))
	}
	commitAPIGit(t, f.dir, "config", "commit.gpgSign", "false")
	stale := f.recover("retry", recoveryRequest{SourceID: failed.ID, Action: "approve"})
	if stale.ErrorKind != gitcommit.ErrStale || f.tip(f.dir) != original.HeadOID || f.tip(f.remote) != original.RemoteOID {
		t.Fatal(commitTestJSON(stale))
	}
}

func TestPushRecoveryCancelOnlyDuringPreparation(t *testing.T) {
	t.Parallel()
	f := recoverySetup(t, true)
	f.h.start = make(chan struct{})
	id := f.post("prepare", commitOperationBody{Kind: "recovery", Recovery: &recoveryRequest{SourceID: f.initial.ID, Action: "rebase"}}, http.StatusAccepted)
	select {
	case <-f.h.start:
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not reach resolver")
	}
	if f.ActiveForSession(t.Context(), "commit-session") {
		t.Error("isolated preparation blocks chat")
	}
	w := httptest.NewRecorder()
	f.HandleCancelRecovery(w, "commit-session", id)
	if w.Code != http.StatusAccepted {
		t.Fatal(w.Body.String())
	}
	end := f.finish(id)
	if end.Status != "failed" || !strings.Contains(end.Error, "cancelled") || f.tip(f.dir) != f.initial.PublishResult.Recovery.HeadOID || f.tip(f.remote) != f.initial.PublishResult.Recovery.RemoteOID {
		t.Fatal(commitTestJSON(end))
	}
	w = httptest.NewRecorder()
	f.HandleCancelRecovery(w, "commit-session", id)
	if w.Code != http.StatusConflict {
		t.Fatal("accepted cancel after preparation")
	}
}

func TestRecoveryRequestAcceptsLargeManualRevision(t *testing.T) {
	t.Parallel()
	srv, _, dir := commitAPIServer(t)
	f := recoveryFixture{Component: srv, t: t, dir: dir}
	// A valid multi-file edit can exceed the ordinary commit body limit.
	// It should reach proposal validation and fail only on the missing source.
	edits := map[string]string{}
	for i := range 5 {
		edits[fmt.Sprint(i)] = strings.Repeat("x", 30<<10)
	}
	f.post("large-edit", commitOperationBody{Kind: "recovery", Recovery: &recoveryRequest{SourceID: "missing", Action: "revise", Edits: edits}}, http.StatusConflict)
	f.post("large-commit", commitOperationBody{Kind: "commit", Message: strings.Repeat("y", 140<<10)}, http.StatusBadRequest)
}

func TestRecoveryRequestBoundToProposal(t *testing.T) {
	t.Parallel()
	f, _, _ := commitAPIServer(t)
	src := &gitcommit.Recovery{State: "review", CandidateOID: "local", Tests: "passed"}
	f.commitOperations = map[string]*serveCommitOperation{operationMapKey("s", "id"): {SessionID: "s", PublishResult: &gitcommit.PublishResult{Recovery: src}}}
	for _, req := range []recoveryRequest{{SourceID: "id", Action: "approve", Instruction: "no"}, {Action: "rebase"}, {SourceID: "id", Action: "revise"}} {
		if req.valid() {
			t.Fatalf("accepted malformed request: %v", req)
		}
	}
	if _, err := f.recoverySourceLocked("other", &recoveryRequest{SourceID: "id", Action: "approve"}); err == nil {
		t.Fatal("approved another session's proposal")
	}
	if _, err := f.recoverySourceLocked("s", &recoveryRequest{SourceID: "id", Action: "revise", Edits: map[string]string{"bad": "override"}}); err == nil {
		t.Fatal("accepted unknown edit")
	}
}
