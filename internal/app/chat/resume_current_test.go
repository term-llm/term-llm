package chat

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestChatResumeDisallowedModelPreservesCurrentSession(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	ctx := context.Background()
	db := filepath.Join(dir, "sessions.db")
	store := sessiontest.Open(t, db)
	current := &session.Session{ID: session.NewID(), ProviderKey: "debug", Model: "fast", Mode: session.ModeChat, CWD: dir}
	target := &session.Session{ID: session.NewID(), ProviderKey: "debug", Model: "slow", Mode: session.ModeChat, CWD: dir}
	must.NoErr(t, store.Create(ctx, current))
	must.NoErr(t, store.Create(ctx, target))
	must.NoErr(t, store.SetCurrent(ctx, current.ID))

	r := testInvocation()
	r.deps.SessionStore.DBPath = db
	r.deps.ResolveApproval = func(cfg *config.Config, persisted *session.SessionApprovalMode, carried *tools.ApprovalMode, _ string) (approval.ResolvedMode, error) {
		return approval.Resolve(approval.ResolutionInput{Surface: approval.SurfaceChat, Config: cfg, Session: persisted, CLI: carried})
	}
	cfg := &config.Config{
		DefaultProvider: "debug",
		Providers:       map[string]config.ProviderConfig{"debug": {Model: "fast", AllowedModels: []string{"fast"}}},
		Sessions:        config.SessionsConfig{Enabled: true},
	}
	rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{resumeRequested: true, resumeID: target.ID, config: cfg}, nil)
	if rt != nil {
		t.Cleanup(rt.cleanupResources)
		t.Fatal("resume built a runtime for a disallowed model")
	}
	if err == nil || !strings.Contains(err.Error(), `model "debug:slow" is not allowed by providers.debug.allowed_models`) {
		t.Fatalf("resume error = %v, want provider model rejection", err)
	}

	got, err := store.GetCurrent(ctx)
	must.NoErr(t, err)
	if got == nil {
		t.Fatal("failed resume cleared the current session")
	}
	if got.ID != current.ID {
		t.Fatalf("current session after failed resume = %q, want %q", got.ID, current.ID)
	}
}
