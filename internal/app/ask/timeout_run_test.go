package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

// A --timeout deadline is not a successful run: scripted consumers of --json
// must see an error event and a failing exit, not a bare stats/done.
func TestAskJSONTimeoutReportsError(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	configDir := filepath.Join(configHome, "term-llm")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	configYAML := "default_provider: mock\nproviders:\n  mock:\n    model: mock-model\nsessions:\n  enabled: false\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	provider := mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{Delay: time.Hour})
	var stdout, stderr bytes.Buffer
	deps := testDependencies(&stdout, &stderr)
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
	opts := Options{JSON: true, Text: true, MaxTurns: 5, Timeout: 50 * time.Millisecond}

	err := Run(context.Background(), []string{"work forever"}, opts, deps)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Run() error = %v, want timeout error\nstderr: %s", err, stderr.String())
	}

	var types []string
	var errorMessage string
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		kind, _ := event["type"].(string)
		types = append(types, kind)
		if kind == "error" {
			errorMessage, _ = event["message"].(string)
		}
	}
	if !strings.Contains(errorMessage, "timed out") {
		t.Fatalf("error event message = %q, want timeout; events = %v", errorMessage, types)
	}
	if n := len(types); n < 2 || types[n-2] != "stats" || types[n-1] != "done" {
		t.Fatalf("events = %v, want stats,done last", types)
	}
	if strings.Count(stdout.String(), `"type":"done"`) != 1 {
		t.Fatalf("events = %v, want exactly one done", types)
	}
}
