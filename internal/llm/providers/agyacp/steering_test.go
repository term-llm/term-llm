package agyacp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

func TestSteeringInterruptsMidGenerationThroughEngine(t *testing.T) {
	for _, withTools := range []bool{false, true} {
		name := "no_tools"
		if withTools {
			name = "with_tools"
		}
		t.Run(name, func(t *testing.T) {
			p := fixtureProvider(t)
			var _ engine.ImmediateInterrupter = p
			if !p.SupportsImmediateInterruption() {
				t.Fatal("agyacp must advertise immediate interruption")
			}
			registry := engine.NewToolRegistry()
			eng := engine.NewEngine(p, registry)

			req := request("wait for abort")
			req.MaxTurns = 4
			if withTools {
				tool := &namedTool{name: "echo", run: func(context.Context) (core.ToolOutput, error) {
					return core.TextOutput("ok"), nil
				}}
				registry.Register(tool)
				req.Tools = []core.ToolSpec{tool.Spec()}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s, err := eng.Stream(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			steered := false
			sawSteerEvent := false
			sawDone := false
			for {
				event, err := s.Recv()
				if err != nil {
					t.Fatalf("stream error: %v", err)
				}
				if event.Type == core.EventTextDelta && strings.Contains(event.Text, "waiting") && !steered {
					steered = true
					_, status := eng.QueueSteeringWithStatus(engine.QueuedSteering{
						ID:          "steer-mid-gen",
						Message:     core.UserText("steer now please"),
						DisplayText: "steer now please",
					})
					if status != engine.SteeringQueueQueued {
						t.Fatalf("steering queue status = %q, want %q", status, engine.SteeringQueueQueued)
					}
				}
				if event.Type == core.EventSteering && event.SteeringID == "steer-mid-gen" {
					sawSteerEvent = true
				}
				if event.Type == core.EventDone {
					sawDone = true
					break
				}
			}
			if !steered || !sawSteerEvent || !sawDone {
				t.Fatalf("steered=%v sawSteerEvent=%v sawDone=%v", steered, sawSteerEvent, sawDone)
			}
			log := logText(t)
			if !strings.Contains(log, `"method":"session/cancel"`) {
				t.Fatalf("expected immediate session/cancel in ACP log:\n%s", log)
			}
			if !strings.Contains(log, "steer now please") {
				t.Fatalf("steering prompt was not delivered to agy:\n%s", log)
			}
			if strings.Count(log, `"method":"session/new"`) != 1 {
				t.Fatalf("mid-generation steer should keep native session without reset:\n%s", log)
			}
			p.mu.Lock()
			inFlight := p.state.InFlight
			p.mu.Unlock()
			if inFlight {
				t.Fatal("clean immediate steering left InFlight true")
			}
		})
	}
}

func TestSteeringDuringPendingToolResultFlushesOnUpdate(t *testing.T) {
	p := fixtureProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &turn{
		ctx:            ctx,
		cancelTools:    cancel,
		proc:           &process{},
		sessionID:      "sess-1",
		promptWritten:  true,
		running:        map[string]bool{},
		pendingResults: map[string]bool{"call-1": true},
		cancelSignal:   make(chan struct{}, 1),
	}
	p.mu.Lock()
	p.active = turn
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.active = nil; p.mu.Unlock() }()

	// Steering while a tool result is in flight waits for its terminal update.
	p.RequestInlineFlush()
	p.mu.Lock()
	earlyCancel := turn.inlineCancelled
	flushOnUpdate := turn.flushOnUpdate
	p.mu.Unlock()
	if earlyCancel || !flushOnUpdate {
		t.Fatalf("earlyCancel=%v flushOnUpdate=%v, want false/true", earlyCancel, flushOnUpdate)
	}

	// Terminal tool_call_update drains pendingResults and fires cancel cleanly.
	p.mu.Lock()
	_, fired, _ := p.updateTool(turn, sessionUpdate{ToolCallID: "call-1", Status: "completed"})
	dirty := turn.dirtyBoundary
	cancelled := turn.inlineCancelled
	p.mu.Unlock()
	if !fired || !cancelled || dirty {
		t.Fatalf("fired=%v cancelled=%v dirty=%v, want true/true/false", fired, cancelled, dirty)
	}
}

func TestSteeringDuringPromptStartupCancelsAfterWrite(t *testing.T) {
	p := fixtureProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &turn{
		ctx:          ctx,
		cancelTools:  cancel,
		sessionID:    "sess-startup",
		cancelSignal: make(chan struct{}, 1),
	}
	p.mu.Lock()
	p.active = turn
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.active = nil; p.mu.Unlock() }()

	p.RequestInlineFlush()
	p.mu.Lock()
	pending := turn.interruptPending
	cancelled := turn.inlineCancelled
	p.mu.Unlock()
	if !pending || cancelled {
		t.Fatalf("pending=%v cancelled=%v, want true/false before prompt write", pending, cancelled)
	}
}

func TestToolCallUpdateWithContentArrayUnmarshalsAndFlushes(t *testing.T) {
	p := fixtureProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &turn{
		ctx:            ctx,
		cancelTools:    cancel,
		sessionID:      "sess-array",
		promptWritten:  true,
		flushID:        "call-array-1",
		running:        map[string]bool{},
		pendingResults: map[string]bool{"call-array-1": true},
		cancelSignal:   make(chan struct{}, 1),
	}
	p.mu.Lock()
	p.active = turn
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.active = nil; p.mu.Unlock() }()

	// Real agy 1.5.25 sends tool_call_update with an array-typed content field.
	raw := json.RawMessage(`{
		"sessionId": "sess-array",
		"update": {
			"sessionUpdate": "tool_call_update",
			"toolCallId": "call-array-1",
			"status": "completed",
			"content": [{"type": "content", "content": {"type": "text", "text": "ok"}}],
			"rawOutput": "ok"
		}
	}`)
	(&handler{provider: p}).HandleNotification(context.Background(), "session/update", raw)

	p.mu.Lock()
	remaining := len(turn.pendingResults)
	cancelled := turn.inlineCancelled
	p.mu.Unlock()
	if remaining != 0 || !cancelled {
		t.Fatalf("remaining pendingResults=%d inlineCancelled=%v, want 0/true", remaining, cancelled)
	}
	select {
	case <-turn.cancelSignal:
	default:
		t.Fatal("cancelSignal not raised on tool_call_update with content array")
	}
}
