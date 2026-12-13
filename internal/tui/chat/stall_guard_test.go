package chat

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

type testStallGate struct{}

func (*testStallGate) ReviewStop(context.Context, engine.StopReview) (bool, string) { return true, "" }

func TestReplaceEnginePreservesStallGuard(t *testing.T) {
	old := engine.NewEngine(mockprovider.NewMockProvider("old"), nil)
	gate := &testStallGate{}
	old.SetStallGuard(engine.StallGuardOptions{Gate: gate, Policy: func(provider, model string) engine.StallGuardPolicy {
		if provider == "new" && model == "model" {
			return engine.StallGuardPolicy{MaxNudges: 2, Threshold: 0.5}
		}
		return engine.StallGuardPolicy{}
	}})
	m := &Model{engine: old}
	provider := mockprovider.NewMockProvider("new")
	m.replaceEngine(engine.NewEngine(provider, nil))
	got := m.engine.StallGuard()
	if got.Gate != gate || got.Policy == nil || got.Policy(provider.Name(), "model").MaxNudges != 2 {
		t.Fatal("replacement lost the gate or the policy for the new provider")
	}
}
