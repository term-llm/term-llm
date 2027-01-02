package modelswap

import (
	"cmp"
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Answers reports whether msg, a stored reply of the target, holds more than
// reasoning. Until then a rejected attempt can still fall back to a handover.
func Answers(msg core.Message) bool {
	for _, part := range msg.Parts {
		switch part.Type {
		case core.PartText:
			if strings.TrimSpace(part.Text) != "" {
				return true
			}
		case core.PartImage, core.PartFile, core.PartToolCall, core.PartToolActivity:
			return true
		}
	}
	return false
}

// CommitOnAnswer makes CommitAnswer call save, which puts the switch into effect
// with the outcome in its marker. applied is as for Save.
func (s *Switch) CommitOnAnswer(save func(context.Context) (applied bool, err error)) {
	s.save = save
}

// CommitAnswer puts the switch into effect during the turn, once the target's
// answer is stored: from then on the conversation is the target's, and a failure
// ends only the turn. It does nothing for a switch that is not stored or already
// took effect. opened reports that the pending context was stored too. After an
// error the switch is as it was.
func (s *Switch) CommitAnswer(ctx context.Context) (committed, opened bool, err error) {
	if s == nil || s.save == nil || !s.storedAndOpen() {
		return false, false, nil
	}
	before, pending := s.Marker(), s.ContextPending()
	s.Resolve(core.ModelSwapSucceeded, cmp.Or(before.Strategy, "naive"))
	s.setMidTurn(true)
	applied, err := s.save(ctx)
	s.setMidTurn(false)
	if err != nil {
		s.Resolve(before.Status, before.Strategy)
		return false, false, err
	}
	return true, applied && pending, nil
}

func (s *Switch) setMidTurn(midTurn bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.midTurn = midTurn
}

func (s *Switch) storedAndOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stored && s.marker.Status == core.ModelSwapStarted
}
