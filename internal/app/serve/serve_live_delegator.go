package serve

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/liveprogress"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// serveLiveDelegator runs delegated voice requests as ordinary chat turns. It
// holds no cached session ID: the call's binding can change, and every
// delegation must resolve it exactly once so one delegation stays atomic with
// respect to a concurrent switch.
type serveLiveDelegator struct {
	server *serveServer
	live   *liveSession
	// toolResendInterval and toolTimeout pace a round of page tool calls; zero
	// means the client-delegation defaults.
	toolResendInterval time.Duration
	toolTimeout        time.Duration
}

// Run executes one delegation in the bound session and streams its speakable
// output back to the voice model. The binding is snapshotted once so the whole
// delegation, including any steering it admits for itself, targets one session
// even if the call switches mid-turn. The turn that was already running stays
// owned by the session it started in; the switch takes effect on the next one.
func (d *serveLiveDelegator) Run(ctx context.Context, request live.DelegationRequest, emit func(live.DelegationChunk)) error {
	if strings.TrimSpace(request.Input) == "" {
		return errors.New("the voice delegation contained no request")
	}
	s := d.server
	if s == nil || s.sessionMgr == nil {
		return errors.New("the session runtime is unavailable")
	}
	sessionID := ""
	if d.live != nil {
		sessionID = d.live.boundSession()
	}
	if sessionID == "" {
		return errors.New("the live call is not bound to a chat session")
	}
	if activeID := s.ensureResponseRuns().activeRunID(sessionID); activeID != "" {
		admitted, err := d.steerSession(ctx, sessionID, request)
		if err != nil {
			return err
		}
		if admitted {
			emit(live.DelegationChunk{Channel: live.ChannelQuiet, Text: "Guidance queued for the running task."})
			return nil
		}
		return live.ErrDelegationBusy
	}
	ctx = linkedLiveContext(ctx, d.live)
	runtime, _, err := s.linkedRuntimeForRequest(ctx, sessionID)
	if err != nil {
		if errors.Is(err, errServeSessionBusy) {
			return live.ErrDelegationBusy
		}
		return err
	}
	message := core.ExpandedUserText(strings.TrimSpace(request.Input), live.DelegationPrompt(request.Input, request.TranscriptDelta))
	// The page tools are read once, so every round of this delegation offers the
	// same ones; a declaration that changes meanwhile applies to the next.
	tools := d.pageTools()
	run, err := d.startDelegatedRun(runtime, sessionID, d.previousResponseID(ctx, runtime, sessionID), []core.Message{message}, tools)
	if err != nil {
		if errors.Is(err, errServeSessionBusy) {
			return live.ErrDelegationBusy
		}
		return err
	}
	return d.streamDelegation(ctx, sessionID, run, tools, emit)
}

// previousResponseID is the response a delegated run in sessionID continues.
func (d *serveLiveDelegator) previousResponseID(ctx context.Context, runtime *serveRuntime, sessionID string) string {
	if previous := strings.TrimSpace(runtime.getLastResponseID()); previous != "" {
		return previous
	}
	return d.server.latestDurableResponseIDForSession(ctx, sessionID)
}

// streamRun consumes one run's event stream, reconnecting from the last
// sequence when a slow subscriber is dropped. A ticker drives progress notes
// through quiet stretches, when no event arrives to prompt them.
func (d *serveLiveDelegator) streamRun(ctx context.Context, run *responseRun, emit func(live.DelegationChunk)) error {
	return d.streamRunProgress(ctx, run, emit, liveprogress.New(emit, time.Now))
}

// streamRunProgress lets the caller's tracker span every run of a delegation.
func (d *serveLiveDelegator) streamRunProgress(ctx context.Context, run *responseRun, emit func(live.DelegationChunk), progress *liveprogress.Progress) error {
	ticker := time.NewTicker(liveprogress.TickInterval)
	defer ticker.Stop()
	after := int64(0)
	for {
		subscription := run.subscribe(after)
		if subscription.snapshotRequired {
			return errors.New("the response stream fell too far behind")
		}
		events := subscription.ch
		// A replayed backlog, and whatever reached the subscription meanwhile, is
		// folded before anything is announced, so a prompt answered within it is
		// never spoken as still pending.
		if done, err := d.applyRunBacklog(subscription.replay, events, &after, emit, progress); done {
			if events != nil {
				run.unsubscribe(events)
			}
			return err
		}
		progress.Tick()
		if events == nil {
			return liveRunStatusError(subscription.status)
		}
		closed := false
		for !closed {
			select {
			case <-ctx.Done():
				run.unsubscribe(events)
				return ctx.Err()
			case <-ticker.C:
				// The ticker can win the select over queued events; fold them
				// first so the tick sees the state they leave.
				if done, err := d.applyRunBacklog(nil, events, &after, emit, progress); done {
					run.unsubscribe(events)
					return err
				}
				progress.Tick()
			case event, open := <-events:
				if !open {
					closed = true
					continue
				}
				done, err := d.applyRunBacklog([]responseRunEvent{event}, events, &after, emit, progress)
				if done {
					run.unsubscribe(events)
					return err
				}
				progress.Tick()
				if d.live != nil {
					d.live.touch()
				}
			}
		}
		run.unsubscribe(events)
	}
}

// liveRunDrainLimit bounds how many already-queued events one batch folds, so
// a stream that never pauses still lets progress tick.
const liveRunDrainLimit = 256

// applyRunBacklog applies events already in hand, then every event the
// subscription already holds, so progress is ticked on the state the batch
// leaves: a prompt and its answer that arrive together are never announced. It
// never waits for an event; a nil or closed channel ends the batch, and the
// caller's next receive sees the close.
func (d *serveLiveDelegator) applyRunBacklog(backlog []responseRunEvent, events <-chan responseRunEvent, after *int64, emit func(live.DelegationChunk), progress *liveprogress.Progress) (bool, error) {
	for _, event := range backlog {
		*after = event.Sequence
		if done, err := d.applyRunEvent(event, emit, progress); done {
			return true, err
		}
	}
	for range liveRunDrainLimit {
		select {
		case event, open := <-events:
			if !open {
				return false, nil
			}
			*after = event.Sequence
			if done, err := d.applyRunEvent(event, emit, progress); done {
				return true, err
			}
		default:
			return false, nil
		}
	}
	return false, nil
}

// applyRunEvent maps one run event to voice output and reports whether the run
// reached a terminal state. Progress state is updated but not ticked; the
// caller decides when notes are due.
func (d *serveLiveDelegator) applyRunEvent(event responseRunEvent, emit func(live.DelegationChunk), progress *liveprogress.Progress) (bool, error) {
	switch event.Event {
	case "response.output_text.delta":
		var payload struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(event.Data, &payload); err == nil && payload.Delta != "" {
			emit(live.DelegationChunk{Channel: live.ChannelSpeakable, Text: payload.Delta})
		}
	case "response.completed":
		return true, nil
	case "response.cancelled":
		return true, errors.New("the request was cancelled")
	case "response.failed":
		return true, liveRunFailure(event.Data)
	}
	progress.Observe(event.Event, event.Data)
	return false, nil
}

func liveRunFailure(data []byte) error {
	var payload struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &payload); err == nil {
		if message := strings.TrimSpace(payload.Error.Message); message != "" {
			return errors.New(message)
		}
		if message := strings.TrimSpace(payload.Message); message != "" {
			return errors.New(message)
		}
	}
	return errors.New("the request failed")
}

func liveRunStatusError(status string) error {
	switch status {
	case "completed", "":
		return nil
	case "cancelled":
		return errors.New("the request was cancelled")
	default:
		return errors.New("the request failed")
	}
}
