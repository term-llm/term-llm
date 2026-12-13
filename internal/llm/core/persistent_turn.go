package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// PersistentMaxDuration is the local wall-clock limit for a single opt-in run.
const PersistentMaxDuration = 24 * time.Hour

var (
	// ErrPersistentDeadlineExceeded stops the run without retrying or renewing.
	ErrPersistentDeadlineExceeded = errors.New("persistent reasoning ran out of time (reasoning_deadline_exceeded)")
	// ErrPersistentRestart means a live run cannot be safely resumed after replacement.
	ErrPersistentRestart = errors.New("persistent reasoning stopped for restart; explicitly start a new turn to continue")
)

// PersistentTurn is an in-memory, single-use root-turn opt-in. It must not be
// copied, persisted, renewed, or reused for a follow-up invocation.
type PersistentTurn struct {
	deadline time.Time
	claimed  atomic.Bool
}

func NewPersistentTurn() *PersistentTurn {
	return NewPersistentTurnForContext(context.Background())
}

// NewPersistentTurnForContext also exposes an earlier caller cutoff (e.g.
// ask --timeout) to the model and the UI. Never derive a new budget on retry.
func NewPersistentTurnForContext(ctx context.Context) *PersistentTurn {
	deadline := time.Now().Add(PersistentMaxDuration)
	if sooner, ok := ctx.Deadline(); ok && sooner.Before(deadline) {
		deadline = sooner
	}
	return &PersistentTurn{deadline: deadline}
}

// Deadline returns the fixed UTC cutoff, independent of compaction or steering.
func (t *PersistentTurn) Deadline() time.Time { return t.deadline.UTC() }

const PersistentClockName = "persistent_clock"

// PersistentClockSpec declares only the subscription adapter's UTC clock.
func PersistentClockSpec() ToolSpec {
	return ToolSpec{
		Name: PersistentClockName, Description: "Read the current UTC time for this persistent turn.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}
}

// WithDeadline bounds the run without changing a shorter parent deadline.
func (t *PersistentTurn) WithDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadlineCause(ctx, t.deadline, ErrPersistentDeadlineExceeded)
}

// Claim reserves the turn for one engine invocation.
func (t *PersistentTurn) Claim() error {
	if !t.claimed.CompareAndSwap(false, true) {
		return errors.New("persistent reasoning requires a new opt-in for each root turn")
	}
	return nil
}

// PersistentProvider marks an adapter with a persistent wire implementation.
// ChatGPT needs an engine-owned clock; the public OpenAI API hosts its own.
type PersistentProvider interface {
	PersistentLocalClock() bool
}

// ValidatePersistentRequest checks per-invocation controls before inference.
// Each adapter also checks the selected model and any merged provider options.
func ValidatePersistentRequest(req Request) error {
	if req.Persistent == nil {
		return nil
	}
	if req.Ephemeral || req.Resume != nil {
		return errors.New("persistent reasoning is only available for a new root turn")
	}
	if req.Persistent.deadline.IsZero() {
		return errors.New("persistent reasoning requires NewPersistentTurn")
	}
	if !time.Now().Before(req.Persistent.deadline) {
		return ErrPersistentDeadlineExceeded
	}
	if strings.TrimSpace(req.ReasoningEffort) != "" {
		return errors.New("persistent reasoning cannot be combined with an explicit reasoning effort")
	}
	for _, tool := range req.Tools {
		if tool.Name == PersistentClockName {
			return fmt.Errorf("tool name %q is reserved by persistent reasoning", PersistentClockName)
		}
	}
	for name, mapped := range req.ToolMap {
		if name == PersistentClockName || mapped == PersistentClockName {
			return fmt.Errorf("tool name %q cannot be remapped during persistent reasoning", PersistentClockName)
		}
	}
	if req.Responses != nil {
		return ValidatePersistentResponsesOptions(*req.Responses)
	}
	return nil
}

// ValidatePersistentResponsesOptions rejects execution controls that cannot
// share a persistent request. Disabled (explicit false) options are harmless.
func ValidatePersistentResponsesOptions(opts ResponsesOptions) error {
	if opts.MultiAgent.Enabled || opts.MultiAgent.MaxConcurrentSubagents != 0 {
		return errors.New("persistent reasoning cannot be combined with Responses multi-agent")
	}
	if strings.TrimSpace(opts.ReasoningMode) != "" || strings.TrimSpace(opts.ReasoningContext) != "" {
		return errors.New("persistent reasoning cannot be combined with Responses reasoning mode or context")
	}
	if opts.ProgrammaticToolCalling.Enabled || len(opts.ProgrammaticToolCalling.Tools) != 0 {
		return errors.New("persistent reasoning cannot be combined with Responses programmatic tool calling")
	}
	return nil
}

func CloneProviderReplayItem(item *ProviderReplayItem) *ProviderReplayItem {
	if item == nil {
		return nil
	}
	copy := *item
	copy.Raw = append(json.RawMessage(nil), item.Raw...)
	return &copy
}
