package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/mcphttp"
)

func waitProviderState(t *testing.T, p *Provider, ready func(*turn, providerState) bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		p.mu.Lock()
		ok := ready(p.active, p.state)
		p.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-deadline:
			t.Fatal("provider did not reach expected state")
		default:
			runtime.Gosched()
		}
	}
}

func TestCloseUnblocksAllRunEvents(t *testing.T) {
	for _, blocked := range []string{"phase", "usage", "done"} {
		t.Run(blocked, func(t *testing.T) {
			p := fixtureProvider(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if blocked == "phase" {
				cache := t.TempDir()
				t.Setenv("XDG_CACHE_HOME", cache)
				if err := os.MkdirAll(filepath.Join(cache, "term-llm", "agy-bin"), 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				// No notifications precede usage, so the first send is EventUsage.
				scripted(t, map[string]any{"session/prompt": []any{map[string]any{"result": map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 1}}}}})
			}
			events := make(chan core.Event)
			result := make(chan error, 1)
			go func() { result <- p.run(ctx, request("backpressure"), stream.NewSender(ctx, events), 0) }()
			if blocked == "phase" {
				waitProviderState(t, p, func(turn *turn, _ providerState) bool { return turn != nil })
			} else if blocked == "usage" {
				waitProviderState(t, p, func(_ *turn, state providerState) bool { return state.MessagesSent > 0 && !state.InFlight })
			} else {
				select {
				case event := <-events:
					if event.Type != core.EventUsage {
						t.Fatalf("expected usage before done, got %v", event.Type)
					}
				case err := <-result:
					t.Fatalf("run exited early: %v", err)
				case <-time.After(10 * time.Second):
					t.Fatal("run did not reach usage")
				}
			}
			closed := make(chan error, 1)
			go func() { closed <- p.Close() }()
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				cancel() // Ensure regression failures can still release the unwrapped sender.
				<-closed
				t.Fatal("Close deadlocked on " + blocked)
			}
			if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

type setupGateClock struct {
	realClock
	pause func()
}

func (c setupGateClock) Now() time.Time {
	c.pause()
	return c.realClock.Now()
}

func TestCloseCancelsSetupAndRejectsQueuedTurns(t *testing.T) {
	p := fixtureProvider(t)
	command := p.command
	launches := 0
	p.command = func(name string, args ...string) *exec.Cmd {
		launches++
		return command(name, args...)
	}
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	if err := os.MkdirAll(filepath.Join(cache, "term-llm", "agy-bin"), 0700); err != nil {
		t.Fatal(err)
	}
	setup, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	p.timers = setupGateClock{pause: sync.OnceFunc(func() {
		// GC calls Now before run publishes p.active or reaches any stream sends.
		close(setup)
		<-release
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events := make(chan core.Event) // Never drained: even the legacy-cache hint would block.
	result := make(chan error, 1)
	req := request("after close")
	beforeGen := p.closeGen // No concurrent users yet.
	go func() { result <- p.run(ctx, req, stream.NewSender(ctx, events), beforeGen) }()
	select {
	case <-setup:
	case <-ctx.Done():
		t.Fatal("turn did not enter setup")
	}
	queued, err := p.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queued.Close() })
	closed := make(chan struct{})
	go func() { p.CleanupMCP(); close(closed) }()
	var duringGen uint64
	waitProviderState(t, p, func(turn *turn, _ providerState) bool {
		duringGen = p.closeGen
		return turn == nil && p.closing > 0
	})
	resume()
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("CleanupMCP blocked on an undrained turn")
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("turn error = %v, want context.Canceled", err)
	}
	event, err := queued.Recv()
	if err != nil || event.Type != core.EventError || !errors.Is(event.Err, context.Canceled) {
		t.Fatalf("queued stream = (%+v, %v), want context.Canceled event", event, err)
	}
	// Force runs with pre-close and mid-close admissions to reach turnMu only
	// after Close returns, regardless of which waiter acquired turnMu first.
	for _, admission := range []struct {
		when string
		gen  uint64
	}{{"before", beforeGen}, {"during", duringGen}} {
		if err := p.run(ctx, req, stream.Sender{}, admission.gen); !errors.Is(err, context.Canceled) {
			t.Fatalf("delayed run admitted %s Close: %v, want context.Canceled", admission.when, err)
		}
	}
	if launches != 0 || p.process != nil || p.bridge != nil {
		t.Fatalf("canceled turns left resources: launches=%d, process=%t, bridge=%t", launches, p.process != nil, p.bridge != nil)
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("provider not reusable after CleanupMCP: %v", err)
	}
	if launches != 1 {
		t.Fatalf("post-close stream launched %d processes, want 1", launches)
	}
}

func TestInlineFlushTimeoutLeavesUnknownBoundary(t *testing.T) {
	p := fixtureProvider(t)
	p.timers = &manualClock{now: time.Now()}
	t.Setenv("TERM_LLM_AGY_TEST_FLUSH", "1")
	scripted(t, map[string]any{"session/cancel": []any{map[string]any{"wait": true}}})
	req := request("call tool")
	req.Tools = []core.ToolSpec{{Name: "echo", Schema: map[string]any{"type": "object"}}}
	p.RequestInlineFlush()
	if _, err := drain(t, p, req, "flush result"); err != nil {
		t.Fatal(err)
	}
	if !p.state.InFlight || !readManifest(t, p).InFlight {
		t.Fatal("timed-out inline cancellation marked a killed process clean")
	}
	if _, err := drain(t, p, req, ""); err == nil || !strings.Contains(err.Error(), "previous turn was interrupted") {
		t.Fatalf("unknown boundary resumed: %v", err)
	}
}

type blockedPromptWriter struct {
	entered, release chan struct{}
}

func (w blockedPromptWriter) Close() error { close(w.release); return nil }

func (w blockedPromptWriter) Write([]byte) (int, error) {
	close(w.entered)
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestPreWriteCancellationClearsInFlightManifest(t *testing.T) {
	p := fixtureProvider(t)
	if err := prepareRoot(p.root); err != nil {
		t.Fatal(err)
	}
	if err := p.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	p.state.InFlight = true
	p.state.PendingTranscriptID = "not-delivered"
	if err := p.saveManifest("owner"); err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	blocked := blockedPromptWriter{make(chan struct{}), make(chan struct{})}
	conn := acp.NewConnection(reader, blocked, nil, acp.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan struct{})
	close(exited)
	proc := &process{conn: conn, stdin: blocked, done: exited, clock: realClock{}}
	p.process = proc
	result := make(chan error, 1)
	go func() {
		_, err := p.prompt(ctx, proc, &turn{sessionID: "native", req: request("hello")}, nil)
		result <- err
	}()
	<-blocked.entered
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("pre-write cancellation stayed blocked")
	}
	state := readManifest(t, p)
	if state.InFlight || state.PendingTranscriptID != "" {
		t.Fatalf("unwritten prompt wedged retry: %+v", state)
	}
	if err := p.prepareState(request("hello")); err != nil {
		t.Fatalf("unwritten retry refused: %v", err)
	}
}

func TestPreWriteTransportFailureAllowsRetry(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, user("retry me"))
	// Keep the already configured process in the pool but make the next write
	// fail without sending bytes, as if agy had closed stdin before exiting.
	output, outputWriter := io.Pipe()
	defer outputWriter.Close()
	input, inputWriter := io.Pipe()
	defer inputWriter.Close()
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	p.process.conn = acp.NewConnection(output, inputWriter, nil, acp.Options{})
	if _, err := drain(t, p, req, ""); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("turn error = %v, want closed pipe", err)
	}
	if state := readManifest(t, p); state.InFlight || state.PendingTranscriptID != "" {
		t.Fatalf("unwritten prompt left the crash fence set: %+v", state)
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("same prompt was not retryable: %v", err)
	}
}

func TestPromptManifestFailureRestoresInMemoryFence(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, user("retry me"))
	manifest := filepath.Join(p.state.SessionDir, "term-llm-state.json")
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(manifest, 0700); err != nil {
		t.Fatal(err)
	}
	// Make rollback distinguishable from an unconditional clear.
	p.state.PendingTranscriptID = "previous"
	if _, err := drain(t, p, req, ""); err == nil || !strings.Contains(err.Error(), "replace file") {
		t.Fatalf("expected manifest replacement failure, got %v", err)
	}
	if p.state.InFlight || p.state.PendingTranscriptID != "previous" {
		t.Fatalf("manifest failure did not restore the prior fence: %+v", p.state)
	}
	if got := strings.Count(logText(t), `"method":"session/prompt"`); got != 1 {
		t.Fatalf("failed manifest save sent a prompt: %d prompt calls", got)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatalf("same prompt was not retryable: %v", err)
	}
}

func TestTerminalToolUpdatesRetireUnusedPermissions(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			p, h := setupBridge(t)
			events := make(chan core.Event, 1)
			p.active.send = stream.NewSender(p.active.ctx, events)
			grantBridge(t, h, "echo", "stale")
			p.mu.Lock()
			p.updateTool(p.active, sessionUpdate{ToolCallID: "stale", Status: status})
			p.mu.Unlock()
			grantBridge(t, h, "echo", "current")
			result := make(chan string, 1)
			go func() {
				result <- callBridge(t, p, "echo", map[string]any{}, map[string]any{"antigravity.google/conversation_id": "bridge-session"})
			}()
			select {
			case event := <-events:
				event.ToolResponse <- core.ToolExecutionResponse{Result: core.TextOutput("done")}
				if event.ToolCallID != "current" {
					t.Errorf("claimed retired permission %q", event.ToolCallID)
				}
			case <-time.After(time.Second):
				t.Fatal("missing engine tool event")
			}
			<-result
		})
	}
}

func TestMCPRequestCancellationReachesEngineToolContext(t *testing.T) {
	for _, source := range []string{"http", "turn"} {
		t.Run(source, func(t *testing.T) {
			p, h := setupBridge(t)
			// Wrap the HTTP executor to explicitly cancel its request context after
			// dispatch. Keep the real MCP metadata, permission matching and event path.
			if err := p.bridge.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			cancelCall := make(chan context.CancelFunc, 1)
			bridge := mcphttp.NewServer(func(ctx context.Context, name string, args json.RawMessage) (mcphttp.ToolResult, error) {
				callCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				cancelCall <- cancel
				return p.executeTool(callCtx, name, args)
			})
			url, token, err := bridge.Start(context.Background(), []mcphttp.ToolSpec{{Name: "echo", Schema: map[string]any{"type": "object"}}})
			if err != nil {
				t.Fatal(err)
			}
			p.bridge = bridge
			if err := writeConfig(p.state.SessionDir, url, token); err != nil {
				t.Fatal(err)
			}
			events := make(chan core.Event, 1)
			p.active.send = stream.NewSender(p.active.ctx, events)
			grantBridge(t, h, "echo", "call")
			result := make(chan string, 1)
			go func() {
				result <- callBridge(t, p, "echo", map[string]any{}, map[string]any{"antigravity.google/conversation_id": "bridge-session"})
			}()
			cancel := <-cancelCall
			var event core.Event
			select {
			case event = <-events:
			case <-time.After(time.Second):
				t.Fatal("missing tool event")
			}
			if source == "http" {
				cancel()
			} else {
				p.active.cancelTools()
			}
			select {
			case <-event.ToolContext.Done():
			case <-time.After(time.Second):
				t.Fatal("MCP cancellation did not reach engine-owned execution")
			}
			select {
			case <-result:
			case <-time.After(time.Second):
				t.Fatal("cancelled HTTP tool call did not return")
			}
			if source == "http" && p.active.ctx.Err() != nil {
				t.Fatal("request cancellation cancelled the entire turn")
			}
		})
	}
}

func TestReadSpillHTTPContextUnblocksActivitySend(t *testing.T) {
	p, h := setupBridge(t)
	if err := p.bridge.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	cancelRequest := make(chan context.CancelFunc, 1)
	bridge := mcphttp.NewServer(func(ctx context.Context, name string, args json.RawMessage) (mcphttp.ToolResult, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelRequest <- cancel
		return p.executeTool(ctx, name, args)
	})
	url, token, err := bridge.Start(context.Background(), []mcphttp.ToolSpec{{Name: "read_spill", Schema: map[string]any{"type": "object"}}})
	if err != nil {
		t.Fatal(err)
	}
	p.bridge = bridge
	if err := writeConfig(p.state.SessionDir, url, token); err != nil {
		t.Fatal(err)
	}
	id, err := p.spill("full text")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	turnCtx := p.active.ctx
	blocked := stream.NewSender(turnCtx, make(chan core.Event)) // No event consumer.
	p.active.send = stream.NewRoutedSender(func() stream.Sender {
		close(entered)
		return blocked
	})
	grantBridge(t, h, "read_spill", "read")
	done := make(chan struct{})
	go func() {
		defer close(done)
		callBridge(t, p, "read_spill", map[string]any{"id": id, "offset": 0}, map[string]any{"antigravity.google/conversation_id": "bridge-session"})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("read_spill did not reach the activity send")
	}
	(<-cancelRequest)()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("activity send did not unblock on HTTP request cancellation")
	}
	if err := turnCtx.Err(); err != nil {
		t.Fatalf("HTTP cancellation affected the turn: %v", err)
	}
}
