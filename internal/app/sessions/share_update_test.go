package sessions

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	sharepkg "github.com/term-llm/term-llm/internal/share"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestSessionShareFailedUpdateDoesNotRepublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := sessiontest.Open(t, path)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	sess := &session.Session{ID: session.NewID(), Mode: session.ModeChat, Provider: "mock", Model: "mock", CreatedAt: now, UpdatedAt: now}
	must.NoErr(t, store.Create(ctx, sess))
	previous := &session.ShareState{Provider: "mock", ID: "saved", URL: "https://share.example/saved", Scope: session.ShareScopeSession, Visibility: "private", SharedAt: now, UpdatedAt: now}
	must.NoErr(t, session.UpdateShare(ctx, store, sess.ID, previous))

	publisher := &rejectingShareUpdate{err: errors.New("provider rejected update")}
	a := App{Deps: Deps{
		LoadConfig:         func() (*config.Config, error) { return &config.Config{}, nil },
		SessionStoreConfig: func(*config.Config) session.Config { return session.Config{Enabled: true, Path: path} },
		NewSharePublisher:  func(config.ShareConfig) (sharepkg.Publisher, error) { return publisher, nil },
	}}
	cmd := &cli.Command{}
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := a.Share(cmd, []string{sess.ID}); !errors.Is(err, publisher.err) {
		t.Fatalf("Share returned %v, want update error", err)
	}
	if publisher.creates != 0 || publisher.id != previous.ID || publisher.visibility != sharepkg.VisibilityPrivate {
		t.Fatalf("creates=%d, updated ID=%q, requested visibility=%q; want no create and an update of the private share", publisher.creates, publisher.id, publisher.visibility)
	}
	stored, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if stored.Share == nil || stored.Share.URL != previous.URL || !stored.Share.UpdatedAt.Equal(previous.UpdatedAt) {
		t.Fatalf("failed update changed saved share: %+v", stored.Share)
	}
}

type rejectingShareUpdate struct {
	err        error
	creates    int
	id         string
	visibility sharepkg.Visibility
}

func (*rejectingShareUpdate) Capabilities(context.Context) (sharepkg.Capabilities, error) {
	return sharepkg.Capabilities{
		Protocol: sharepkg.Protocol, Version: sharepkg.Version,
		Provider:          sharepkg.Provider{ID: "mock", Name: "Mock"},
		Operations:        []sharepkg.Operation{sharepkg.OperationCreate, sharepkg.OperationUpdate},
		Visibilities:      []sharepkg.Visibility{sharepkg.VisibilityPublic, sharepkg.VisibilityPrivate},
		DefaultVisibility: sharepkg.VisibilityPublic,
	}, nil
}

func (p *rejectingShareUpdate) Create(context.Context, sharepkg.Request) (sharepkg.Result, error) {
	p.creates++
	return sharepkg.Result{}, errors.New("unexpected create")
}

func (p *rejectingShareUpdate) Update(_ context.Context, id string, req sharepkg.Request) (sharepkg.Result, error) {
	p.id, p.visibility = id, req.Visibility
	return sharepkg.Result{}, p.err
}
