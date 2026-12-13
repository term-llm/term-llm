package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

type persistentClockKey struct{}

func hideInheritedPersistentClock(ctx context.Context) context.Context {
	if turn, _ := ctx.Value(persistentClockKey{}).(*core.PersistentTurn); turn != nil {
		// A nested stream may inherit cancellation, never the parent clock.
		return context.WithValue(ctx, persistentClockKey{}, (*core.PersistentTurn)(nil))
	}
	return ctx
}

func (e *Engine) persistentProvider(req core.Request) (core.PersistentProvider, error) {
	if err := core.ValidatePersistentRequest(req); err != nil || req.Persistent == nil {
		return nil, err
	}
	p, ok := env.unwrapProvider(e.provider).(core.PersistentProvider)
	if !ok {
		return nil, errors.New("persistent reasoning is not supported by this provider")
	}
	return p, nil
}

func (e *Engine) runPersistent(ctx context.Context, req core.Request, send corestream.Sender, clock bool) error {
	ctx, cancel := req.Persistent.WithDeadline(ctx)
	defer cancel()
	defer resetProviderConversation(e.provider)
	defer e.markSteeringRunNonConsuming()
	if clock {
		ctx = context.WithValue(ctx, persistentClockKey{}, req.Persistent)
	}
	send = send.WithContext(ctx)
	phase := fmt.Sprintf("Persistent reasoning · stops by %s · up to %d model turns", req.Persistent.Deadline().Format(time.RFC3339), getMaxTurns(req))
	if req.MaxOutputTokens > 0 {
		phase += fmt.Sprintf(" · up to %d requested output tokens per response", req.MaxOutputTokens)
	}
	err := send.Send(core.Event{Type: core.EventPhase, Text: phase})
	if err == nil {
		err = e.runLoop(ctx, req, send)
	}
	if errors.Is(context.Cause(ctx), core.ErrPersistentDeadlineExceeded) {
		return core.ErrPersistentDeadlineExceeded
	}
	return err
}

type persistentClock struct{ turn *core.PersistentTurn }

func persistentClockForCall(ctx context.Context, name string) (persistentClock, bool) {
	if name != core.PersistentClockName || nestedExecution(ctx) {
		return persistentClock{}, false
	}
	turn, _ := ctx.Value(persistentClockKey{}).(*core.PersistentTurn)
	return persistentClock{turn: turn}, turn != nil
}

func (persistentClock) Spec() core.ToolSpec            { return core.PersistentClockSpec() }
func (persistentClock) Preview(json.RawMessage) string { return "Read UTC time" }

func (t persistentClock) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil || len(fields) != 0 {
		return core.ToolOutput{}, errors.New("the persistent clock takes an empty object")
	}
	now := time.Now().UTC()
	if !now.Before(t.turn.Deadline()) {
		return core.ToolOutput{}, core.ErrPersistentDeadlineExceeded
	}
	return core.TextOutput(now.Format(time.RFC3339Nano)), nil
}

// restorePersistentDeadline retains just the active public API deadline when
// compaction summarizes away its original output. Retained raw output stays
// in order, and completed runs never recover authority from stored history.
func restorePersistentDeadline(compacted, original []core.Message, turn *core.PersistentTurn) []core.Message {
	if turn == nil {
		return compacted
	}
	var deadline core.Part
	for _, msg := range original {
		for _, part := range msg.Parts {
			if item := part.ProviderReplay; item != nil && item.PersistentTurn == turn && item.PersistentDeadline {
				deadline = part
				break
			}
		}
		if deadline.ProviderReplay != nil {
			break
		}
	}
	if deadline.ProviderReplay == nil {
		return compacted
	}
	insertAt := len(compacted)
	for i, msg := range compacted {
		for _, part := range msg.Parts {
			if item := part.ProviderReplay; item != nil && item.PersistentTurn == turn {
				if item.PersistentDeadline {
					return compacted
				}
				insertAt = min(insertAt, i)
			}
		}
	}
	return slices.Insert(slices.Clone(compacted), insertAt, core.Message{Role: core.RoleAssistant, Parts: []core.Part{deadline}})
}
