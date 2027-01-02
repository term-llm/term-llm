package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/ask"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCaptureAskInvocationFreezesInputs(t *testing.T) {
	oldFiles, oldTools, oldSearch := askFiles, askTools, askSearch
	oldDB, oldNoSession, oldRaw, oldStats := sessionDBPath, noSession, debugRaw, showStats
	t.Cleanup(func() {
		askFiles, askTools, askSearch = oldFiles, oldTools, oldSearch
		sessionDBPath, noSession, debugRaw, showStats = oldDB, oldNoSession, oldRaw, oldStats
	})
	askFiles, askTools, askSearch = []string{"before"}, "", false
	sessionDBPath, noSession, debugRaw, showStats = "captured.db", true, true, true
	command := &cli.Command{}
	for _, name := range []string{"resume", "tools", "system-message", "mcp"} {
		command.Flags().String(name, "", "")
		_ = command.Flags().Set(name, "")
	}
	command.Flags().Bool("search", true, "")
	_ = command.Flags().Set("search", "false")
	command.Flags().Int("max-turns", 50, "")
	_ = command.Flags().Set("max-turns", "0")
	var out, errOut bytes.Buffer
	input := strings.NewReader("input")
	command.SetIn(input)
	command.SetOut(&out)
	command.SetErr(&errOut)
	opts, deps := captureAskInvocation(command)
	askFiles[0], askTools, askSearch = "after", "shell", true
	sessionDBPath, noSession, debugRaw, showStats = "later.db", false, false, false
	if opts.Files[0] != "before" || opts.Tools != "" || opts.Search || !opts.DebugRaw || !opts.ShowStats {
		t.Fatalf("snapshot = %+v", opts)
	}
	if !opts.Changed.Resume || !opts.Changed.Tools || !opts.Changed.System || !opts.Changed.MCP || !opts.Changed.Search || !opts.Changed.MaxTurns {
		t.Fatalf("changed = %+v", opts.Changed)
	}
	if deps.Stdin != input || !deps.HasStdin || deps.Stdout != &out || deps.Stderr != &errOut || deps.SessionStore.DBPath != "captured.db" || !deps.SessionStore.NoSession {
		t.Fatalf("dependencies = %+v", deps)
	}
}

func TestAskStartupPrecedence(t *testing.T) {
	command := &cli.Command{}
	command.Flags().Bool("auto", false, "")
	_ = command.Flags().Set("auto", "false")
	opts, deps := captureAskInvocation(command)
	configErr := errors.New("config wins")
	deps.LoadConfig = func() (*config.Config, error) { return nil, configErr }
	opts.Progressive, opts.StopWhen = true, "invalid"
	if err := ask.Run(context.Background(), nil, opts, deps); err == nil || errors.Is(err, configErr) {
		t.Fatalf("validation must precede config: %v", err)
	}
	opts.Progressive, opts.StopWhen = false, ""
	if err := ask.Run(context.Background(), nil, opts, deps); !errors.Is(err, configErr) {
		t.Fatalf("config must precede approval: %v", err)
	}
	deps.LoadConfig = func() (*config.Config, error) { return &config.Config{}, nil }
	if err := ask.Run(context.Background(), nil, opts, deps); err == nil || !strings.Contains(err.Error(), "--auto=false") {
		t.Fatalf("approval must precede question: %v", err)
	}
}

func TestAskPersistentExplicitFlag(t *testing.T) {
	flag := askCmd.Flags().Lookup("persistent")
	if flag == nil || flag.DefValue != "false" {
		t.Fatal("Persistent must default off")
	}
	old := askPersistent
	defer func() { askPersistent = old }()
	must.NoErr(t, flag.Value.Set("true"))
	opts, deps := captureAskInvocation(&cli.Command{})
	if !opts.Persistent {
		t.Fatal("flag was not captured")
	}
	opts.Progressive = true
	if err := ask.Run(context.Background(), []string{"check"}, opts, deps); err == nil || !strings.Contains(err.Error(), "--progressive") {
		t.Fatalf("conflict: %v", err)
	}
}

func TestAskExplicitEmptySystemMessageSetsChanged(t *testing.T) {
	flag := askCmd.Flags().Lookup("system-message")
	if flag == nil {
		t.Fatal("askCmd missing --system-message flag")
	}
	oldVal, oldChanged := askSystemMessage, flag.Changed
	t.Cleanup(func() {
		askSystemMessage = oldVal
		flag.Changed = oldChanged
		_ = flag.Value.Set(oldVal)
		flag.Changed = oldChanged
	})
	askSystemMessage = "stale"
	flag.Changed = false
	must.NoErr(t, askCmd.Flags().Parse([]string{"--system-message="}), "parse --system-message")
	opts, _ := captureAskInvocation(askCmd)
	if !opts.Changed.System {
		t.Fatalf("expected opts.Changed.System=true for --system-message=, got %+v", opts.Changed)
	}
	if opts.SystemMessage != "" {
		t.Fatalf("expected empty opts.SystemMessage, got %q", opts.SystemMessage)
	}
}
