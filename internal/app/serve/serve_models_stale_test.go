package serve

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type failingModelLister struct {
	core.Provider
	err error
}

func (p *failingModelLister) ListModels(context.Context) ([]core.ModelInfo, error) {
	if p.err != nil {
		return nil, p.err
	}
	return []core.ModelInfo{{ID: "opus", DisplayName: "Opus 5.6"}, {ID: "claude-opus-5", DisplayName: "Opus 5", OtherVersion: true}}, nil
}

func TestFailedModelRefreshKeepsLastList(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	provider := &failingModelLister{}
	s := &serveServer{
		cfgRef:          &config.Config{Providers: map[string]config.ProviderConfig{"claude-bin": {}}},
		modelsProviders: map[string]core.Provider{"claude-bin": provider},
		shutdownCh:      make(chan struct{}),
	}
	first, _, err := s.listModels(t.Context(), "claude-bin", true)
	must.NoErr(t, err, "first listing")
	s.modelsCache.Store("claude-bin", first, time.Time{}, 0)
	provider.err = errors.New("claude timed out")

	got, _, err := s.listModels(t.Context(), "claude-bin", true)
	must.NoErr(t, err, "failed refresh")
	if len(got) != 2 || got[0].DisplayName != "Opus 5.6" || !got[1].OtherVersion {
		t.Fatalf("models after a failed refresh = %+v, want the last list", got)
	}
}
