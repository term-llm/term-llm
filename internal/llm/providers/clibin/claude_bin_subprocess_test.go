//go:build !windows

package clibin

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestClaudeSubprocessConcurrentPipesAndSteering(t *testing.T) {
	dir := t.TempDir()
	writeGoFakeCLI(t, dir, "claude", "claude_pipes_before_stdin")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := NewClaudeBinProvider("sonnet", nil)
	p.RequestInlineFlush()
	events := make(chan core.Event, 8)
	if err := p.runClaudeCommand(ctx, nil, "", strings.Repeat("p", 512<<10), "", false, eventSender{ctx: ctx, ch: events}, false, false); err != nil {
		t.Fatal(err)
	}
	close(events)
	if e := <-events; e.Text != "done" || p.inlineFlushRequested() {
		t.Fatalf("text=%q, pending steering=%t", e.Text, p.inlineFlushRequested())
	}
}

func TestClaudeSubprocessStdinFailureReapsProcess(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"rejected", "echo 'Not logged in' >&2; exit 1", "not logged in"},
		{"rejected with lingering descendant", `echo "unknown option '--thinking-display'" >&2; sleep 60 </dev/null & exit 1`, "thinking-display"},
		{"early exit", "exit 0", "write claude stream-json input"},
		{"closed stdin", "exec 0<&-; exec sleep 60", "write claude stream-json input"},
		{"not reading", "exec sleep 60", errClaudeStartup.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidPath := filepath.Join(dir, "pid")
			t.Setenv("CLAUDE_TEST_PID_FILE", pidPath)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\necho $$ > \"$CLAUDE_TEST_PID_FILE\"\n" + tc.script + "\n"
			if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			old := claudeStartupLimit
			claudeStartupLimit = time.Second
			t.Cleanup(func() { claudeStartupLimit = old })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := NewClaudeBinProvider("sonnet", nil)
			err := p.runClaudeCommand(ctx, nil, "", strings.Repeat("p", 512<<10), "", false, eventSender{}, true, false)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			raw, err := os.ReadFile(pidPath)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Fatalf("subprocess %q not reaped", raw)
			}
		})
	}
}

func TestClaudeSubprocessLingeringAfterResult(t *testing.T) {
	old := claudePostResultExitGrace
	claudePostResultExitGrace = 150 * time.Millisecond
	t.Cleanup(func() { claudePostResultExitGrace = old })
	for _, tc := range []struct{ name, after string }{
		{"stdout open", "exec sleep 60"},
		{"waiting on exit", "exec 1>&- 2>&-; exec sleep 60"},
		{"descendant holding stdout", "sleep 60 & exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := runFakeClaudeCommand(t, `#!/bin/sh
read -r prompt
echo '{"type":"result","result":"done"}'
`+tc.after+"\n"); err != nil {
				t.Fatalf("terminal result lost: %v", err)
			}
		})
	}
	err := runFakeClaudeCommand(t, `#!/bin/sh
read -r prompt
echo '{"type":"result","is_error":true,"result":"rejected"}'
exec sleep 60
`)
	if err == nil || !strings.Contains(err.Error(), "claude API error: rejected") {
		t.Fatalf("API error masked by cleanup: %v", err)
	}
}

// A writer outside the process group survives every signal. Simulate it
// with an open pipe and a nil (no-op) procutil.Command rather than orphaning
// a real subprocess. Neither shutdown path may depend on that writer's EOF.
func TestClaudeSubprocessEscapedStdout(t *testing.T) {
	for _, mode := range []string{"cancel", "result"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stdout, writer := io.Pipe()
				defer writer.Close()
				scan := make(chan error, 1)
				go func() {
					_, err := io.Copy(io.Discard, stdout)
					scan <- err
				}()
				if mode == "cancel" {
					if err := awaitCLIScanner(scan, closedCLIStop, nil, stdout); !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("scanner error = %v", err)
					}
				} else {
					forced := watchClaudeExit(nil, stdout, closedCLIStop, nil, nil)
					if err := <-scan; !errors.Is(err, io.ErrClosedPipe) || !<-forced {
						t.Fatalf("scanner error = %v", err)
					}
				}
			})
		})
	}
}

func TestClaudeSubprocessCancelWithDescendant(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
read -r prompt
sleep 60 &
echo '{"type":"streamlined_text","text":"ready"}'
wait
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := NewClaudeBinProvider("sonnet", nil)
	events := make(chan core.Event, 1)
	done := make(chan error, 1)
	go func() {
		done <- p.runClaudeCommand(ctx, nil, "", "prompt", "", false, eventSender{ctx: ctx, ch: events}, false, false)
	}()
	select {
	case <-events:
		cancel()
	case err := <-done:
		t.Fatalf("subprocess exited before cancellation: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation lost: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still blocked on descendant's stdout after cancellation")
	}
}
