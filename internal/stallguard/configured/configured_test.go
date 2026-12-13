package configured

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/classify/backends"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

type testBackend struct{}

func (testBackend) Classify(context.Context, classify.Request) (*classify.Response, error) {
	p := 0.0
	return &classify.Response{Answers: map[string]classify.Answer{"turn_complete": {Type: classify.TypeNoul, Noul: &p}}}, nil
}
func (testBackend) ListModels(context.Context) (*classify.ModelsResponse, error) { return nil, nil }

func TestConfiguredStallGuard(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	cfg := &config.Config{
		StallGuard: config.StallGuardConfig{TimeoutMS: 2345, Threshold: 0.2, MaxNudges: 1},
		Classify: config.ClassifyConfig{DefaultProvider: "local", Providers: map[string]config.ClassifyProviderConfig{
			"local": {Type: config.ClassifyProviderTypeSafe, Model: "fixture", APIKey: "${STALL_GUARD_TEST_KEY}", BaseURL: "https://classifier.invalid"},
			"nokey": {Type: config.ClassifyProviderTypeSafe, BaseURL: "https://classifier.invalid"},
		}},
	}
	var opens int
	factory := func(conn backends.Connection) (classify.Backend, error) {
		opens++
		if conn.Timeout != 2345*time.Millisecond || conn.APIKey != "fixture-key" || conn.BaseURL != "https://classifier.invalid" {
			t.Error("unexpected backend connection")
		}
		return testBackend{}, nil
	}
	for _, name := range []string{"not-configured", "nokey"} {
		cfg.StallGuard.Provider = name
		if g := New(cfg, factory); g != nil {
			t.Errorf("gate for %s should be nil", name)
		}
	}
	cfg.StallGuard.Provider = ""
	t.Setenv("STALL_GUARD_TEST_KEY", "fixture-key")
	g := New(cfg, factory)
	if g == nil || opens != 0 {
		t.Fatal("usable classifier should be opened lazily")
	}
	for range 2 {
		if cont, detail := g.ReviewStop(context.Background(), engine.StopReview{Threshold: 0.2}); !cont {
			t.Fatalf("review stopped: %s", detail)
		}
	}
	if opens != 1 {
		t.Errorf("factory opened %d times, want one", opens)
	}
}
