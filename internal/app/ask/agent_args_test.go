package ask

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAskAgentArguments(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Chdir(t.TempDir())
	configDir := filepath.Join(configHome, "term-llm")
	agentDir := filepath.Join(configDir, "agents", "reviewer")
	must.NoErr(t, os.MkdirAll(agentDir, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte("name: reviewer\nmodel: review-model\n"), 0o600))
	const configYAML = `default_provider: mock
providers:
  mock:
    model: default-model
sessions:
  enabled: false
skills:
  enabled: false
`
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0o600))

	for _, tc := range []struct {
		name  string
		agent string
		args  []string
		want  string
	}{
		{"explicit agent preserves annotation", "reviewer", []string{"Explain", "Java", "@Deprecated"}, "Explain Java @Deprecated"},
		{"positional shortcut", "", []string{"Explain", "Java", "@reviewer"}, "Explain Java"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("done")
			var output bytes.Buffer
			deps := testDependencies(&output, &output)
			deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
			opts := Options{Agent: tc.agent, Text: true, Porcelain: true, MaxTurns: 5}
			if err := Run(t.Context(), tc.args, opts, deps); err != nil {
				t.Fatalf("ask: %v\n%s", err, &output)
			}
			requests := provider.RecordedRequests()
			if len(requests) != 1 {
				t.Fatalf("provider received %d requests, want 1", len(requests))
			}
			if got := requests[0].Model; got != "review-model" {
				t.Errorf("model = %q, want reviewer agent's review-model", got)
			}
			for _, msg := range requests[0].Messages {
				if msg.Role == core.RoleUser {
					if got := core.MessageText(msg); got != tc.want {
						t.Errorf("user message = %q, want %q", got, tc.want)
					}
					return
				}
			}
			t.Fatal("provider received no user message")
		})
	}
}
