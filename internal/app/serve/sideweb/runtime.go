// Package sideweb owns the web side-question lifecycle, action dispatch and in-memory receipts.
package sideweb

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/runboundary"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/sidequestion"
)

type Runtime struct {
	mu          sync.Mutex
	running     bool
	dispatching bool
	generation  uint64
	cancel      context.CancelFunc
	done        chan struct{}
	history     []sidequestion.Entry
	// anchor is the main boundary a side question branches from: its messages and
	// the provider state captured with them, as one value.
	anchor          sidequestion.Anchor
	lane            *sidequestion.Lane
	snapshotReady   bool
	context         []core.Message
	providerKey     string
	model           string
	reasoningEffort string
	reasoningMode   string
	question        string
	response        []byte
	synthetic       bool
	usage           core.Usage
	totalUsage      core.Usage
	requestCount    int
	lastError       string
}

type View struct {
	Running    bool                 `json:"running"`
	Question   string               `json:"question,omitempty"`
	Response   string               `json:"response,omitempty"`
	Synthetic  bool                 `json:"synthetic,omitempty"`
	Usage      core.Usage           `json:"usage"`
	TotalUsage core.Usage           `json:"total_usage"`
	Requests   int                  `json:"requests"`
	Error      string               `json:"error,omitempty"`
	Generation uint64               `json:"generation"`
	History    []sidequestion.Entry `json:"history"`
}

func (sq *Runtime) Running() bool   { sq.mu.Lock(); defer sq.mu.Unlock(); return sq.running }
func (sq *Runtime) HistoryLen() int { sq.mu.Lock(); defer sq.mu.Unlock(); return len(sq.history) }
func (sq *Runtime) Ready() bool     { sq.mu.Lock(); defer sq.mu.Unlock(); return sq.snapshotReady }
func (sq *Runtime) Anchor() sidequestion.Anchor {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	return sq.anchor.Clone()
}
func (sq *Runtime) Lane() *sidequestion.Lane { sq.mu.Lock(); defer sq.mu.Unlock(); return sq.lane }
func (sq *Runtime) Done() <-chan struct{}    { sq.mu.Lock(); defer sq.mu.Unlock(); return sq.done }

func (sq *Runtime) Configure(contextMessages []core.Message, providerKey, model string) {
	sq.mu.Lock()
	sq.context = contextMessages
	sq.providerKey = providerKey
	sq.model = model
	sq.mu.Unlock()
}

func (sq *Runtime) UpdateConfig(contextMessages []core.Message, providerKey, model, effort, mode string) {
	sq.mu.Lock()
	// New provider/model identity must never end up attached to a lane branched
	// under the old one. The anchor keeps the identity its state belongs to, so
	// the seam refuses on a mismatch, but the lane's own session is dropped here.
	identityChanged := sq.providerKey != providerKey || sq.model != model
	sq.context = contextMessages
	sq.providerKey = providerKey
	sq.model = model
	sq.reasoningEffort = effort
	sq.reasoningMode = mode
	lane := sq.lane
	if identityChanged {
		sq.lane = nil
	}
	sq.mu.Unlock()
	if identityChanged {
		lane.Close()
	}
}

func (sq *Runtime) Initialize(anchor sidequestion.Anchor, contextMessages []core.Message, providerKey, model string) {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	if sq.snapshotReady {
		return
	}
	sq.anchor = anchor
	sq.context = contextMessages
	sq.providerKey = providerKey
	sq.model = model
	sq.snapshotReady = true
}

func (sq *Runtime) Refresh(anchor sidequestion.Anchor, contextMessages []core.Message, providerKey, model string) {
	sq.mu.Lock()
	// Only the path that persisted a row knows a branch point. Everything else
	// advances messages and provider state and leaves the last known row alone,
	// the way the TUI's durable boundary only ever advances. Invalidation clears
	// it along with the rest of the anchor.
	if anchor.DurableAnchorID <= 0 {
		anchor.DurableAnchorID = sq.anchor.DurableAnchorID
		anchor.Durable = sq.anchor.Durable
	}
	sq.anchor = anchor
	sq.context = contextMessages
	sq.providerKey = providerKey
	sq.model = model
	sq.snapshotReady = true
	sq.mu.Unlock()
}

func (sq *Runtime) Advance(snapshot []core.Message, identity runboundary.ProviderContext) {
	sq.mu.Lock()
	sq.anchor.Messages = snapshot
	sq.anchor.Provider = identity
	sq.snapshotReady = true
	sq.mu.Unlock()
}

func (sq *Runtime) Invalidate(identity runboundary.ProviderContext) {
	sq.CancelActive()
	sq.mu.Lock()
	// Provider identity is not part of what a transcript rewrite invalidates, and
	// a replay asked before the next refresh still needs the project directory.
	sq.anchor = sidequestion.Anchor{Provider: identity}
	sq.snapshotReady = true
	lane := sq.lane
	sq.lane = nil
	sq.mu.Unlock()
	lane.Close()
}

// Only a selection or a direct instruction in the current user message can
// authorize an effect. Neither the replayed transcript nor a provider's choice
// of tool can turn a private question into an action.
var (
	notifyMain   = regexp.MustCompile(`(?i)^(?:please +)?(?:(?:tell|ask|notify|remind) +(?:the +)?main(?: +session)?(?:[:,] *| +(?:to|that|about|not to) +)\S|(?:send|pass|relay) +(?:this|that|it) +(?:on +)?to +(?:the +)?main(?: +session)?[.!]?$)`)
	startSession = regexp.MustCompile(`(?i)^(?:please +)?start +(?:a +)?new +session(?:[:,] *| +to +)\S`)
)

func Instruction(question string) sidequestion.Action {
	q := strings.TrimSpace(question)
	if strings.ContainsAny(q, "?\r\n") {
		return ""
	}
	switch {
	case notifyMain.MatchString(q):
		return sidequestion.ActionNotify
	case startSession.MatchString(q):
		return sidequestion.ActionStart
	default:
		return ""
	}
}

type Backup struct {
	history         []sidequestion.Entry
	anchor          sidequestion.Anchor
	snapshotReady   bool
	context         []core.Message
	providerKey     string
	model           string
	reasoningEffort string
	reasoningMode   string
	question        string
	response        string
	synthetic       bool
	usage           core.Usage
	lastError       string
}

// backup round-trips the whole anchor rather than its messages alone, so a
// rollback cannot restore a snapshot without the provider state it belongs to.
// The lane is deliberately not part of it: a live provider branch is a lifecycle
// object, not restorable data, so a rollback drops it and the next question
// re-branches.
func (sq *Runtime) Backup() Backup {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	return Backup{
		history: append([]sidequestion.Entry(nil), sq.history...), anchor: sq.anchor.Clone(),
		snapshotReady: sq.snapshotReady, context: sidequestion.CloneMessages(sq.context), providerKey: sq.providerKey,
		model: sq.model, reasoningEffort: sq.reasoningEffort, reasoningMode: sq.reasoningMode,
		question: sq.question, response: string(sq.response), synthetic: sq.synthetic, usage: sq.usage, lastError: sq.lastError,
	}
}

func (sq *Runtime) Restore(backup Backup) {
	sq.mu.Lock()
	sq.history = append([]sidequestion.Entry(nil), backup.history...)
	sq.anchor = backup.anchor.Clone()
	sq.snapshotReady = backup.snapshotReady
	sq.context = sidequestion.CloneMessages(backup.context)
	sq.providerKey, sq.model = backup.providerKey, backup.model
	sq.reasoningEffort, sq.reasoningMode = backup.reasoningEffort, backup.reasoningMode
	sq.question = backup.question
	sq.response = []byte(backup.response)
	sq.synthetic, sq.usage, sq.lastError = backup.synthetic, backup.usage, backup.lastError
	lane := sq.lane
	sq.lane = nil
	sq.mu.Unlock()
	lane.Close()
}

func (sq *Runtime) View() View {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	return View{
		Running: sq.running, Question: sq.question, Response: string(sq.response),
		Synthetic: sq.synthetic, Usage: sq.usage, TotalUsage: sq.totalUsage, Requests: sq.requestCount, Error: sq.lastError,
		Generation: sq.generation, History: append([]sidequestion.Entry(nil), sq.history...),
	}
}

func (sq *Runtime) CancelActive() { sq.CancelGeneration(0) }

// CancelGeneration fences stale disconnects and delayed cancellation requests.
// Zero is an unconditional stop for lifecycle callers and older clients.
func (sq *Runtime) CancelGeneration(expected uint64) {
	sq.mu.Lock()
	if sq.dispatching || (expected != 0 && (!sq.running || expected != sq.generation)) {
		sq.mu.Unlock()
		return
	}
	cancel := sq.cancel
	sq.generation++
	sq.running = false
	sq.cancel = nil
	sq.response = nil
	sq.lastError = ""
	sq.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (sq *Runtime) ClearHistory() {
	sq.mu.Lock()
	// Invalidate the current generation even if the action has already crossed
	// its commit point. Clearing cannot undo the effect but must erase history.
	cancel := sq.cancel
	if sq.dispatching {
		cancel = nil
	}
	sq.generation++
	sq.running = false
	sq.cancel = nil
	sq.history = nil
	sq.question = ""
	sq.response = nil
	sq.synthetic = false
	sq.usage = core.Usage{}
	sq.lastError = ""
	lane := sq.lane
	sq.lane = nil
	sq.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	lane.Close()
}

func (sq *Runtime) Close(ctx context.Context) {
	sq.mu.Lock()
	cancel, done := sq.cancel, sq.done
	sq.generation++
	sq.running = false
	sq.cancel = nil
	sq.history = nil
	sq.question = ""
	sq.response = nil
	sq.anchor = sidequestion.Anchor{}
	sq.snapshotReady = false
	sq.context = nil
	lane := sq.lane
	sq.lane = nil
	sq.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	// Close the lane after the running turn has settled so its provider is not
	// released while a stream is still using it.
	lane.Close()
}

type ActionHandler func(context.Context, *sidequestion.Proposal) (*sidequestion.Receipt, error)

type Input struct {
	Question           string              `json:"question"`
	Action             sidequestion.Action `json:"action,omitempty"`
	ExpectedResponseID string              `json:"expected_response_id,omitempty"`
	Request            context.Context     `json:"-"`
	Execute            ActionHandler       `json:"-"`
}

func appendMissingSideContext(snapshot, contextMessages []core.Message) []core.Message {
	canonicalPrefix := len(snapshot) >= len(contextMessages)
	for i, candidate := range contextMessages {
		if i >= len(snapshot) || !equivalentMessage(snapshot[i], candidate) {
			canonicalPrefix = false
			break
		}
	}
	if canonicalPrefix {
		return sidequestion.CloneMessages(snapshot)
	}

	// Runtime-owned system/developer context is a request prefix. If any piece is
	// missing, rebuild the whole prefix in canonical order and remove matching
	// copies from the transcript rather than appending privileged roles after it.
	messages := sidequestion.CloneMessages(contextMessages)
	for _, existing := range snapshot {
		duplicate := false
		for _, candidate := range contextMessages {
			if equivalentMessage(existing, candidate) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			messages = append(messages, sidequestion.CloneMessages([]core.Message{existing})...)
		}
	}
	return messages
}

func equivalentMessage(a, b core.Message) bool {
	return a.Role == b.Role && core.MessageText(a) == core.MessageText(b)
}

// Host binds one turn to the owning runtime without copying its locks or live state.
type Host struct {
	Compacting, Active func() bool
	Provider           core.Provider
	Engine             *engine.Engine
	NewProvider        func(string, string) (core.Provider, error)
	RecordStats        func(string, string, core.Usage)
}

func (sq *Runtime) Start(input Input, host Host) (<-chan Event, uint64, error) {
	base := context.Background()
	if input.Request != nil {
		base = context.WithoutCancel(input.Request)
	}
	workCtx, release, reloadErr := restart.Default.Root(base)
	if reloadErr != nil {
		return nil, 0, reloadErr
	}
	defer release()
	question := strings.TrimSpace(input.Question)
	if question == "" {
		return nil, 0, errors.New("question is required")
	}
	if host.NewProvider == nil {
		return nil, 0, errors.New("side questions are unavailable")
	}

	sq.mu.Lock()
	if host.Compacting() {
		sq.mu.Unlock()
		return nil, 0, errors.New("Cannot ask a side question while conversation context is being compressed")
	}
	if sq.running {
		sq.mu.Unlock()
		return nil, 0, errors.New("A side question is already running")
	}
	if sq.done != nil {
		select {
		case <-sq.done:
			sq.done = nil
		default:
			sq.mu.Unlock()
			return nil, 0, errors.New("The previous side question is still stopping")
		}
	}
	providerKey := sq.providerKey
	model := sq.model
	reasoningEffort := sq.reasoningEffort
	reasoningMode := sq.reasoningMode
	stateGeneration := sq.generation
	anchor := sq.anchor.Clone()
	replayContext := sidequestion.CloneMessages(sq.context)
	history := append([]sidequestion.Entry(nil), sq.history...)
	if sq.lane == nil {
		sq.lane = &sidequestion.Lane{}
	}
	lane := sq.lane
	sq.mu.Unlock()

	inputLimit := 0
	if host.Engine != nil {
		inputLimit = host.Engine.InputLimit()
	}
	turn, err := lane.PrepareTurn(sidequestion.TurnRequest{
		Question:        question,
		Action:          input.Action,
		Anchor:          anchor,
		History:         history,
		ProviderKey:     providerKey,
		Model:           model,
		ReasoningEffort: reasoningEffort,
		ReasoningMode:   reasoningMode,
		InputLimit:      inputLimit,
		// Branching a CLI session the runtime still holds mid-turn has not been
		// proven safe, so lane creation waits for a settled boundary.
		AllowFork: !host.Active(),
		// Re-checked immediately before the branch streams: a request can arrive
		// and start a main run between preparing the branch and launching it.
		ForkStillAllowed: func() bool { return !host.Active() },
		ForkSource:       host.Provider,
		NewProvider:      host.NewProvider,
		PrepareReplayAnchor: func(messages []core.Message) []core.Message {
			return appendMissingSideContext(messages, replayContext)
		},
	})
	if err != nil {
		return nil, 0, err
	}

	sq.mu.Lock()
	if sq.running || sq.generation != stateGeneration || sq.lane != lane {
		sq.mu.Unlock()
		turn.Abandon()
		return nil, 0, errors.New("Side question state changed while preparing the request")
	}
	sq.generation++
	generation := sq.generation
	ctx, cancel := context.WithCancel(workCtx)
	done := make(chan struct{})
	events := make(chan Event, 64)
	sq.running = true
	sq.cancel = cancel
	sq.done = done
	sq.question = question
	sq.response = nil
	sq.synthetic = false
	sq.usage = core.Usage{}
	sq.lastError = ""
	sq.mu.Unlock()

	_ = restart.Default.Go(ctx, func(ctx context.Context) {
		defer close(events)
		defer cancel()
		defer func() {
			if recover() != nil {
				// Don't expose provider payloads or accidentally offer a second dispatch.
				sq.mu.Lock()
				sq.dispatching = false
				if sq.generation == generation {
					sq.running = false
					sq.cancel = nil
					sq.lastError = "Side question interrupted. Check the session before retrying."
				}
				select {
				case <-done:
				default:
					close(done)
				}
				sq.mu.Unlock()
			}
		}()
		// The lane owns its provider across turns and releases it itself: after a
		// replay turn, after a failed lane turn, and on teardown.
		result, runErr := turn.Run(ctx, func(event core.Event) {
			sq.mu.Lock()
			if generation == sq.generation {
				switch event.Type {
				case core.EventTextDelta:
					sq.response = append(sq.response, event.Text...)
				case core.EventAttemptDiscard:
					// Release an abandoned large attempt rather than retaining its
					// capacity for a potentially much smaller retry.
					sq.response = nil
				}
			}
			sq.mu.Unlock()
			if len(events) < cap(events)-1 {
				select {
				case events <- Event{Generation: generation, Event: event}:
				default:
				}
			}
		})

		host.RecordStats("side_question", model, result.Usage)
		if runErr == nil && input.Action != "" {
			result.Receipt, runErr = sq.dispatch(ctx, generation, input, &result)
		}
		sq.mu.Lock()
		sq.dispatching = false
		sq.totalUsage.Add(result.Usage)
		sq.requestCount++
		current := generation == sq.generation
		if current {
			sq.running = false
			sq.cancel = nil
			sq.usage = result.Usage
			if errors.Is(runErr, context.Canceled) {
				sq.response = nil
			} else if runErr != nil {
				sq.lastError = runErr.Error()
			} else {
				sq.synthetic = result.Synthetic
				if !result.Synthetic && strings.TrimSpace(result.Response) != "" {
					sq.history = sidequestion.AppendHistory(sq.history, sidequestion.Entry{
						Question: question, Response: result.Response, Receipt: result.Receipt, CreatedAt: time.Now(), Usage: result.Usage,
					})
					sq.question = ""
					sq.response = nil
				} else {
					// This is a replacement, not an append. Use an exact detached
					// buffer so a prior streamed response cannot pin excess capacity.
					sq.response = []byte(result.Response)
				}
			}
		}
		// Mark teardown complete before publishing the terminal event, so an
		// immediate follow-up cannot see a completed turn as still stopping.
		close(done)
		sq.mu.Unlock()
		if current {
			select {
			case events <- Event{Generation: generation, Result: &result, Err: runErr}:
			default:
			}
		}
	})
	return events, generation, nil
}

type Event struct {
	Generation uint64
	Event      core.Event
	Result     *sidequestion.Result
	Err        error
}

// Cancellation wins until the host accepts the proposal. Once accepted, a
// disconnect cannot undo admission or erase its receipt from side history.
func (sq *Runtime) dispatch(ctx context.Context, generation uint64, input Input, result *sidequestion.Result) (*sidequestion.Receipt, error) {
	if result.Synthetic {
		return nil, errors.New(result.Response)
	}
	if input.Execute == nil || result.Proposal == nil || input.Request == nil {
		return nil, errors.New("no valid side action was proposed")
	}
	sq.mu.Lock()
	if generation != sq.generation || ctx.Err() != nil || input.Request.Err() != nil {
		sq.mu.Unlock()
		return nil, context.Canceled
	}
	sq.dispatching = true
	sq.mu.Unlock()
	receipt, err := input.Execute(ctx, result.Proposal)
	if err != nil {
		return nil, err
	}
	receipt.Generation = generation
	result.Response = receiptResponse(receipt)
	return receipt, nil
}

// GET also drives delivery receipts. Engine ownership wins until a handoff
// commits to durable history. An unrelated active run says nothing about the
// fate of a steering ID, and only an explicit cancellation means removed.
func (sq *Runtime) RefreshReceipts(ctx context.Context, id string, view *View, e *engine.Engine, store session.Store) {
	if e == nil {
		return
	}
	var unresolved []string
	claimed := make(map[string]bool)
	for _, entry := range view.History {
		r := entry.Receipt
		if r == nil || r.Status != "queued" {
			continue
		}
		status, seen := e.SteeringIdentityStatus(r.SteeringID)
		switch {
		case status == engine.SteeringQueueCommitted:
			sq.setReceipt(r.SteeringID, "delivered")
		case !seen || status == engine.SteeringQueueFollowUpOwned:
			unresolved = append(unresolved, r.SteeringID)
			claimed[r.SteeringID] = seen
		}
	}
	if len(unresolved) > 0 {
		// The lookup also supports an in-memory runtime (nil store).
		rows, err := session.FindMessagesByClientMessageIDs(ctx, store, id, unresolved)
		if err == nil {
			for _, key := range unresolved {
				if rows[key] != nil {
					sq.setReceipt(key, "delivered")
				} else if !claimed[key] {
					sq.setReceipt(key, "failed")
				}
			}
		}
	}
	*view = sq.View()
}

// Removed is called only after the main queue accepted an explicit removal.
func (sq *Runtime) Removed(id string) { sq.setReceipt(id, "removed") }

func (sq *Runtime) setReceipt(id, status string) {
	sq.mu.Lock()
	defer sq.mu.Unlock()
	for i, entry := range sq.history {
		if entry.Receipt == nil || entry.Receipt.SteeringID != id {
			continue
		}
		if entry.Receipt.Status != "queued" && status != "removed" {
			return
		}
		// History snapshots are shallow: never mutate a shared receipt in place.
		receipt := *entry.Receipt
		receipt.Status = status
		sq.history[i].Receipt = &receipt
		sq.history[i].Response = receiptResponse(&receipt)
		return
	}
}

func receiptResponse(receipt *sidequestion.Receipt) string {
	return fmt.Sprintf("%s (%s): %s", receipt.Action, receipt.Status, receipt.Text)
}
