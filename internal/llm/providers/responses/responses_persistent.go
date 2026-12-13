package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

const reasoningDeadlineExceeded = "reasoning_deadline_exceeded"

func persistentTimingType(typ string) bool {
	switch typ {
	case "reasoning_deadline", "current_time_reminder", "clock_call", "clock_call_output", "configuration_update":
		return true
	default:
		return false
	}
}

func persistentTimingRaw(raw json.RawMessage) bool {
	if typ, ok := fastResponsesJSONEventType(raw); ok {
		return persistentTimingType(typ)
	}
	var item struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &item) == nil && persistentTimingType(item.Type)
}

// preparePersistentReplay strips timing control items from previous invocations
// without rewriting ordinary reasoning, message phases, or tool call history.
// An active run keeps the exact byte payload and its position among other items.
func (r *ResponsesRequest) preparePersistentReplay() {
	remove := func(part Part) bool {
		item := part.ProviderReplay
		return item != nil && (r.Persistent == nil || item.PersistentTurn != r.Persistent) && persistentTimingRaw(item.Raw)
	}
	var messages []Message
	for i, msg := range r.Messages {
		if !slices.ContainsFunc(msg.Parts, remove) {
			continue
		}
		if messages == nil {
			messages = slices.Clone(r.Messages)
		}
		messages[i].Parts = slices.DeleteFunc(slices.Clone(msg.Parts), remove)
	}
	if messages != nil {
		r.Messages = messages
	}
	// Explicit Input has no live-run ownership. Persistent adapters pass the
	// structured transcript, not pre-materialized wire items.
	removeInput := func(item ResponsesInputItem) bool {
		return persistentTimingType(item.Type) || (len(item.Raw) > 0 && persistentTimingRaw(item.Raw))
	}
	if slices.ContainsFunc(r.Input, removeInput) {
		r.Input = slices.DeleteFunc(slices.Clone(r.Input), removeInput)
	}
}

func (r ResponsesRequest) httpResponseStateAllowed(c *ResponsesClient) bool {
	// Persistent public API requests use stateless HTTP, but can still use
	// connection-local response IDs over WebSocket (including store: false).
	return !c.DisableServerState && r.Persistent == nil
}

type orderedOutputState struct {
	video    *clientVideo
	turn     *core.PersistentTurn
	seen     map[int]bool
	indices  []int
	deadline time.Time
}

func (r ResponsesRequest) orderedOutput() *orderedOutputState {
	if r.Persistent == nil && r.video == nil {
		return nil
	}
	state := &orderedOutputState{turn: r.Persistent, video: r.video, seen: make(map[int]bool)}
	if r.Persistent == nil {
		return state
	}
	for _, msg := range r.Messages {
		for _, part := range msg.Parts {
			if replay := part.ProviderReplay; replay != nil && replay.PersistentTurn == r.Persistent && replay.PersistentDeadline {
				state.deadline = readPersistentDeadline(replay.Raw)
				return state
			}
		}
	}
	return state
}

func readPersistentDeadline(raw json.RawMessage) time.Time {
	var item struct {
		Deadline time.Time `json:"deadline"`
	}
	_ = json.Unmarshal(raw, &item)
	return item.Deadline
}

func (h *responsesStreamEventHandler) appendReplayItem(index int, item responsesOutputItem, raw json.RawMessage) error {
	replay := ProviderReplayItem{Raw: raw}
	if state := h.ordered; state != nil {
		if state.video != nil && state.seen[index] {
			return errors.New("repeated output index in video response")
		}
		state.seen[index] = true
		state.indices = append(state.indices, index)
		replay.PersistentTurn = state.turn
		if state.turn != nil && item.Type == "reasoning_deadline" {
			replay.PersistentDeadline = true
			deadline := readPersistentDeadline(raw)
			if deadline.IsZero() || (!state.deadline.IsZero() && !deadline.Equal(state.deadline)) {
				return fmt.Errorf("persistent reasoning stopped: provider supplied an invalid or changed deadline")
			}
			state.deadline = deadline
		}
	}
	h.replayItems = append(h.replayItems, replay)
	h.replayItemHeaders = append(h.replayItemHeaders, item.responsesOutputItemHeader)
	return nil
}

func (h *responsesStreamEventHandler) reconcileOrderedOutput(ctx responsesEventContext) error {
	var snapshot struct {
		Response struct {
			Output []json.RawMessage `json:"output"`
		} `json:"response"`
	}
	if err := ctx.decode(&snapshot); err != nil {
		return err
	}
	state := h.ordered
	for index, raw := range snapshot.Response.Output {
		if !state.seen[index] {
			if err := h.recordDoneItem(ctx, index, raw); err != nil {
				return err
			}
		}
	}
	if state.video != nil {
		slices.Sort(h.toolState.order)
		ids := make(map[string]bool, len(h.toolState.order))
		for _, index := range h.toolState.order {
			id := h.toolState.calls[index].callID
			if ids[id] {
				return errors.New("repeated tool call ID in video response")
			}
			ids[id] = true
		}
	}
	// output_item.done events can arrive out of index order, especially with
	// tools. Canonical replay must follow response.output, not arrival order.
	order := make([]int, len(h.replayItems))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return state.indices[a] - state.indices[b] })
	items, headers := slices.Clone(h.replayItems), slices.Clone(h.replayItemHeaders)
	for i, j := range order {
		h.replayItems[i], h.replayItemHeaders[i] = items[j], headers[j]
	}
	return nil
}

func (h *responsesStreamEventHandler) persistentExpiry(send eventSender) error {
	// Never dispatch tool calls from an expired response.
	if err := h.emitUsage(send); err != nil {
		return err
	}
	return core.ErrPersistentDeadlineExceeded
}

func (c *ResponsesClient) streamPersistentPrepared(ctx context.Context, wsReq, httpPayload ResponsesRequest, buildContinuationInput, buildFullInput func() []ResponsesInputItem, debugRaw bool, generation uint64) (Stream, error) {
	ws := c.UseWebSocket && !c.websocketDisabled && !wsReq.ForceHTTP
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !time.Now().Before(wsReq.Persistent.Deadline()) {
			return nil, core.ErrPersistentDeadlineExceeded
		}
		var stream Stream
		var err error
		if ws {
			stream, err = c.streamWebSocketPrepared(ctx, wsReq, buildContinuationInput, buildFullInput, debugRaw, generation)
			if errors.Is(err, errResponsesWebSocketPoolSaturated) && !wsReq.ForceWebSocket {
				ws = false
			}
		}
		if !ws {
			if wsReq.ForceWebSocket {
				return nil, fmt.Errorf("required Responses WebSocket transport is unavailable")
			}
			stream, err = c.streamHTTPPrepared(ctx, httpPayload, buildFullInput, generation, debugRaw)
			err = persistentRequestError(err)
		}
		// Never wrap Recv: even a drop before the first event can follow a
		// successful dispatch. Only retry a provably unstarted request.
		if err == nil || attempt >= responsesWebSocketMaxAttempts || !persistentOpenRetry(err, ws) {
			return stream, err
		}
		wait := responsesWebSocketBackoff(attempt)
		var hinted interface{ RetryAfterDelay() (time.Duration, bool) }
		if errors.As(err, &hinted) {
			if delay, ok := hinted.RetryAfterDelay(); ok {
				wait = max(wait, delay)
			}
		}
		if wait > responsesWebSocketMaxBackoff || !time.Now().Add(wait).Before(wsReq.Persistent.Deadline()) {
			return nil, err
		}
		if err := sleepWithContext(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func persistentOpenRetry(err error, handshake bool) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		// During upgrade the inference body has not yet been sent. A 5xx
		// after an HTTP POST, in contrast, may be from a downstream proxy.
		code := status.HTTPStatusCode()
		return code == http.StatusTooManyRequests || (handshake && providerhttp.RetryableStatus(code))
	}
	var limited *core.RateLimitError
	return errors.As(err, &limited)
}

func persistentRequestError(err error) error {
	status, ok := err.(interface{ ProtocolBody() string })
	if !ok {
		return err
	}
	var payload struct {
		Error responsesError `json:"error"`
	}
	if json.Unmarshal([]byte(status.ProtocolBody()), &payload) == nil && payload.Error.Code == reasoningDeadlineExceeded {
		return core.ErrPersistentDeadlineExceeded
	}
	return err
}
