package clibin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/mcphttp"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func TestClaudeStartupStalledCommand(t *testing.T) {
	old := claudeStartupLimit
	claudeStartupLimit = 300 * time.Millisecond
	t.Cleanup(func() { claudeStartupLimit = old })
	// Each invocation writes one line. The first waits for input indefinitely;
	// only an explicit second turn should launch again, without --resume.
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	attempts := filepath.Join(dir, "attempts")
	t.Setenv("CLAUDE_TEST_STARTS", attempts)
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(`#!/bin/sh
read -r prompt
if test -e "$CLAUDE_TEST_STARTS"; then
  echo second >> "$CLAUDE_TEST_STARTS"
  case " $* " in *" --resume "*) exit 1;; esac
  echo '{"type":"result","result":"recovered"}'
  exit 0
fi
echo first > "$CLAUDE_TEST_STARTS"
echo '{"type":"system","subtype":"init","session_id":"abandoned"}'
echo 'private diagnostic' >&2
read -r next
`), 0755); err != nil {
		t.Fatal(err)
	}
	p := newClaudeBridgeTestProvider(t)
	req := core.Request{Messages: []core.Message{core.UserText("hello")}, Tools: []core.ToolSpec{testMCPTool("alpha")}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	turn := func() core.Event {
		stream, err := p.Stream(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		event, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	first := turn()
	var unsafe *stream.ReplayUnsafeError
	if !errors.As(first.Err, &unsafe) || !errors.Is(first.Err, errClaudeStartup) || strings.Contains(first.Err.Error(), "private diagnostic") {
		t.Fatalf("expected safe startup failure, got %v", first.Err)
	}
	if p.mcpBridge.current().enabled() {
		t.Fatal("stalled turn retained a potentially unresponsive bridge")
	}
	if got := turn(); got.Type != core.EventTextDelta || got.Text != "recovered" {
		t.Fatalf("next explicit turn did not recover: type=%s, error=%v", got.Type, got.Err)
	}
	if got, err := os.ReadFile(attempts); err != nil || string(got) != "first\nsecond\n" {
		t.Fatalf("unexpected launches: %q (%v)", got, err)
	}
}

func TestClaudeStartupProgress(t *testing.T) {
	for _, tc := range []struct {
		name   string
		line   string
		active bool
	}{
		{"silent", "", false},
		{"init", `{"type":"system","subtype":"init"}`, false},
		{"retrying", `{"type":"system","subtype":"api_retry"}`, false},
		{"keepalive", `{"type":"stream_event","event":{"type":"ping"}}`, false},
		{"message", `{"type":"stream_event","event":{"type":"message_start"}}`, true},
		{"status", `{"type":"system","subtype":"status","status":"other"}`, false},
		{"compacting", `{"type":"system","subtype":"status","status":"compacting"}`, true},
		{"compacted", `{"type":"system","subtype":"compact_boundary"}`, true},
		{"thinking", `{"type":"system","subtype":"thinking_tokens"}`, true},
		{"delta", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta"}}}`, true},
		{"assistant", `{"type":"assistant"}`, true},
		{"text", `{"type":"streamlined_text"}`, true},
		{"terminal", `{"type":"result"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				w := newClaudeStartup(false)
				w.start(1, cancel)
				if tc.line != "" {
					if result := w.observeLine(tc.line); result != (tc.name == "terminal") {
						t.Fatalf("terminal frame = %v", result)
					}
				}
				time.Sleep(2 * claudeStartupLimit) // virtual time
				err := w.finish(ctx, 0)
				if (tc.active && err != nil) || (!tc.active && !errors.Is(err, errClaudeStartup)) {
					t.Fatalf("progress=%t: %v", tc.active, err)
				}
			})
		})
	}
}

func TestClaudeStartupMCPProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, called := range []bool{false, true} {
			ctx, cancel := context.WithCancelCause(t.Context())
			w := newClaudeStartup(true)
			w.start(1, cancel)
			w.observeMCP(mcphttp.MilestoneInitialize)
			w.observeMCP(mcphttp.MilestoneToolsList)
			if called {
				w.observeMCP(mcphttp.MilestoneToolsCall)
			}
			time.Sleep(2 * claudeStartupLimit) // virtual time
			err := w.finish(ctx, 0)
			cancel(nil)
			if called && err != nil {
				t.Fatalf("tool interrupted: %v", err)
			}
			if !called && (!errors.Is(err, errClaudeStartup) || !strings.Contains(err.Error(), "tools/list")) {
				t.Fatalf("handshake without model progress: %v", err)
			}
		}
	})
}

func TestClaudeStartupCancellationDiagnostics(t *testing.T) {
	dir := t.TempDir()
	stop, err := runtimeoutput.Start(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	ctx, cancel := context.WithCancelCause(t.Context())
	w := newClaudeStartup(true)
	w.start(123, cancel)
	w.promptWritten()
	w.observeLine(`{"type":"system","subtype":"init","session_id":"sensitive-id"}`)
	w.observeLine(`{"type":"sensitive-event","text":"sensitive-text"}`)
	cancel(errors.New("sensitive caller error"))
	if err := w.finish(ctx, 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation lost: %v", err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "tui.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cancelled", "pid=123", "elapsed_ms=", "prompt_written=true", "mcp=pending", "initialized=true", "last_event=other", "stdout_lines=2", "stderr_lines=3"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("missing %q in %s", want, log)
		}
	}
	if strings.Contains(string(log), "sensitive") {
		t.Error("startup diagnostics included private data")
	}
}

func TestClaudeAPIRetryNotice(t *testing.T) {
	p := NewClaudeBinProvider("opus", nil)
	p.sessionID = "original"
	lines := make(chan string, 1)
	lines <- `{"type":"system","subtype":"api_retry","attempt":2,"error":"sensitive"}`
	close(lines)
	events := make(chan core.Event, 1)
	_, _, _, err := p.dispatchClaudeEvents(t.Context(), lines, nil, false, eventSender{ctx: t.Context(), ch: events}, false)
	if err != nil {
		t.Fatal(err)
	}
	close(events)
	e := <-events
	if e.Type != core.EventPhase || !strings.Contains(e.Text, "retrying") || strings.Contains(e.Text, "sensitive") || p.sessionID != "original" {
		t.Fatalf("retry notice = %+v, session = %q", e, p.sessionID)
	}
}
