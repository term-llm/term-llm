package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

const maxTurnsExceededErrorText = "agentic loop exceeded max turns"

// MaxTurnsExceededError reports that the agentic loop exhausted its configured
// turn budget before reaching a natural completion.
type MaxTurnsExceededError struct {
	MaxTurns int
}

func (e *MaxTurnsExceededError) Error() string {
	if e != nil && e.MaxTurns > 0 {
		return fmt.Sprintf("%s (%d)", maxTurnsExceededErrorText, e.MaxTurns)
	}
	return maxTurnsExceededErrorText
}

// IsMaxTurnsExceeded reports whether err indicates agentic-loop turn exhaustion.
// It preserves compatibility with older string-only errors while preferring the
// typed error for new call sites.
func IsMaxTurnsExceeded(err error) bool {
	if err == nil {
		return false
	}
	var maxTurnsErr *MaxTurnsExceededError
	if errors.As(err, &maxTurnsErr) {
		return true
	}
	return strings.Contains(err.Error(), maxTurnsExceededErrorText)
}

// MaxTurnsExceededWarning returns the user-facing warning emitted before the
// stream terminates with MaxTurnsExceededError.
func MaxTurnsExceededWarning(maxTurns int) string {
	if maxTurns > 0 {
		turns := "turns"
		if maxTurns == 1 {
			turns = "turn"
		}
		return core.WarningPhasePrefix + fmt.Sprintf("agent is out of turns after %d %s. Send a follow-up with updated instructions or increase max_turns.", maxTurns, turns)
	}
	return core.WarningPhasePrefix + "agent is out of turns. Send a follow-up with updated instructions or increase max_turns."
}

func turnsExhausted(send corestream.Sender, maxTurns int) error {
	if err := send.Send(core.Event{Type: core.EventPhase, Text: MaxTurnsExceededWarning(maxTurns)}); err != nil {
		return err
	}
	return &MaxTurnsExceededError{MaxTurns: maxTurns}
}

// Replayed tool work consumes the same turn as a normally dispatched batch.
func (f finishStatus) settleReplay(send corestream.Sender, sendDone func() error, nextTurn, maxTurns int) (bool, error) {
	if f == finishAccepted {
		return true, sendDone()
	}
	if f == finishRejected && nextTurn >= maxTurns {
		return true, turnsExhausted(send, maxTurns)
	}
	return false, nil
}

// rejectedFinishFollowup prompts an inline-loop provider after its finishing
// call was rejected. Those CLIs resume their own session and receive only new
// user content; without a prompt the follow-up turn would replay this turn's
// assistant and tool traffic as text.
func rejectedFinishFollowup(messages []core.Message, inlineToolLoop bool, finish finishStatus) []core.Message {
	if !inlineToolLoop || finish != finishRejected {
		return messages
	}
	return append(messages, core.UserText(rejectedFinishContinuationPrompt))
}
