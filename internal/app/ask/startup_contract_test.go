package ask

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestAskRequiresApprovalResolverAfterValidationAndConfig(t *testing.T) {
	configErr := errors.New("invalid config")
	deps := testDependencies(io.Discard, io.Discard)
	deps.ResolveApproval = nil
	deps.LoadConfig = func() (*config.Config, error) { return nil, configErr }
	opts := Options{Progressive: true, StopWhen: "invalid"}
	if err := Run(context.Background(), nil, opts, deps); err == nil || errors.Is(err, configErr) || strings.Contains(err.Error(), "resolver") {
		t.Fatalf("validation must win: %v", err)
	}
	opts = Options{}
	if err := Run(context.Background(), nil, opts, deps); !errors.Is(err, configErr) {
		t.Fatalf("config must win: %v", err)
	}
	deps.LoadConfig = func() (*config.Config, error) { return &config.Config{}, nil }
	if err := Run(context.Background(), nil, opts, deps); err == nil || err.Error() != "ask approval resolver is required" {
		t.Fatalf("missing resolver: %v", err)
	}
}

func TestAskResumeInputFailurePreservesCurrentSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	workspace := t.TempDir()
	t.Chdir(workspace)

	path := filepath.Join(t.TempDir(), "sessions.db")
	store := sessiontest.Open(t, path)
	ctx := t.Context()
	current := &session.Session{ID: session.NewID(), CWD: workspace, Status: session.StatusComplete}
	target := &session.Session{ID: session.NewID(), CWD: workspace, Status: session.StatusComplete}
	must.NoErr(t, store.Create(ctx, current))
	must.NoErr(t, store.Create(ctx, target))
	must.NoErr(t, store.SetCurrent(ctx, current.ID))

	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "mock-model"}},
		Ask:             testAskConfig(),
	}
	cfg.Sessions.Enabled, cfg.Sessions.Path = true, path
	provider := mockprovider.NewMockProvider("mock")
	readErr := errors.New("stdin read failed")
	deps := testDependencies(io.Discard, io.Discard)
	deps.LoadConfig = func() (*config.Config, error) { return cfg, nil }
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
	deps.Stdin, deps.HasStdin = iotest.ErrReader(readErr), true
	opts := Options{Resume: target.ID, Changed: FlagState{Resume: true}, Porcelain: true}
	if err := Run(ctx, []string{"continue"}, opts, deps); !errors.Is(err, readErr) {
		t.Fatalf("Run() error = %v, want stdin read failure", err)
	}
	if len(provider.RecordedRequests()) != 0 {
		t.Error("rejected resume invoked the provider")
	}

	got, err := store.GetCurrent(ctx)
	must.NoErr(t, err)
	if got == nil || got.ID != current.ID {
		t.Errorf("rejected resume did not retain current session %s (selected target %t)", current.ID, got != nil && got.ID == target.ID)
	}
	saved, err := store.Get(ctx, target.ID)
	must.NoErr(t, err)
	if saved.Status != session.StatusComplete || saved.UserTurns != 0 {
		t.Errorf("rejected target status = %q, user turns = %d; want complete and 0", saved.Status, saved.UserTurns)
	}
}
