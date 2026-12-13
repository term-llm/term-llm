package commitops

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/restart"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type testHost struct {
	store           session.Store
	responseSession string
	skillSessions   []string
}

func (h *testHost) Store() session.Store { return h.store }
func (h *testHost) ResolveCheckout(_ context.Context, sess session.Session) (string, string, error) {
	return sess.CWD, "", nil
}
func (h *testHost) ActiveResponseBlocker(sessionID, checkout string) string {
	id := h.responseSession
	if id == "" {
		return ""
	}
	if id == sessionID {
		return id
	}
	if checkout != "" {
		sess, err := h.store.Get(context.Background(), id)
		if err == nil && sess != nil && CanonicalCheckout(sess.CWD) == checkout {
			return id
		}
	}
	return ""
}
func (h *testHost) ActiveSkillSessions() []string { return h.skillSessions }
func (h *testHost) ChildRunner(context.Context, string) (runpkg.ChildRunner, error) {
	return nil, errors.New("no child runner in commit operation tests")
}
func (h *testHost) RecoveryTestCommand(string) []string { return nil }
func (h *testHost) MessageAgent() string                { return "commit-message" }
func (h *testHost) AdmitWork(w http.ResponseWriter, r *http.Request) (context.Context, func(), bool) {
	ctx, release, err := restart.Default.Root(context.WithoutCancel(r.Context()))
	if err != nil {
		panic(err)
	}
	return ctx, release, true
}

func newEmptyGitRepoForTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	commitAPIGit(t, dir, "init", "-q")
	commitAPIGit(t, dir, "config", "user.name", "Test")
	commitAPIGit(t, dir, "config", "user.email", "test@example.com")
	return dir
}

func newCommitRepoForTest(t *testing.T) string {
	t.Helper()
	dir := newEmptyGitRepoForTest(t)
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAPIGit(t, dir, "add", "-A")
	commitAPIGit(t, dir, "commit", "-qm", "base")
	return dir
}
