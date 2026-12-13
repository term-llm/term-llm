package serve

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

func TestServeTurnSystemPromptPersistenceAcrossCompactionAndReload(t *testing.T) {
	for _, tc := range []struct {
		name              string
		selected          bool
		wantCompactedRows []string
		wantReloadPrompt  string
	}{
		{name: "prepared", selected: true, wantReloadPrompt: "after reload"},
		{name: "legacy", wantCompactedRows: []string{"before reload"}, wantReloadPrompt: "before reload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
			id := session.NewID()
			assertTurn := func(prompt, user, wantPrompt string) {
				t.Helper()
				provider := mockprovider.NewMockProvider("mock").AddTextResponse("answer")
				rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, nil), systemPrompt: prompt}
				defer rt.Close()
				if tc.selected {
					rt.inputs.Store(&SessionInputSelection{Prompt: prompt})
				}
				if _, err := rt.Run(ctx, true, false, []core.Message{core.UserText(user)}, core.Request{SessionID: id}); err != nil {
					t.Fatal(err)
				}
				var prompts []string
				for _, message := range provider.Requests[0].Messages {
					if message.Role == core.RoleSystem {
						prompts = append(prompts, core.MessageText(message))
					}
				}
				if !slices.Equal(prompts, []string{wantPrompt}) {
					t.Fatalf("provider system prompts = %q, want exactly %q", prompts, wantPrompt)
				}
			}
			activeSystemRows := func() (*session.Session, []string) {
				t.Helper()
				sess, err := store.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := session.LoadActiveMessages(ctx, store, sess)
				if err != nil {
					t.Fatal(err)
				}
				var prompts []string
				for _, row := range rows {
					if row.Role == core.RoleSystem {
						prompts = append(prompts, row.TextContent)
					}
				}
				return sess, prompts
			}
			assertTurn("initial prompt", "first turn", "initial prompt")
			sess, prompts := activeSystemRows()
			if !slices.Equal(prompts, []string{"initial prompt"}) {
				t.Fatalf("first turn did not persist its prompt: %q", prompts)
			}
			// ApplyCompaction deliberately omits the leading system row from
			// the durable tail. A fresh runtime must inject its selected prompt.
			if _, _, _, err := session.ApplyCompaction(ctx, store, sess, nil, &engine.CompactionResult{
				NewMessages: []core.Message{core.SystemText("initial prompt"), core.UserText("summary"), core.AssistantText("summary received")},
			}); err != nil {
				t.Fatal(err)
			}
			assertTurn("before reload", "after compaction", "before reload")
			if _, rows := activeSystemRows(); !slices.Equal(rows, tc.wantCompactedRows) {
				t.Fatalf("compacted system rows = %q, want %q", rows, tc.wantCompactedRows)
			}
			assertTurn("after reload", "follow-up", tc.wantReloadPrompt)
			if _, rows := activeSystemRows(); !slices.Equal(rows, tc.wantCompactedRows) {
				t.Fatalf("reload inserted duplicate or stale system rows: %q", rows)
			}
		})
	}
}
