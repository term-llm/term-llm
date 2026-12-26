package ui

import (
	"encoding/json"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools"
)

// StreamEventType identifies the type of stream event
type StreamEventType int

const (
	StreamEventText StreamEventType = iota
	StreamEventToolStart
	StreamEventToolEnd
	StreamEventUsage
	StreamEventPhase
	StreamEventRetry
	StreamEventDone
	StreamEventError
	StreamEventImage       // Legacy image produced by tool
	StreamEventMedia       // Image, video, or audio produced for presentation
	StreamEventDiff        // Diff from edit tool
	StreamEventSteering    // User steered a message mid-stream
	StreamEventModelSwitch // Request model changed at a provider-turn boundary
	StreamEventAttemptDiscard
	StreamEventReasoning             // Classified, non-encrypted reasoning text/metadata
	StreamEventGenerationActivity    // Hidden generation activity (for timing only)
	StreamEventFileChange            // Persisted attributed file change metadata
	StreamEventFilesystemObservation // Detected non-attributed filesystem effect
	StreamEventOutputClaimDiagnostic // Shell claim/tracking diagnostic
	StreamEventGuardian              // Guardian review correlated with a tool call
	StreamEventCacheKeepalive        // Usage of a prompt cache keepalive request
)

// StreamEvent represents a unified event from the LLM stream.
// Used by both ask and chat commands for consistent event handling.
type StreamEvent struct {
	Type StreamEventType

	// Text content (for StreamEventText)
	Text string

	// DiscardTextDeltas counts the most recent text events withdrawn by a retry.
	DiscardTextDeltas int
	DiscardTextBytes  int // same suffix in bytes for buffered text consumers

	// Model of a StreamEventCacheKeepalive
	Model string

	// Model switch metadata (for StreamEventModelSwitch)
	ReasoningEffort string

	// Steering metadata (for StreamEventSteering)
	SteeringID string
	Message    core.Message

	// Tool events (for StreamEventToolStart, StreamEventToolEnd)
	ToolCallID  string
	ToolName    string
	ToolInfo    string
	ToolArgs    json.RawMessage
	ToolSuccess bool
	// Script observations and compact agent lifecycle receipts only. Other
	// tools must not retain their potentially large output on UI events.
	ToolOutput       string
	ToolContentParts []core.ToolContentPart

	// Guardian review (for StreamEventGuardian)
	Guardian tools.GuardianEvent

	// Usage/stats (for StreamEventUsage)
	InputTokens   int
	OutputTokens  int
	CachedTokens  int
	WriteTokens   int
	Write1hTokens int // Part of WriteTokens billed at the one-hour cache rate
	WebSearches   int // Provider-run searches billed per search

	// Phase/retry (for StreamEventPhase, StreamEventRetry)
	Phase        string
	RetryAttempt int
	RetryMax     int
	RetryWait    float64

	// Completion (for StreamEventDone)
	Done   bool
	Tokens int // Total output tokens at completion

	// Error (for StreamEventError)
	Err error

	// Image/media presentation.
	ImagePath string
	Media     core.MediaArtifact

	// Diff (for StreamEventDiff)
	DiffPath      string
	DiffOld       string
	DiffNew       string
	DiffLine      int    // 1-indexed starting line number (0 = unknown)
	DiffOperation string // Optional operation hint, e.g. "create" for new files

	// File change metadata (for StreamEventFileChange). Contents are never
	// carried on events; viewers fetch diffs from the session endpoints.
	FileChange            core.FileChange
	FilesystemObservation core.FilesystemObservationSummary
	OutputClaimDiagnostic core.OutputClaimDiagnostic

	// Reasoning (for StreamEventReasoning). Encrypted replay payloads are never
	// included here; surfaces decide display policy from the classified text.
	ReasoningKind        core.ReasoningKind
	ReasoningText        string
	ReasoningTitle       string
	ReasoningItemID      string
	ReasoningFinal       bool
	ReasoningDisplayable bool
}

// TextEvent creates a text delta event
func TextEvent(text string) StreamEvent {
	return StreamEvent{
		Type: StreamEventText,
		Text: text,
	}
}

// AttemptText counts provisional, nonempty text events before adapters hide
// internal tool calls. JSON consumers cannot infer these boundaries themselves.
type AttemptText struct {
	turn, deltas, bytes int
}

func (a *AttemptText) Observe(ev core.Event) {
	if ev.ProviderTurnIndexSet && ev.ProviderTurnIndex != a.turn {
		*a = AttemptText{turn: ev.ProviderTurnIndex}
	}
	switch ev.Type {
	case core.EventTextDelta:
		if ev.Text != "" {
			a.deltas++
			a.bytes += len(ev.Text)
		}
	case core.EventToolCall, core.EventDiscoveryCall, core.EventToolExecStart, core.EventDone:
		a.deltas, a.bytes = 0, 0
	}
}

func (a *AttemptText) Discard() StreamEvent {
	ev := AttemptDiscardEvent()
	ev.DiscardTextDeltas = a.deltas
	ev.DiscardTextBytes = a.bytes
	a.deltas, a.bytes = 0, 0
	return ev
}

func AttemptDiscardEvent() StreamEvent {
	return StreamEvent{Type: StreamEventAttemptDiscard}
}

func GenerationActivityEvent() StreamEvent {
	return StreamEvent{Type: StreamEventGenerationActivity}
}

// ReasoningEvent creates a classified, non-encrypted reasoning stream event.
func ReasoningEvent(kind core.ReasoningKind, text, title, itemID string, final bool, displayable bool) StreamEvent {
	return StreamEvent{
		Type:                 StreamEventReasoning,
		ReasoningKind:        core.NormalizeReasoningKind(kind),
		ReasoningText:        text,
		ReasoningTitle:       title,
		ReasoningItemID:      itemID,
		ReasoningFinal:       final,
		ReasoningDisplayable: displayable,
	}
}

// ToolStartEvent creates a tool execution start event
func ToolStartEvent(callID, name, info string, args json.RawMessage) StreamEvent {
	return StreamEvent{
		Type:       StreamEventToolStart,
		ToolCallID: callID,
		ToolName:   name,
		ToolInfo:   info,
		ToolArgs:   args,
	}
}

// ToolEndEvent creates a tool execution end event
func ToolEndEvent(callID, name, info string, success bool) StreamEvent {
	return StreamEvent{
		Type:        StreamEventToolEnd,
		ToolCallID:  callID,
		ToolName:    name,
		ToolInfo:    info,
		ToolSuccess: success,
	}
}

// GuardianReviewEvent creates a guardian review event correlated with a tool call.
func GuardianReviewEvent(event tools.GuardianEvent) StreamEvent {
	return StreamEvent{Type: StreamEventGuardian, Guardian: event}
}

// UsageEvent creates a usage/token update event
func UsageEvent(u core.Usage) StreamEvent {
	return StreamEvent{
		Type:          StreamEventUsage,
		InputTokens:   u.InputTokens,
		OutputTokens:  u.OutputTokens,
		CachedTokens:  u.CachedInputTokens,
		WriteTokens:   u.CacheWriteTokens,
		Write1hTokens: u.CacheWrite1hTokens,
		WebSearches:   u.WebSearchRequests,
	}
}

// CacheKeepaliveEvent reports a prompt cache keepalive request, which is no model call.
func CacheKeepaliveEvent(model string, u core.Usage) StreamEvent {
	event := UsageEvent(u)
	event.Type, event.Model = StreamEventCacheKeepalive, model
	return event
}

// TokenUsage returns the token counts of a usage event.
func (e StreamEvent) TokenUsage() core.Usage {
	return core.Usage{
		InputTokens: e.InputTokens, OutputTokens: e.OutputTokens,
		CachedInputTokens: e.CachedTokens, CacheWriteTokens: e.WriteTokens, CacheWrite1hTokens: e.Write1hTokens,
	}
}

// PhaseEvent creates a phase change event
func PhaseEvent(phase string) StreamEvent {
	return StreamEvent{
		Type:  StreamEventPhase,
		Phase: phase,
	}
}

// RetryAttemptLabel formats retry attempt progress. A max value of 0 means the
// retry policy is time-budgeted and has no fixed attempt ceiling.
func RetryAttemptLabel(attempt, max int) string {
	if max > 0 {
		return fmt.Sprintf("%d/%d", attempt, max)
	}
	return fmt.Sprintf("attempt %d", attempt)
}

// FormatRetryStatus returns a consistent, cause-neutral retry status string for
// CLI/TUI surfaces (retries cover rate limits, transient server errors, and
// transport drops). Empty label defaults to "Retrying". precision controls the
// wait seconds decimal places; suffix is often "..." for live terminal status
// messages.
func FormatRetryStatus(label string, attempt, max int, waitSecs float64, precision int, suffix string) string {
	if label == "" {
		label = "Retrying"
	}
	if precision < 0 {
		precision = 0
	}
	wait := fmt.Sprintf("%.*f", precision, waitSecs)
	return fmt.Sprintf("%s (%s), waiting %ss%s", label, RetryAttemptLabel(attempt, max), wait, suffix)
}

// RetryStatus formats this event as retry status text.
func (e StreamEvent) RetryStatus(label string, precision int, suffix string) string {
	return FormatRetryStatus(label, e.RetryAttempt, e.RetryMax, e.RetryWait, precision, suffix)
}

// RetryEvent creates a retry notification event
func RetryEvent(attempt, max int, waitSecs float64) StreamEvent {
	return StreamEvent{
		Type:         StreamEventRetry,
		RetryAttempt: attempt,
		RetryMax:     max,
		RetryWait:    waitSecs,
	}
}

// DoneEvent creates a stream completion event
func DoneEvent(totalTokens int) StreamEvent {
	return StreamEvent{
		Type:   StreamEventDone,
		Done:   true,
		Tokens: totalTokens,
	}
}

// ErrorEvent creates an error event
func ErrorEvent(err error) StreamEvent {
	return StreamEvent{
		Type: StreamEventError,
		Err:  err,
	}
}

// ImageEvent creates an image event
func ImageEvent(path string) StreamEvent {
	return StreamEvent{
		Type:      StreamEventImage,
		ImagePath: path,
	}
}

// MediaEvent creates an ordered image/video/audio presentation event.
func MediaEvent(media core.MediaArtifact) StreamEvent {
	return StreamEvent{Type: StreamEventMedia, Media: media}
}

// DiffEventWithOperation creates a diff event with an operation hint.
func DiffEventWithOperation(path, old, new string, line int, operation string) StreamEvent {
	return StreamEvent{
		Type:          StreamEventDiff,
		DiffPath:      path,
		DiffOld:       old,
		DiffNew:       new,
		DiffLine:      line,
		DiffOperation: operation,
	}
}

// FileChangeEvent creates a file-change metadata event (file tracking).
func FileChangeEvent(fc core.FileChange) StreamEvent {
	return StreamEvent{Type: StreamEventFileChange, FileChange: fc}
}

func FilesystemObservationEvent(obs core.FilesystemObservationSummary) StreamEvent {
	return StreamEvent{Type: StreamEventFilesystemObservation, FilesystemObservation: obs}
}

func OutputClaimDiagnosticEvent(diagnostic core.OutputClaimDiagnostic) StreamEvent {
	return StreamEvent{Type: StreamEventOutputClaimDiagnostic, OutputClaimDiagnostic: diagnostic}
}

// ModelSwitchEvent creates an event for an in-run request model change.
func ModelSwitchEvent(model, reasoningEffort string) StreamEvent {
	return StreamEvent{
		Type:            StreamEventModelSwitch,
		Text:            model,
		ReasoningEffort: reasoningEffort,
	}
}

// SteeringEvent creates an steering event (user message injected mid-stream).
func SteeringEvent(text, steeringID string) StreamEvent {
	return SteeringEventWithMessage(text, steeringID, core.Message{})
}

// SteeringEventWithMessage creates an steering event with structured content.
func SteeringEventWithMessage(text, steeringID string, msg core.Message) StreamEvent {
	return StreamEvent{
		Type:       StreamEventSteering,
		Text:       text,
		SteeringID: steeringID,
		Message:    msg,
	}
}
