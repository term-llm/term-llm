package clibin

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/term-llm/term-llm/internal/procutil"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// Allow a normal exit (including a CLI argument error with useful stderr)
// before forcing cleanup. Neither grace period limits a running model or tool.
var (
	claudePostResultExitGrace = 5 * time.Second
	claudeStdinErrorExitGrace = 250 * time.Millisecond
)

// A CLI can fill either output pipe before reading a large prompt. Deliver it
// independently of both drainers and the dispatcher. Only this goroutine sends
// the initial frame, publishes the interrupt channel, and finally sends EOF.
func (p *ClaudeBinProvider) deliverClaudePrompt(stdin io.WriteCloser, prompt string, w *claudeStartup, result, stopped <-chan struct{}, failed chan<- struct{}, steering bool) <-chan error {
	done := make(chan error, 1)
	go func() {
		input := &claudeStreamInput{writer: stdin}
		if err := input.WriteLine([]byte(prompt)); err != nil {
			close(failed)
			done <- fmt.Errorf("write claude stream-json input: %w", err)
			return
		}
		w.promptWritten()
		if steering {
			p.activateStreamInput(input)
			// A queued startup interrupt must precede EOF even if Claude has
			// already replied by the time this goroutine resumes.
			if p.inlineFlushRequested() {
				p.sendNativeInterrupt()
			}
		}
		select {
		case <-result:
		case <-stopped:
		}
		if steering {
			p.deactivateStreamInput(input)
		}
		_ = input.Close()
		done <- nil
	}()
	return done
}

// A terminal frame is delivered before stdout EOF. Bound a CLI that never
// exits (or a descendant retaining stdout) without cancelling delivery of the
// already accepted result. Join this goroutine before releasing the command.
func watchClaudeExit(owned *procutil.Command, stdout io.Closer, result, failed, stopped <-chan struct{}) <-chan bool {
	done := make(chan bool, 1)
	go func() {
		grace := claudePostResultExitGrace
		select {
		case <-result:
		case <-failed:
			grace = claudeStdinErrorExitGrace
		case <-stopped:
			done <- false
			return
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-stopped:
			done <- false
			return
		case <-timer.C:
		}
		// As in awaitCLIScanner, a fork racing the first kill on macOS can
		// keep the pipe open. Here the dispatcher is still waiting for EOF.
		for range cliGroupKillAttempts {
			_ = owned.Signal(syscall.SIGKILL)
			timer.Reset(cliGroupKillRetry)
			select {
			case <-stopped:
				done <- true
				return
			case <-timer.C:
			}
		}
		_ = stdout.Close()
		done <- true
	}()
	return done
}

// On Windows procutil terminates the job with exit code 1 instead of a
// signal. On Unix a normal exit still carries the CLI's own diagnostics.
func claudeForcedTermination(state *os.ProcessState, forced bool) bool {
	return forced && state != nil && (!state.Exited() || runtime.GOOS == "windows" && state.ExitCode() == 1)
}

// Keep the full stderr count for cancellation diagnostics, but only a bounded
// tail for CLI error reporting. The reader owns both until done closes.
type claudeStderrDrain struct {
	lines int
	tail  []string
	done  chan struct{}
}

func startClaudeStderrDrain(stderr io.Reader, debug bool) *claudeStderrDrain {
	d := &claudeStderrDrain{done: make(chan struct{})}
	go func() {
		defer close(d.done)
		var mu sync.Mutex
		_ = drainCLIDiagnosticLines(stderr, func(line string) {
			if debug {
				runtimeoutput.Printf("[claude stderr] %s\n", line)
			}
			d.lines++
			recordCLITailLine(&mu, &d.tail, line, claudeStderrTailMaxLines)
		})
	}()
	return d
}

func (d *claudeStderrDrain) waitBeforeProcessWait(ctx context.Context) {
	// A descendant may retain stderr. Don't let it prevent Wait from closing
	// the pipe once the direct child exits.
	select {
	case <-d.done:
	case <-ctx.Done():
	case <-time.After(250 * time.Millisecond):
	}
}
