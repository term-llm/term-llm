package live

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// ChatGPT can finish a user turn without ever asking for delegation. An
// explicitly configured, standalone command hands the preceding unsent turn
// to the same router. Never infer intent from part of a sentence or a delta.
// The controller mutex protects this state, including against typed input.
type speechHandover struct {
	phrase         string
	pending        string
	expires        time.Time
	serial         uint64
	nativeInFlight bool
	nativeText     string
	handedText     string
	suppressNative bool
}

func (h *speechHandover) reset() {
	*h = speechHandover{phrase: h.phrase, serial: h.serial}
}

func handoverWords(s string) string {
	trimmed := strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	return strings.Join(strings.Fields(trimmed), " ")
}

func newSpeechHandover(session Session) *speechHandover {
	if s, ok := session.(*chatGPTSession); ok {
		if phrase := handoverWords(s.handoverPhrase); phrase != "" {
			return &speechHandover{phrase: phrase}
		}
	}
	return nil
}

const handoverIDPrefix = "host-handover-"

// IsSpeechHandover reports a host-generated delegation. Its mic segment
// contains the command, not the request, and it has no provider item ID.
func IsSpeechHandover(id string) bool { return strings.HasPrefix(id, handoverIDPrefix) }

func (c *Controller) finishSpeech(ctx context.Context, event Event) {
	role := event.Role
	if role != RoleAssistant {
		role = RoleUser
	}
	text := strings.TrimSpace(event.Text)
	if text == "" {
		text = c.partial(role)
	}
	var request Event
	c.mu.Lock()
	c.recordTurnLocked(role, text)
	if c.handover != nil && event.Role == RoleUser && text != "" {
		request = c.handover.finish(text)
	}
	c.mu.Unlock()
	c.observe(Update{Kind: UpdateTranscript, Role: role, Text: text, Final: true})
	if request.Text != "" {
		c.handleDelegationCreated(ctx, request)
	}
}

func (h *speechHandover) finish(text string) Event {
	words := handoverWords(text)
	native := h.nativeInFlight || (h.nativeText != "" && strings.EqualFold(h.nativeText, words))
	h.nativeInFlight = false
	h.nativeText = ""
	if !strings.EqualFold(words, h.phrase) {
		h.suppressNative = false
		if strings.EqualFold(words, h.handedText) {
			h.handedText = ""
		}
		if !native {
			h.pending = text
			h.expires = time.Now().Add(2 * time.Minute)
		}
		return Event{}
	}
	// A native event can arrive on either side of turn.done. A second command
	// with no new request must not cause a second execution either.
	h.suppressNative = true
	pending := h.pending
	h.pending = ""
	if native || pending == "" || time.Now().After(h.expires) {
		return Event{}
	}
	h.handedText = handoverWords(pending)
	h.serial++
	return Event{Kind: EventDelegationCreated, DelegationID: fmt.Sprintf("%s%d", handoverIDPrefix, h.serial), Text: pending}
}

// claimDelegation reserves even suppressed provider IDs against replay.
func (c *Controller) claimDelegation(event Event) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := event.DelegationID
	if id != "" {
		if _, duplicate := c.delegationIDs[id]; duplicate {
			return false
		}
		if c.delegationIDs == nil {
			c.delegationIDs = make(map[string]struct{})
		}
		c.delegationIDs[id] = struct{}{}
	}
	if h := c.handover; h != nil && event.RawType == "delegation.created" {
		return h.acceptNative(event.Text, c.userPartial)
	}
	return true
}

// ChatGPT supplies no turn ID linking a delegation to a transcript. Keep
// one consumed request across the next partial so a late copy of the command
// or request cannot run again. A new, distinct request still goes through.
func (h *speechHandover) acceptNative(text, partial string) bool {
	words := handoverWords(text)
	current := handoverWords(partial)
	if h.suppressNative && (current == "" || strings.EqualFold(current, h.phrase)) {
		return false
	}
	if h.handedText != "" && strings.EqualFold(words, h.handedText) && !strings.EqualFold(words, current) {
		return false
	}
	// A delegation containing the command itself isn't a task. Wait for the
	// authoritative user final to retrieve the original words.
	if strings.EqualFold(words, h.phrase) {
		return false
	}
	h.pending = ""
	h.nativeInFlight = strings.TrimSpace(partial) != ""
	h.nativeText = words
	h.handedText = ""
	return true
}
