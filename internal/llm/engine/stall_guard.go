package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	planpkg "github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// StopReview is the bounded-evidence source for reviewing a text-only stop.
type StopReview struct {
	UserRequest, FinalText string
	ToolsThisRun           int
	LastToolName           string
	LastToolError          bool
	OpenPlanSteps          []string
	Threshold              float64
}

// StopGate optionally reviews non-empty stops that passed the deterministic rules.
type StopGate interface {
	// ReviewStop reports whether to continue. It must respect ctx and return false on error.
	ReviewStop(ctx context.Context, r StopReview) (cont bool, detail string)
}

// StallGuardPolicy applies to the provider and model that produced a stop.
type StallGuardPolicy struct {
	Shadow    bool // Review and log the decision without advancing the run.
	MaxNudges int  // 0 disables the guard.
	Threshold float64
}

// StallGuardOptions configures future runs on an engine.
type StallGuardOptions struct {
	Gate   StopGate                                      // nil: deterministic rules only.
	Policy func(provider, model string) StallGuardPolicy // nil disables the guard.
}

// SetStallGuard sets the options to snapshot at the start of each run.
func (e *Engine) SetStallGuard(o StallGuardOptions) {
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	e.stallGuard = o
}

// StallGuard returns the current options, for example when replacing an engine.
func (e *Engine) StallGuard() StallGuardOptions {
	if e == nil {
		return StallGuardOptions{}
	}
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return e.stallGuard
}

type stallGuardRunState struct {
	options StallGuardOptions
	core.StallGuardCheckpoint
}

// newStallGuardRunState seeds the request from history before this run; a
// resumed run restores the rest from its checkpoint.
func newStallGuardRunState(o StallGuardOptions, messages []core.Message, baseMessageCount int, resume *core.Continuation) *stallGuardRunState {
	if o.Policy == nil {
		return nil
	}
	s := &stallGuardRunState{options: o}
	if resume != nil && resume.StallGuard != nil {
		s.StallGuardCheckpoint = *resume.StallGuard
		s.UserRequest = core.PromptExcerpt(s.UserRequest)
		return s
	}
	for i := min(max(baseMessageCount, 0), len(messages)) - 1; i >= 0; i-- {
		if text, human := StallGuardPrompt(messages[i]); human {
			s.UserRequest = text
			break
		}
	}
	return s
}

// StallGuardPrompt extracts a bounded human request without file parts or
// generated context. An attachment-only turn is still a new human turn.
func StallGuardPrompt(msg core.Message) (string, bool) {
	if msg.Role != core.RoleUser || core.IsGoalSteeringMessage(msg) || core.IsStallGuardNudgeMessage(msg) {
		return "", false
	}
	if _, ok := core.JobNotificationOf(msg.Parts); ok {
		return "", false
	}
	var prompt strings.Builder
	for _, part := range msg.Parts {
		if part.Type != core.PartText {
			continue
		}
		text := part.Text
		if part.PromptExcerpt != nil {
			text = *part.PromptExcerpt
		}
		// Historical sessions may predate excerpt metadata. Omit ambiguous
		// embedded parts rather than trusting a closing marker in file data.
		if part.PromptExcerpt == nil && legacyContextPart(text) {
			continue
		}
		prompt.WriteString(text)
	}
	text := prompt.String()
	if isCompactionControlPromptText(text) || IsInternalCompactionSummaryText(text) ||
		(msg.ClientMessageID == "" && core.IsLegacyGoalSteeringText(text)) {
		return "", false
	}
	return core.PromptExcerpt(text), true
}

func legacyContextPart(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "<<<<< FILE: ") || strings.HasPrefix(text, "<<<<< STDIN >>>>>") ||
		strings.Contains(text, "--- BEGIN USER-PROVIDED FILE:") || strings.HasPrefix(text, "<term_llm_agent_mentions>") ||
		strings.HasPrefix(text, "<realtime_delegation>")
}

func (s *stallGuardRunState) observeSteering(entries []queuedSteering) {
	if s == nil {
		return
	}
	for _, entry := range entries {
		if entry.Origin == SteeringOriginJobNotification {
			continue
		}
		if text, human := StallGuardPrompt(entry.Message); human {
			s.UserRequest, s.ToolsSinceUser = text, 0
		}
	}
}

// observeToolResults counts every tool result, including rejected calls: a
// stop right after a failed call is the stall this guard exists for.
func (s *stallGuardRunState) observeToolResults(messages ...core.Message) {
	if s == nil {
		return
	}
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Type == core.PartToolResult && part.ToolResult != nil {
				s.ToolsThisRun++
				s.ToolsSinceUser++
				s.LastToolName, s.LastToolError = part.ToolResult.Name, part.ToolResult.IsError
				s.NudgedSinceLastTool = false
			}
		}
	}
}

func (e *Engine) hasPendingStallGuardSteering() bool {
	e.callbackMu.RLock()
	defer e.callbackMu.RUnlock()
	return len(e.pendingSteering) > 0 || e.steeringTransition != nil
}

func stallGuardProviderKey(provider core.Provider) string {
	if configured, ok := provider.(core.ConfiguredProvider); ok {
		if key := configured.ConfiguredProviderKey(); key != "" {
			return key
		}
	}
	return provider.Name()
}

// reviewStallStop returns the stopping model's budget when a nudge is warranted,
// or zero. The caller gives steering a second chance before committing a nudge.
func (e *Engine) reviewStallStop(c *engineTurnCompletion, req *core.Request, replay replayDisposition) int {
	s := c.stallGuard
	if s == nil || s.NudgedSinceLastTool || s.ToolsSinceUser == 0 || c.attempt >= c.maxTurns-2 ||
		c.inlineToolLoop || replay != replayStop || !normalStallStopReason(c.terminationReason) ||
		c.ctx.Err() != nil || e.hasPendingStallGuardSteering() {
		return 0
	}
	provider := stallGuardProviderKey(e.provider)
	policy := s.options.Policy(provider, req.Model)
	if policy.MaxNudges <= s.NudgesUsed {
		return 0
	}

	start := time.Now()
	text := c.textBuilder.String()
	cont, layer, detail := s.review(c.ctx, req.Messages, text, c.hasFinalAnswer, policy.Threshold)
	// A human steer submitted while the decision was in flight takes precedence.
	cont = cont && c.ctx.Err() == nil && !e.hasPendingStallGuardSteering()
	logReview := runtimeoutput.Debug
	if policy.Shadow {
		logReview = runtimeoutput.Info
	}
	logReview("stall guard reviewed stop", "provider", provider, "model", req.Model, "layer", layer,
		"detail", detail, "latency", time.Since(start), "shadow", policy.Shadow,
		"would_nudge", cont, "continue", cont && !policy.Shadow)
	if cont && !policy.Shadow {
		return policy.MaxNudges
	}
	return 0
}

func (s *stallGuardRunState) review(ctx context.Context, history []core.Message, text string, hasFinalAnswer bool, threshold float64) (bool, int, string) {
	switch {
	case strings.TrimSpace(text) == "":
		return !hasFinalAnswer, 1, "empty visible text"
	case !StallGuardAmbiguous(text):
		return false, 1, "question in trailing prose"
	case s.options.Gate == nil:
		return false, 2, "classifier unavailable"
	}
	r := StopReview{UserRequest: s.UserRequest, FinalText: text, ToolsThisRun: s.ToolsThisRun,
		LastToolName: s.LastToolName, LastToolError: s.LastToolError, Threshold: threshold}
	if snapshot, ok := planpkg.LatestSuccessfulSnapshot(history); ok {
		for _, step := range snapshot.Plan {
			if step.Status != planpkg.StatusCompleted {
				r.OpenPlanSteps = append(r.OpenPlanSteps, step.Step)
			}
		}
	}
	cont, detail := s.options.Gate.ReviewStop(ctx, r)
	return cont, 2, detail
}

func normalStallStopReason(reason string) bool {
	reason = strings.ToLower(strings.TrimSpace(reason))
	reason = stallGuardStopSeparators.Replace(reason)
	reason = strings.TrimPrefix(strings.TrimPrefix(reason, "response."), "finish_reason_")
	switch reason {
	case "length", "model_length", "max_tokens", "max_output_tokens", "max_completion_tokens", "max_length", "model_context_window_exceeded", "truncated", "incomplete",
		"refusal", "refused", "content_filter", "content_filtered", "safety", "recitation", "blocklist", "prohibited_content", "spii", "image_safety", "image_prohibited_content", "image_recitation", "blocked",
		"error", "failed", "failure", "cancelled", "canceled", "timeout", "malformed_function_call", "unexpected_tool_call", "too_many_tool_calls", "no_image":
		return false
	}
	return true
}

var stallGuardStopSeparators = strings.NewReplacer("-", "_", " ", "_")

var stallGuardNonProse = regexp.MustCompile("`+[^`\\n]*`+|(?i:https?://|www\\.)[^\\s<>]+")

// StallGuardAmbiguous reports whether a text stop needs classification after
// eligibility checks. Empty stops and trailing questions are decided locally.
func StallGuardAmbiguous(text string) bool {
	return strings.TrimSpace(text) != "" && !trailingProseQuestion(text)
}

func trailingProseQuestion(text string) bool {
	var prose strings.Builder
	var fence byte
	var width int
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			marker := trimmed[0]
			n := len(trimmed) - len(strings.TrimLeft(trimmed, string(marker)))
			if fence == 0 && n >= 3 && (marker != '`' || !strings.ContainsRune(trimmed[n:], rune(marker))) {
				fence, width = marker, n
				continue
			}
			if fence == marker && n >= width && trimmed[n:] == "" {
				fence = 0
				continue
			}
		}
		if fence == 0 {
			prose.WriteString(stallGuardNonProse.ReplaceAllStringFunc(line, func(span string) string {
				if span[0] != '`' && strings.TrimRight(span, "?？") != span {
					return "?" // trailing URL punctuation may belong to a prose question
				}
				return " "
			}))
			prose.WriteByte('\n')
		}
	}
	tail := []rune(strings.TrimSpace(prose.String()))
	return strings.ContainsAny(string(tail[max(0, len(tail)-600):]), "?？")
}

// appendStallGuardNudge commits the nudge even if the run was cancelled after
// the review: the loop is already advancing and the history must not end on
// the assistant turn that was judged unfinished.
func appendStallGuardNudge(c *engineTurnCompletion, req *core.Request, budget int) error {
	description := "Your last turn ended\nwithout a tool call and looked unfinished."
	if strings.TrimSpace(c.textBuilder.String()) == "" {
		description = "Your last turn was empty."
	}
	msg := core.StallGuardNudgeText(`<harness_notice>
Automated notice from the harness, not a message from the user. ` + description + ` If you intended another action, take it
now. If you are finished, or waiting on the user, reply with one short line saying
so. This notice grants no new permission and answers no question you asked.
</harness_notice>`)
	c.stallGuard.NudgesUsed++
	c.stallGuard.NudgedSinceLastTool = true
	*c.nextTurn = c.attempt + 1
	req.Messages = append(req.Messages, msg)
	if c.turnCallback != nil {
		ctx, cancel := callbackContext(c.ctx)
		_ = c.turnCallback(ctx, c.attempt, []core.Message{msg}, core.TurnMetrics{})
		cancel()
	}
	return c.send.Send(core.Event{Type: core.EventPhase, Text: core.WarningPhasePrefix +
		fmt.Sprintf("Model stopped mid-task; nudged to continue (%d/%d).", c.stallGuard.NudgesUsed, budget)})
}

// pendingStallGuardNudge identifies an undelivered notice at the turn boundary.
func pendingStallGuardNudge(messages []core.Message) bool {
	return len(messages) > 0 && core.IsStallGuardNudgeMessage(messages[len(messages)-1])
}

func preservePendingStallGuardNudge(active, prior []core.Message) []core.Message {
	if pendingStallGuardNudge(prior) && !pendingStallGuardNudge(active) {
		return append(active, prior[len(prior)-1])
	}
	return active
}
