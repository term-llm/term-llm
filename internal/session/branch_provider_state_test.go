package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestCreateBranchTipForkInheritsForkSafeProviderStateOnly(t *testing.T) {
	ctx := context.Background()
	store, source := newBranchTestStore(t)
	u1 := addBranchTestMessage(t, store, source.ID, core.UserText("turn one"))
	a1 := addBranchTestMessage(t, store, source.ID, core.AssistantText("answer one"))
	_ = addBranchTestMessage(t, store, source.ID, core.UserText("turn two"))
	a2 := addBranchTestMessage(t, store, source.ID, core.AssistantText("answer two"))

	agyState, _ := json.Marshal(map[string]any{
		"format":       "acp",
		"sessionID":    "agy-native-1",
		"sessionDir":   "/tmp/agy/sessions/dir1",
		"transcriptID": "digest-1",
		"messagesSent": 4,
		"inFlight":     false,
		"owner":        source.ID,
	})
	claudeState, _ := json.Marshal(map[string]any{
		"session_id":        "claude-native-1",
		"owner":             source.ID,
		"messages_sent":     4,
		"transcript_digest": "claude-digest-1",
		"working_dir":       "/tmp/work",
	})
	inFlightAgy, _ := json.Marshal(map[string]any{
		"format":       "acp",
		"sessionID":    "agy-inflight",
		"sessionDir":   "/tmp/agy/sessions/dir2",
		"transcriptID": "digest-2",
		"messagesSent": 4,
		"inFlight":     true,
		"owner":        source.ID,
	})
	foreignClaude, _ := json.Marshal(map[string]any{
		"session_id":        "claude-foreign",
		"owner":             "other-session",
		"messages_sent":     4,
		"transcript_digest": "claude-digest-2",
	})

	for key, raw := range map[string][]byte{
		"agy-bin":        agyState,
		"claude-bin":     claudeState,
		"agy-inflight":   inFlightAgy,
		"claude-foreign": foreignClaude,
		"legacy-agy":     []byte(`{"sessionID":"old","owner":"` + source.ID + `"}`),
		"mock":           []byte(`{"opaque":true}`),
	} {
		if err := store.SaveProviderState(ctx, source.ID, key, raw); err != nil {
			t.Fatalf("save %s: %v", key, err)
		}
	}

	// Tip fork: copies fork-safe agy-bin and claude-bin only.
	tipBranch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{AnchorMessageID: a2.ID})
	if err != nil {
		t.Fatal(err)
	}
	gotAgy, err := store.LoadProviderState(ctx, tipBranch.Session.ID, "agy-bin")
	if err != nil || string(gotAgy) != string(agyState) {
		t.Fatalf("tip agy-bin state = %q, %v; want %q", gotAgy, err, agyState)
	}
	gotClaudeRaw, err := store.LoadProviderState(ctx, tipBranch.Session.ID, "claude-bin")
	if err != nil || len(gotClaudeRaw) == 0 {
		t.Fatalf("tip claude-bin state = %q, %v", gotClaudeRaw, err)
	}
	var gotClaude map[string]any
	if err := json.Unmarshal(gotClaudeRaw, &gotClaude); err != nil {
		t.Fatal(err)
	}
	if gotClaude["fork_session"] != true || gotClaude["owner"] != source.ID || gotClaude["session_id"] != "claude-native-1" {
		t.Fatalf("tip claude-bin state missing fork_session/owner: %+v", gotClaude)
	}
	for _, excluded := range []string{"agy-inflight", "claude-foreign", "legacy-agy", "mock"} {
		state, err := store.LoadProviderState(ctx, tipBranch.Session.ID, excluded)
		if err != nil || len(state) != 0 {
			t.Fatalf("non-forkable state %q leaked to tip branch: %q (%v)", excluded, state, err)
		}
	}

	// Mid-conversation fork (at a1, before turn two): must NOT copy any provider state.
	midBranch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{AnchorMessageID: a1.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"agy-bin", "claude-bin"} {
		state, err := store.LoadProviderState(ctx, midBranch.Session.ID, key)
		if err != nil || len(state) != 0 {
			t.Fatalf("mid-conversation branch unexpectedly inherited %s state: %q (%v)", key, state, err)
		}
	}

	// Empty fork (AnchorMessageID == 0) and user-only prefix without assistant: must NOT copy.
	emptyBranch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{AnchorMessageID: 0})
	if err != nil {
		t.Fatal(err)
	}
	if state, err := store.LoadProviderState(ctx, emptyBranch.Session.ID, "agy-bin"); err != nil || len(state) != 0 {
		t.Fatalf("empty branch inherited agy-bin state: %q (%v)", state, err)
	}
	_ = u1
}
