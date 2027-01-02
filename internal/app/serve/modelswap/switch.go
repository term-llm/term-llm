package modelswap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	transcriptstore "github.com/term-llm/term-llm/internal/session/transcript"
)

// Switch is one model or effort change. Its marker is recorded with the turn's
// input, before the target is called, and the same row later gets the outcome.
// A nil Switch records nothing.
type Switch struct {
	sessionID string
	// session, if set, is saved with the marker: the change needs no answer from
	// the target to take effect.
	session *session.Session

	// idle marks a switch made between turns.
	idle bool

	mu        sync.Mutex
	marker    core.ModelSwapMarker
	opened    bool // the turn's input is part of the conversation
	recorded  bool
	stored    bool
	input     []core.Message // as the client sent it
	inputRows []core.Message // as stored, with what the runtime added
	turnIndex int
	pending   *pendingContext
	resumed   bool
	lost      bool
	nested    []core.ModelSwapMarker // changes during the turn, in order
	save      func(context.Context) (applied bool, err error)
	midTurn   bool // save is running, while others may change the session
}

// pendingContext is what the target runs on until the switch is committed. The
// stored conversation is still the previous model's.
type pendingContext struct {
	rows      []session.Message
	afterID   int64 // where rows belong; 0 means before the input
	routingID string
}

// NewSwitch describes a change in sessionID that has not been recorded yet.
func NewSwitch(sessionID string, marker core.ModelSwapMarker) *Switch {
	return &Switch{sessionID: sessionID, marker: marker}
}

// NewSessionSwitch describes a change that takes effect as soon as it is
// recorded, by saving sess.
func NewSessionSwitch(sess *session.Session, marker core.ModelSwapMarker) *Switch {
	marker.Status = core.ModelSwapSucceeded
	return &Switch{sessionID: sess.ID, session: sess, marker: marker}
}

// BetweenTurns notes that no message triggers the switch, and returns it.
func (s *Switch) BetweenTurns() *Switch {
	s.idle = true
	return s
}

// Session returns the metadata to save with the marker, if any.
func (s *Switch) Session() *session.Session {
	if s == nil {
		return nil
	}
	return s.session
}

type switchKey struct{}

// WithSwitch makes sw available to the turn that performs it.
func WithSwitch(ctx context.Context, sw *Switch) context.Context {
	return context.WithValue(ctx, switchKey{}, sw)
}

// FromContext returns sessionID's switch. Child sessions inherit the context
// but not the switch.
func FromContext(ctx context.Context, sessionID string) *Switch {
	sw, _ := ctx.Value(switchKey{}).(*Switch)
	if sw == nil || sw.sessionID != sessionID {
		return nil
	}
	return sw
}

// Message returns the marker as a transcript row. The first call names the
// boundary after runID, so live events and the stored row share an identity.
func (s *Switch) Message(runID string) core.Message {
	return core.ModelSwapEventMessage(s.identified(runID))
}

// Event returns the response.model_switch payload for the current marker. It is
// superseded if the turn has changed the model or effort again since.
func (s *Switch) Event(runID string) map[string]any {
	payload := EventPayload(s.identified(runID))
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nested) > 0 {
		payload["superseded"] = true
	}
	return payload
}

// Marker returns the marker, which Message has named.
func (s *Switch) Marker() core.ModelSwapMarker {
	return s.identified("")
}

func (s *Switch) identified(runID string) core.ModelSwapMarker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marker.BoundaryID == "" {
		if runID == "" {
			runID = session.NewID()
		}
		if s.idle {
			runID = IdleBoundaryPrefix + runID
		}
		s.marker.BoundaryID = runID + ":model-swap"
	}
	return s.marker
}

// MarkOpened notes that the turn's input is part of the conversation. rows is the
// input as stored, which may include messages that the runtime added.
func (s *Switch) MarkOpened(input, rows []core.Message, turnIndex int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.opened {
		s.opened, s.input, s.inputRows, s.turnIndex = true, input, rows, turnIndex
	}
}

// Opened reports whether MarkOpened was called.
func (s *Switch) Opened() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
}

// MarkRecorded notes that the marker follows the turn's input in the
// transcript, or only in the runtime's history if it is not stored.
func (s *Switch) MarkRecorded(stored bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded, s.stored = true, stored
}

// Recorded reports whether MarkRecorded was called.
func (s *Switch) Recorded() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorded
}

// Input returns the input of the turn that recorded the marker.
func (s *Switch) Input() []core.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.input
}

// Resolve sets the outcome that Message and Event report.
func (s *Switch) Resolve(status, strategy string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marker.Status, s.marker.Strategy, s.marker.DisplayText = status, strategy, ""
}

// ChangedTo notes a change of model or effort that the target made during the
// turn. It takes effect with the switch.
func (s *Switch) ChangedTo(marker core.ModelSwapMarker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nested = append(s.nested, marker)
}

// AbandonChanges returns the changes made during the turn with status, which the
// switch they depended on is about to get.
func (s *Switch) AbandonChanges(status string) []core.ModelSwapMarker {
	s.mu.Lock()
	defer s.mu.Unlock()
	abandoned := s.nested
	s.nested = nil
	for i := range abandoned {
		abandoned[i].Status, abandoned[i].DisplayText = status, ""
	}
	return abandoned
}

// Final returns the model and effort the turn ended on, given the requested ones.
func (s *Switch) Final(model, effort string) (string, string) {
	if s == nil {
		return model, effort
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nested) > 0 {
		last := s.nested[len(s.nested)-1]
		return last.ToModel, last.ToEffort
	}
	return model, effort
}

// BeginHandover makes the turn continue from briefing. It returns the history
// and the input for the target; history is the conversation so far. The stored
// conversation stays as it is, with new output appended to it, until Save
// commits the switch. Whatever ends the turn before that leaves the previous
// model its full context.
func (s *Switch) BeginHandover(briefing, history []core.Message) (seed, input []core.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	briefing = withAnsweredCalls(briefing, history, s.input)
	pending := &pendingContext{}
	for _, msg := range briefing {
		row := session.NewMessage(s.sessionID, msg, -1)
		row.CompactionTail = msg.Role == core.RoleAssistant // the acknowledgement is not part of the conversation
		pending.rows = append(pending.rows, *row)
	}
	s.pending = pending
	seed, input = briefing, append([]core.Message(nil), s.input...)
	if !s.stored {
		// The runtime's history is the only record of this and earlier switches.
		seed = nil
		for _, msg := range history {
			if IsMarker(msg) {
				seed = append(seed, msg)
			}
		}
		seed, input = append(seed, briefing...), append(input, core.ModelSwapEventMessage(s.marker))
	}
	return seed, input
}

// withAnsweredCalls adds to briefing the tool calls that input answers. They are
// in the history that the briefing replaces, and providers refuse or drop a
// result without its call.
func withAnsweredCalls(briefing, history, input []core.Message) []core.Message {
	unanswered := map[string]bool{}
	for _, msg := range input {
		for _, part := range msg.Parts {
			if part.ToolCall != nil {
				delete(unanswered, part.ToolCall.ID)
			} else if part.ToolResult != nil {
				unanswered[part.ToolResult.ID] = true
			}
		}
	}
	var calls []core.Part
	for i := len(history) - 1; i >= 0 && len(unanswered) > 0; i-- {
		for _, part := range history[i].Parts {
			if part.ToolCall != nil && unanswered[part.ToolCall.ID] {
				calls = append(calls, core.Part{Type: core.PartToolCall, ToolCall: part.ToolCall})
				delete(unanswered, part.ToolCall.ID)
			}
		}
	}
	if len(calls) == 0 {
		return briefing
	}
	briefing = append([]core.Message(nil), briefing...)
	if last := len(briefing) - 1; last >= 0 && briefing[last].Role == core.RoleAssistant {
		briefing[last].Parts = append(append([]core.Part(nil), briefing[last].Parts...), calls...)
		return briefing
	}
	return append(briefing, core.Message{Role: core.RoleAssistant, Parts: calls})
}

// StageCompaction makes rows the context of the rest of the turn: the target
// summarized the conversation before the switch was committed. They belong after
// everything stored so far, except for the row openID that is still being written.
func (s *Switch) StageCompaction(ctx context.Context, store session.Store, rows []session.Message, openID int64, routingID string) error {
	stored, err := activeRows(ctx, store, s.sessionID)
	if err != nil {
		return fmt.Errorf("find end of transcript: %w", err)
	}
	end := len(stored)
	for i, row := range stored {
		if row.ID == openID {
			end = i
		}
	}
	if end == 0 {
		return fmt.Errorf("find end of transcript: %w", session.ErrNotFound)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = &pendingContext{rows: rows, afterID: stored[end-1].ID, routingID: routingID}
	return nil
}

// ContextPending reports whether the turn runs on a context that is not stored
// yet, so that it must not be written over the stored one.
func (s *Switch) ContextPending() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != nil
}

// BriefingPending reports whether the pending context is a handover briefing,
// which goes before the turn's input.
func (s *Switch) BriefingPending() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != nil && s.pending.afterID == 0
}

// EndPendingContext notes that the stored context caught up with the turn's.
func (s *Switch) EndPendingContext() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = nil
}

// ResumeInput reports, once, that the input about to run was already stored by
// the attempt before a handover, as turn turnIndex.
func (s *Switch) ResumeInput() (turnIndex int, ok bool) {
	if s == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil || s.resumed {
		return 0, false
	}
	s.resumed = true
	return s.turnIndex, true
}

// MarkOutputLost notes that some of the turn's output could not be stored.
func (s *Switch) MarkOutputLost() {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lost = true
	}
}

// OutputLost reports whether MarkOutputLost was called.
func (s *Switch) OutputLost() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lost
}

// commit describes what takes effect with the marker, which is at rows[at].
func (s *Switch) commit(sess *session.Session, withEstimate bool, rows []session.Message, at int) (*session.SwitchCommit, error) {
	if sess == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	commit := &session.SwitchCommit{Session: sess, ModelOnly: s.midTurn, WithContextEstimate: withEstimate, KeepRedo: s.idle}
	if s.pending == nil {
		return commit, nil
	}
	commit.Context, commit.CacheRoutingID = s.pending.rows, s.pending.routingID
	if commit.AfterID = s.pending.afterID; commit.AfterID == 0 {
		if commit.BeforeID = firstInputRow(rows[:at], s.inputRows); commit.BeforeID == 0 {
			return nil, errors.New("the input of the switch is no longer in the transcript")
		}
	}
	return commit, nil
}

// firstInputRow finds the row that starts input, the last messages of rows. Other
// processes may have added rows in between.
func firstInputRow(rows []session.Message, input []core.Message) (id int64) {
	next := len(input) - 1
	for i := len(rows) - 1; i >= 0 && next >= 0; i-- {
		want := session.NewMessage(rows[i].SessionID, input[next], -1)
		if rows[i].Role == want.Role && rows[i].TextContent == want.TextContent && rows[i].ClientMessageID == want.ClientMessageID {
			id = rows[i].ID
			next--
		}
	}
	if next >= 0 {
		return 0
	}
	return id
}

// Save stores msg, the marker with its outcome, in place of the recorded one, or
// at the end if none was. With sess, the switch takes effect: one transaction
// also saves sess and any pending context. applied is false if store cannot do
// that, and then only the marker and sess are saved.
func (s *Switch) Save(ctx context.Context, store session.Store, msg core.Message, sess *session.Session, withEstimate bool) (rev int64, applied bool, err error) {
	rows, at, err := findMarker(ctx, store, s.sessionID, s.Marker().BoundaryID)
	if err != nil && !errors.Is(err, session.ErrNotFound) {
		return 0, false, err
	}
	found := err == nil
	commit, err := s.commit(sess, withEstimate, rows, max(at, 0))
	if err != nil {
		return 0, false, err
	}
	ctx = session.WithSwitchCommit(ctx, commit)
	if found {
		rev, err = updateMarker(ctx, store, rows[at], msg)
	} else {
		rev, err = transcriptstore.AddMessageWithTranscriptRev(ctx, store, s.sessionID, session.NewMessage(s.sessionID, msg, -1))
	}
	if err != nil {
		return 0, false, err
	}
	if commit == nil || commit.Applied() {
		return rev, commit.Applied(), nil
	}
	return rev, false, saveSession(ctx, store, sess, withEstimate)
}

// UpdateMarker stores msg in place of the marker with the same boundary.
func UpdateMarker(ctx context.Context, store session.Store, sessionID string, msg core.Message) (int64, error) {
	marker, _ := core.ParseModelSwapMarker(msg)
	rows, at, err := findMarker(ctx, store, sessionID, marker.BoundaryID)
	if err != nil {
		return 0, err
	}
	return updateMarker(ctx, store, rows[at], msg)
}

func updateMarker(ctx context.Context, store session.Store, row session.Message, msg core.Message) (int64, error) {
	updated := session.NewMessage(row.SessionID, msg, row.Sequence)
	updated.ID, updated.TurnIndex, updated.CompactionTail, updated.CreatedAt = row.ID, row.TurnIndex, row.CompactionTail, row.CreatedAt
	return transcriptstore.UpdateStreamingMessageWithTranscriptRev(ctx, store, row.SessionID, updated, true)
}

// findMarker finds a marker by its boundary, since rewriting the active context
// replaces row IDs. at is its index in rows, the transcript.
func findMarker(ctx context.Context, store session.Store, sessionID, boundary string) (rows []session.Message, at int, err error) {
	// A compaction moves the marker to the archive, so look there last.
	for _, load := range []func(context.Context, session.Store, string) ([]session.Message, error){activeRows, allRows} {
		if rows, err = load(ctx, store, sessionID); err != nil {
			return nil, -1, fmt.Errorf("load transcript: %w", err)
		}
		for i := len(rows) - 1; i >= 0; i-- {
			if marker, ok := core.ParseModelSwapMarker(rows[i].ToLLMMessage()); ok && marker.BoundaryID == boundary {
				return rows, i, nil
			}
		}
	}
	return rows, -1, session.ErrNotFound
}

func activeRows(ctx context.Context, store session.Store, sessionID string) ([]session.Message, error) {
	sess, err := store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, err
	}
	return session.LoadActiveMessages(ctx, store, sess)
}

func allRows(ctx context.Context, store session.Store, sessionID string) ([]session.Message, error) {
	return store.GetMessages(ctx, sessionID, 0, 0)
}

type saveSessionKey struct{}

// WithSave makes SaveSession call save, which commits a switch together with
// the session metadata it is given.
func WithSave(ctx context.Context, save func(sess *session.Session, withEstimate bool) error) context.Context {
	return context.WithValue(ctx, saveSessionKey{}, save)
}

// SaveSession saves sess, through the function installed by WithSave if any.
// Otherwise it writes nothing if changed is false.
func SaveSession(ctx context.Context, store session.Store, sess *session.Session, withEstimate, changed bool) error {
	if save, _ := ctx.Value(saveSessionKey{}).(func(*session.Session, bool) error); save != nil {
		return save(sess, withEstimate)
	}
	if !withEstimate && !changed {
		return nil
	}
	return saveSession(ctx, store, sess, withEstimate)
}

func saveSession(ctx context.Context, store session.Store, sess *session.Session, withEstimate bool) error {
	if withEstimate {
		return store.UpdateWithContextEstimate(ctx, sess)
	}
	return store.Update(ctx, sess)
}

// ReplaceMarker returns history with msg in place of the marker it updates.
func ReplaceMarker(history []core.Message, msg core.Message) []core.Message {
	want, _ := core.ParseModelSwapMarker(msg)
	for i := len(history) - 1; i >= 0; i-- {
		if marker, ok := core.ParseModelSwapMarker(history[i]); ok && marker.BoundaryID == want.BoundaryID {
			updated := append([]core.Message(nil), history...)
			updated[i] = msg
			return updated
		}
	}
	return history
}

// EventPayload is the response.model_switch event for marker.
func EventPayload(marker core.ModelSwapMarker) map[string]any {
	payload := map[string]any{
		"model":                 marker.ToModel,
		"reasoning_effort":      marker.ToEffort,
		"from_provider":         marker.FromProvider,
		"from_model":            marker.FromModel,
		"from_reasoning_effort": marker.FromEffort,
		"to_provider":           marker.ToProvider,
		"to_model":              marker.ToModel,
		"to_reasoning_effort":   marker.ToEffort,
		"boundary_id":           marker.BoundaryID,
		"swap_status":           marker.Status,
		"swap_strategy":         marker.Strategy,
		"message":               core.FormatModelSwapMarker(marker),
	}
	if marker.Refusal != nil {
		payload["refusal"] = marker.Refusal
	}
	return payload
}

// MarkerFromEvent reads a response.model_switch payload back into a marker.
func MarkerFromEvent(payload map[string]any) core.ModelSwapMarker {
	field := func(key string) string {
		value, _ := payload[key].(string)
		return strings.TrimSpace(value)
	}
	marker := core.ModelSwapMarker{
		Type:         core.ModelSwapEventType,
		FromProvider: field("from_provider"),
		FromModel:    field("from_model"),
		FromEffort:   field("from_reasoning_effort"),
		ToProvider:   field("to_provider"),
		ToModel:      field("to_model"),
		ToEffort:     field("to_reasoning_effort"),
		BoundaryID:   field("boundary_id"),
		Status:       cmp.Or(field("swap_status"), core.ModelSwapSucceeded),
		Strategy:     field("swap_strategy"),
	}
	switch reason := payload["refusal"].(type) {
	case *core.RefusalDetails:
		marker.Refusal = reason
	case map[string]any: // replayed JSON
		r := new(core.RefusalDetails)
		r.Type, _ = reason["type"].(string)
		r.Code, _ = reason["code"].(string)
		r.Message, _ = reason["message"].(string)
		marker.Refusal = r
	}
	marker.DisplayText = cmp.Or(field("message"), core.FormatModelSwapMarker(marker))
	return marker
}

// SameProvider describes a change that took effect without replacing the runtime.
func SameProvider(provider, fromModel, fromEffort, toModel, toEffort, boundaryID string) core.ModelSwapMarker {
	return core.ModelSwapMarker{
		FromProvider: provider, FromModel: fromModel, FromEffort: fromEffort,
		ToProvider: provider, ToModel: toModel, ToEffort: toEffort,
		BoundaryID: boundaryID, Status: core.ModelSwapSucceeded,
	}
}
