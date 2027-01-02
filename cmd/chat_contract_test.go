package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	appchat "github.com/term-llm/term-llm/internal/app/chat"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestCaptureChatInvocationFreezesInputsAndDefersApproval(t *testing.T) {
	oldSend, oldRead, oldProvider := chatAutoSend, chatReadDirs, chatProvider
	oldDB, oldNoSession := sessionDBPath, noSession
	t.Cleanup(func() {
		chatAutoSend, chatReadDirs, chatProvider = oldSend, oldRead, oldProvider
		sessionDBPath, noSession = oldDB, oldNoSession
	})
	chatAutoSend, chatReadDirs, chatProvider = []string{"send"}, []string{"read"}, "debug"
	sessionDBPath, noSession = "chat-captured.db", true
	command := &cli.Command{}
	for _, name := range []string{"resume", "tools", "system-message"} {
		command.Flags().String(name, "", "")
		_ = command.Flags().Set(name, "")
	}
	command.Flags().Bool("search", true, "")
	_ = command.Flags().Set("search", "false")
	command.Flags().Int("max-turns", 200, "")
	_ = command.Flags().Set("max-turns", "0")
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	opts, deps := captureChatInvocation(command)
	chatAutoSend[0], chatReadDirs[0], chatProvider = "later", "later", "later"
	sessionDBPath, noSession = "later.db", false
	if opts.AutoSend[0] != "send" || opts.ReadDirs[0] != "read" || opts.Provider != "debug" || !opts.Changed.Resume || !opts.Changed.Tools || !opts.Changed.System || !opts.Changed.MaxTurns || !opts.Changed.Search {
		t.Fatalf("options=%+v", opts)
	}
	if deps.Stdout != &stdout || deps.Stderr != &stderr || deps.SessionStore.DBPath != "chat-captured.db" || !deps.SessionStore.NoSession || deps.ExecReload == nil || deps.OpenTTY == nil || deps.RestoreReloadState == nil {
		t.Fatalf("deps=%+v", deps)
	}
	carried := tools.ModeYolo
	persisted := session.ApprovalModePrompt
	resolved, err := deps.ResolveApproval(&config.Config{}, &persisted, &carried, opts.Approval)
	if err != nil || resolved.Mode != carried {
		t.Fatalf("handover carry=%+v %v", resolved, err)
	}
	nilOpts, nilDeps := captureChatInvocation(nil)
	if nilOpts.Changed.MaxTurns || nilDeps.Stderr != io.Discard {
		t.Fatalf("nil helper semantics=%+v %+v", nilOpts, nilDeps)
	}
}

func TestChatStartupPrecedence(t *testing.T) {
	command := &cli.Command{}
	command.Flags().Bool("auto", false, "")
	_ = command.Flags().Set("auto", "false")
	opts, deps := captureChatInvocation(command)
	deps.Interactive = func() bool { return false }
	deps.RestoreReloadState = func(string, any) (bool, error) { return false, nil }
	configErr := errors.New("config wins")
	deps.LoadConfig = func() (*config.Config, error) { return nil, configErr }
	if err := appchat.Run(context.Background(), nil, opts, deps); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("terminal before config: %v", err)
	}
	opts.AutoSend = []string{"test"}
	if err := appchat.Run(context.Background(), nil, opts, deps); !errors.Is(err, configErr) {
		t.Fatalf("config before approval: %v", err)
	}
	deps.LoadConfig = func() (*config.Config, error) { return &config.Config{}, nil }
	deps.SessionStore.NoSession = true
	if err := appchat.Run(context.Background(), nil, func() appchat.Options { o := opts; o.Changed.Resume = true; return o }(), deps); err == nil || !strings.Contains(err.Error(), "storage is disabled") {
		t.Fatalf("resume before approval: %v", err)
	}
	if err := appchat.Run(context.Background(), nil, opts, deps); err == nil || !strings.Contains(err.Error(), "--auto=false") {
		t.Fatalf("approval after settings: %v", err)
	}
}

func TestChatExplicitEmptySystemMessageSetsChanged(t *testing.T) {
	flag := chatCmd.Flags().Lookup("system-message")
	if flag == nil {
		t.Fatal("chatCmd missing --system-message flag")
	}
	oldVal, oldChanged := chatSystemMessage, flag.Changed
	t.Cleanup(func() {
		chatSystemMessage = oldVal
		flag.Changed = oldChanged
		_ = flag.Value.Set(oldVal)
		flag.Changed = oldChanged
	})
	chatSystemMessage = "stale"
	flag.Changed = false
	must.NoErr(t, chatCmd.Flags().Parse([]string{"--system-message="}), "parse --system-message")
	opts, _ := captureChatInvocation(chatCmd)
	if !opts.Changed.System {
		t.Fatalf("expected opts.Changed.System=true for --system-message=, got %+v", opts.Changed)
	}
	if opts.SystemMessage != "" {
		t.Fatalf("expected empty opts.SystemMessage, got %q", opts.SystemMessage)
	}
}
