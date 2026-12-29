package serve

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func isolateChatGPT(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
}

func TestSignedOutChatGPTListsModelsWithoutLogin(t *testing.T) {
	isolateChatGPT(t)
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"chatgpt": {Model: "gpt-6.1-sol-medium"}}}
	s := &serveServer{cfgRef: cfg, shutdownCh: make(chan struct{})}
	models, name, err := s.listModels(t.Context(), "chatgpt", true)
	must.NoErr(t, err, "signed-out listing")
	if len(s.modelsProviders) != 0 {
		t.Fatal("signed-out listing created the provider, which starts a login")
	}
	names := map[string]any{}
	for _, row := range modelcatalog.Rows(cfg, name, models) {
		names[row["id"].(string)] = row["display_name"]
	}
	if names["gpt-6.1-sol"] != "GPT-6.1 Sol" {
		t.Errorf("gpt-6.1-sol is named %v", names["gpt-6.1-sol"])
	}
	if _, found := names["gpt-6.1-sol-medium"]; found {
		t.Error("the configured effort variant is listed as a model")
	}
}

type orderedModelLister struct {
	core.Provider
	calls   atomic.Int32
	release chan struct{}
}

func (p *orderedModelLister) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	p.calls.Add(1)
	select {
	case <-p.release:
		return []core.ModelInfo{{ID: "gpt-9-new"}, {ID: "codex-auto-review", Hidden: true}, {ID: "gpt-6-luna"}, {ID: "gpt-6.1-sol"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestConcurrentChatGPTListingsShareOneRequest(t *testing.T) {
	isolateChatGPT(t)
	must.NoErr(t, credentials.SaveChatGPTCredentials(&credentials.ChatGPTCredentials{AccessToken: "test"}))
	synctest.Test(t, func(t *testing.T) {
		provider := &orderedModelLister{release: make(chan struct{})}
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"chatgpt": {Model: "gpt-6.1-sol-medium"}}}
		s := &serveServer{cfgRef: cfg, shutdownCh: make(chan struct{}), modelsProviders: map[string]core.Provider{"chatgpt": provider}}

		abandoned, abandon := context.WithCancel(t.Context())
		go func() { _, _, _ = s.listModels(abandoned, "chatgpt", false) }()
		synctest.Wait()
		var wg sync.WaitGroup
		results := make([][]core.ModelInfo, 3)
		for i := range results {
			wg.Go(func() { results[i], _, _ = s.listModels(t.Context(), "chatgpt", false) })
		}
		synctest.Wait()
		abandon()
		synctest.Wait()
		close(provider.release)
		wg.Wait()

		if calls := provider.calls.Load(); calls != 1 {
			t.Errorf("listed %d times, want 1", calls)
		}
		for _, models := range results {
			var ids []string
			for _, row := range modelcatalog.Rows(cfg, "chatgpt", models) {
				ids = append(ids, row["id"].(string))
			}
			if want := []string{"gpt-6.1-sol", "gpt-9-new", "gpt-6-luna"}; !slices.Equal(ids, want) {
				t.Errorf("models = %q, want the default, then the service's order %q", ids, want)
			}
		}
	})
}

func TestHiddenModelStaysListedWhenConfigured(t *testing.T) {
	hidden := []core.ModelInfo{{ID: "gpt-6-luna"}, {ID: "codex-auto-review", Hidden: true}}
	for name, pc := range map[string]config.ProviderConfig{
		"default":       {Model: "codex-auto-review"},
		"allowed model": {AllowedModels: []string{"codex-auto-review"}},
	} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"chatgpt": pc}}
		rows := modelcatalog.Rows(cfg, "chatgpt", hidden)
		if !slices.ContainsFunc(rows, func(row map[string]any) bool { return row["id"] == "codex-auto-review" }) {
			t.Errorf("%s: the configured hidden model is missing from %v", name, rows)
		}
	}
}

func TestListingWithARejectedLoginNeverPrompts(t *testing.T) {
	isolateChatGPT(t)
	must.NoErr(t, credentials.SaveCopilotCredentials(&credentials.CopilotCredentials{AccessToken: "test", ExpiresAt: 1}))
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{"copilot": {Model: "gpt-5.5"}}}
	s := &serveServer{cfgRef: cfg, shutdownCh: make(chan struct{})}
	if _, _, err := s.getModelsProvider("copilot"); !errors.Is(err, llm.ErrSignInRequired) {
		t.Fatalf("expired login error = %v, want sign in required", err)
	}
	models, _, err := s.listModels(t.Context(), "copilot", true)
	must.NoErr(t, err, "listing with an expired login")
	if !slices.ContainsFunc(models, func(m core.ModelInfo) bool { return m.ID == "gpt-5.5" }) {
		t.Errorf("models = %+v, want the configured model", models)
	}
}
