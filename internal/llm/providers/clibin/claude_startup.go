package clibin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/mcphttp"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// Claude Code may retry upstream without returning control to term-llm.
// Surface that wait immediately; never forward the vendor's raw error payload
// or treat an intermediate status frame as a new session identifier.
func (p *ClaudeBinProvider) handleClaudeSystemLine(line string, ephemeral, debug bool, send eventSender) error {
	var msg claudeSystemMessage
	if json.Unmarshal([]byte(line), &msg) != nil {
		return nil
	}
	switch msg.Subtype {
	case "api_retry":
		return send.Send(core.Event{Type: core.EventPhase, Text: core.WarningPhasePrefix + "Claude Code is retrying the model request."})
	case "init", "":
		if !ephemeral && msg.SessionID != "" {
			p.sessionID = msg.SessionID
		}
		if debug {
			runtimeoutput.Printf("[claude-bin] initialized (tools=%d)\n", len(msg.Tools))
		}
	}
	return nil
}

// Bound startup, not the duration of a model response, tool or approval.
// An init frame alone only confirms that the CLI loaded, not that inference
// started. Conversely Claude can think for a long time before any text arrives.
var claudeStartupLimit = 2 * time.Minute

// Deliberately not a transport deadline: the retry wrapper must not replay a
// prompt that Claude Code may already have accepted.
var errClaudeStartup = errors.New("claude-bin: Claude Code did not start a model response or tool call")

// claudeStartup is scoped to one process, not one provider or MCP listener.
// Only record fixed protocol labels and timings here: on cancellation neither
// the command line nor either pipe's contents belong in the service log.
type claudeStartup struct {
	mu      sync.Mutex
	started time.Time
	pid     int
	timer   *time.Timer
	stdin   bool
	mcp     string
	init    bool
	first   string
	last    string
	lines   int
}

func newClaudeStartup(tools bool) *claudeStartup {
	w := &claudeStartup{started: time.Now(), mcp: "disabled", last: "none"}
	if tools {
		w.mcp = "pending"
	}
	return w
}

func (w *claudeStartup) start(pid int, cancel context.CancelCauseFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pid = pid
	w.milestone("started")
	if w.first != "" {
		return // a tool request raced the return from Start
	}
	limit := claudeStartupLimit
	w.timer = time.AfterFunc(limit, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.timer != nil {
			err := fmt.Errorf("%w within %s (last event: %s, MCP: %s)", errClaudeStartup, limit, w.last, w.mcp)
			cancel(&stream.ReplayUnsafeError{Err: err})
		}
	})
}

func (w *claudeStartup) milestone(name string) {
	runtimeoutput.Debug("claude-bin startup", "pid", w.pid, "elapsed_ms", time.Since(w.started).Milliseconds(), "stage", name)
}

func (w *claudeStartup) observeMCP(stage mcphttp.Milestone) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch stage {
	case mcphttp.MilestoneInitialize, mcphttp.MilestoneToolsList:
		w.milestone(string(stage))
	case mcphttp.MilestoneToolsCall:
		// An MCP call can race ahead of the corresponding stdout event.
		w.progressLocked("tool_call")
	default:
		return
	}
	w.mcp = string(stage)
}

func (w *claudeStartup) promptWritten() {
	w.mu.Lock()
	w.stdin = true
	w.milestone("prompt_written")
	w.mu.Unlock()
}

func (w *claudeStartup) stopLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

func (w *claudeStartup) progressLocked(kind string) {
	if w.first == "" {
		w.stopLocked()
		w.first = kind
		w.milestone(kind)
	}
}

// observeLine runs at the scanner, before downstream backpressure can hide
// progress. Use the same decode to identify the terminal frame for stdin EOF.
func (w *claudeStartup) observeLine(line string) bool {
	var frame struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		Status  string `json:"status"`
		Event   struct {
			Type string `json:"type"`
		} `json:"event"`
	}
	if json.Unmarshal([]byte(line), &frame) != nil {
		frame.Type = ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines++
	if w.lines == 1 {
		w.milestone("stdout")
	}
	w.last = "other"
	switch frame.Type {
	case "system":
		w.last = "system"
		switch frame.Subtype {
		case "init":
			w.init = true
			w.last = "init"
			w.milestone("init")
		case "api_retry":
			w.last = "api_retry"
		case "status":
			if frame.Status == "compacting" {
				w.last = "compacting"
				w.progressLocked(w.last)
			}
		case "thinking_tokens", "compact_boundary":
			w.last = frame.Subtype
			w.progressLocked(w.last)
		}
	case "stream_event":
		w.last = "stream_event"
		switch frame.Event.Type {
		case "message_start", "message_delta", "message_stop", "content_block_start", "content_block_delta", "content_block_stop":
			w.last = frame.Event.Type
			w.progressLocked(w.last)
		}
	case "assistant", "streamlined_text", "result":
		w.last = frame.Type
		w.progressLocked(w.last)
	case "rate_limit_event", "control_request", "control_response", "auth_status":
		w.last = frame.Type
	}
	return frame.Type == "result"
}

// finish synchronizes with an already-fired timer before inspecting the cause.
// Preserve caller cancellation and distinguish it from our own startup failure.
func (w *claudeStartup) finish(ctx context.Context, stderrLines int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
	log := runtimeoutput.Debug
	message := "claude-bin process exited"
	if errors.Is(context.Cause(ctx), errClaudeStartup) {
		log, message = runtimeoutput.Warn, "claude-bin startup stalled"
	} else if ctx.Err() != nil {
		log, message = runtimeoutput.Info, "claude-bin process cancelled"
	}
	log(message, "pid", w.pid, "elapsed_ms", time.Since(w.started).Milliseconds(),
		"prompt_written", w.stdin, "mcp", w.mcp, "initialized", w.init, "first_progress", w.first,
		"last_event", w.last, "stdout_lines", w.lines, "stderr_lines", stderrLines)
	if errors.Is(context.Cause(ctx), errClaudeStartup) {
		return context.Cause(ctx)
	}
	return ctx.Err()
}
