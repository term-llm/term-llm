package serve

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

type recordingStateImporter struct {
	*mockprovider.MockProvider
	imported []byte
	resets   int
}

func (p *recordingStateImporter) ImportProviderState(data []byte) error {
	p.imported = append([]byte(nil), data...)
	return nil
}

func (p *recordingStateImporter) ResetConversation() {
	p.resets++
}

type failingParentStateStore struct {
	session.Store
	childID  string
	parentID string
	err      error
}

func (s *failingParentStateStore) SaveProviderState(ctx context.Context, id, key string, state []byte) error {
	return s.Store.(session.ProviderStateStore).SaveProviderState(ctx, id, key, state)
}

func (s *failingParentStateStore) DeleteProviderState(ctx context.Context, id, key string) error {
	return s.Store.(session.ProviderStateStore).DeleteProviderState(ctx, id, key)
}

func (s *failingParentStateStore) LoadProviderState(ctx context.Context, id, key string) ([]byte, error) {
	if id == s.parentID {
		return nil, s.err
	}
	return s.Store.(session.ProviderStateStore).LoadProviderState(ctx, id, key)
}

func setupTipForkProviderStateFixture(t *testing.T) (*session.SQLiteStore, *session.Session, session.BranchResult) {
	t.Helper()
	ctx := context.Background()
	store, err := session.NewSQLiteStore(session.Config{
		Enabled: true,
		Path:    filepath.Join(t.TempDir(), "sessions.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	parent := &session.Session{ID: "parent-sess", Provider: "claude-bin", ProviderKey: "claude-bin", Model: "opus", Status: session.StatusComplete}
	if err := store.Create(ctx, parent); err != nil {
		t.Fatal(err)
	}
	u1 := session.NewMessage(parent.ID, core.UserText("hello"), -1)
	if err := store.AddMessage(ctx, parent.ID, u1); err != nil {
		t.Fatal(err)
	}
	a1 := session.NewMessage(parent.ID, core.AssistantText("world"), -1)
	if err := store.AddMessage(ctx, parent.ID, a1); err != nil {
		t.Fatal(err)
	}
	parentState, _ := json.Marshal(map[string]any{
		"session_id":        "claude-native-1",
		"owner":             parent.ID,
		"messages_sent":     2,
		"transcript_digest": "digest-turn-1",
	})
	if err := store.SaveProviderState(ctx, parent.ID, "claude-bin", parentState); err != nil {
		t.Fatal(err)
	}
	child, err := store.CreateBranch(ctx, parent.ID, session.CreateBranchOptions{AnchorMessageID: a1.ID})
	if err != nil {
		t.Fatal(err)
	}
	return store, parent, child
}

func TestRestoreProviderStateValidatesParentFreshnessForTipFork(t *testing.T) {
	ctx := context.Background()
	store, parent, child := setupTipForkProviderStateFixture(t)

	// Case 1: Parent has NOT moved on -> child restores the fork state cleanly.
	importer := &recordingStateImporter{MockProvider: mockprovider.NewMockProvider("claude-bin")}
	rt := &serveRuntime{store: store, provider: importer, providerKey: "claude-bin"}
	rt.restoreProviderState(ctx, child.Session.ID)
	if len(importer.imported) == 0 {
		t.Fatal("expected fresh tip-fork child to import inherited provider state")
	}

	// Case 2: Parent advances to turn 2 -> child MUST NOT import stale fork state.
	advancedParent, _ := json.Marshal(map[string]any{
		"session_id":        "claude-native-1",
		"owner":             parent.ID,
		"messages_sent":     4,
		"transcript_digest": "digest-turn-2",
	})
	if err := store.SaveProviderState(ctx, parent.ID, "claude-bin", advancedParent); err != nil {
		t.Fatal(err)
	}
	staleImporter := &recordingStateImporter{MockProvider: mockprovider.NewMockProvider("claude-bin")}
	staleRT := &serveRuntime{store: store, provider: staleImporter, providerKey: "claude-bin"}
	staleRT.restoreProviderState(ctx, child.Session.ID)
	if len(staleImporter.imported) != 0 {
		t.Fatalf("stale tip-fork child imported outdated parent fork state: %s", staleImporter.imported)
	}
	if staleImporter.resets != 1 {
		t.Fatalf("resets = %d, want 1 to clear any in-memory pending fork", staleImporter.resets)
	}
	remaining, err := store.LoadProviderState(ctx, child.Session.ID, "claude-bin")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("stale child provider state was not purged: %q (%v)", remaining, err)
	}
}

func TestRestoreProviderStateBlocksForkWhenParentIsMidTurnWithUnchangedStateRow(t *testing.T) {
	ctx := context.Background()

	t.Run("parent active run in process", func(t *testing.T) {
		store, parent, child := setupTipForkProviderStateFixture(t)
		importer := &recordingStateImporter{MockProvider: mockprovider.NewMockProvider("claude-bin")}
		rt := &serveRuntime{
			store:       store,
			provider:    importer,
			providerKey: "claude-bin",
			sessionRunActive: func(id string) bool {
				return id == parent.ID
			},
		}
		rt.restoreProviderState(ctx, child.Session.ID)
		if len(importer.imported) != 0 || importer.resets != 1 {
			t.Fatalf("child forked while parent had active run: imported=%q resets=%d", importer.imported, importer.resets)
		}
	})

	t.Run("parent persisted new user message before state row updated via LoggingStore", func(t *testing.T) {
		store, parent, child := setupTipForkProviderStateFixture(t)
		// Wrap with LoggingStore (matching production serve_start.go) so we verify
		// IsBranchParentAtForkTip is forwarded through the decorator.
		loggedStore := session.NewLoggingStore(store, nil)
		// Simulate parent starting turn 2: user message persisted, provider state row NOT updated yet.
		if err := store.AddMessage(ctx, parent.ID, session.NewMessage(parent.ID, core.UserText("parent turn 2 started"), -1)); err != nil {
			t.Fatal(err)
		}
		importer := &recordingStateImporter{MockProvider: mockprovider.NewMockProvider("claude-bin")}
		rt := &serveRuntime{store: loggedStore, provider: importer, providerKey: "claude-bin"}
		rt.restoreProviderState(ctx, child.Session.ID)
		if len(importer.imported) != 0 || importer.resets != 1 {
			t.Fatalf("child forked after parent persisted turn 2 message: imported=%q resets=%d", importer.imported, importer.resets)
		}
	})

	t.Run("transient parent load error skips import without deleting child row", func(t *testing.T) {
		store, parent, child := setupTipForkProviderStateFixture(t)
		wrapped := &failingParentStateStore{Store: store, childID: child.Session.ID, parentID: parent.ID, err: errors.New("sqlite busy")}
		importer := &recordingStateImporter{MockProvider: mockprovider.NewMockProvider("claude-bin")}
		rt := &serveRuntime{store: wrapped, provider: importer, providerKey: "claude-bin"}
		rt.restoreProviderState(ctx, child.Session.ID)
		if len(importer.imported) != 0 {
			t.Fatal("child imported state despite parent load error")
		}
		stillPresent, err := store.LoadProviderState(ctx, child.Session.ID, "claude-bin")
		if err != nil || len(stillPresent) == 0 {
			t.Fatalf("transient error destroyed child provider state row: %q (%v)", stillPresent, err)
		}
	})
}
