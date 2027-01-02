package serve

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func (s *serveServer) ensureVoiceHandoverStore() *voicehandover.Store {
	s.voiceHandoverOnce.Do(func() {
		if s.voiceHandover == nil {
			s.voiceHandover = voicehandover.NewStore()
		}
	})
	return s.voiceHandover
}

func (s *serveServer) voiceHandoverCapability() map[string]any {
	return voicehandover.CapabilityPayload(s.cfgRef)
}

func (s *serveServer) handleVoiceHandover(w http.ResponseWriter, r *http.Request) {
	s.ensureVoiceHandoverStore().HandleUpload(w, r, writeOpenAIError)
}

// Match only the final user input; never attach a clip to another message.
func (s *serveServer) attachDictationHandoverMessages(ctx context.Context, rt *serveRuntime,
	provider, model, scope, sessionID string, req responsesCreateRequest, messages []core.Message, save bool,
) []core.Message {
	if (req.VoiceHandoverID == "" && req.DictationFallback == "") || rt == nil {
		return messages
	}
	if strings.TrimSpace(scope) == "" {
		scope = sessionID
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != core.RoleUser {
			continue
		}
		if messages[i].ClientMessageID != "" && messages[i].ClientMessageID != req.ClientMessageID {
			return messages
		}
		out := slices.Clone(messages)
		out[i] = s.dictationInput(ctx, rt, provider, model, dictationSubmission{
			scope: scope, clientMessageID: req.ClientMessageID, purpose: voicehandover.PurposeResponse,
			id: req.VoiceHandoverID, fallback: req.DictationFallback, save: save,
		}, out[i])
		return out
	}
	return messages
}

type dictationSubmission struct {
	scope, clientMessageID, id, fallback, purpose string
	save                                          bool
}

func (s *serveServer) attachDictationHandoverSteer(ctx context.Context, rt *serveRuntime, sessionID, clientMessageID string, req sessionInterruptRequest, msg core.Message) core.Message {
	if (req.VoiceHandoverID == "" && req.DictationFallback == "") || rt == nil {
		return msg
	}
	input := dictationSubmission{
		scope: sessionID, clientMessageID: clientMessageID, purpose: voicehandover.PurposeSteer, save: true,
		id: req.VoiceHandoverID, fallback: req.DictationFallback,
	}
	return s.dictationInput(ctx, rt, runtimeProviderKey(rt), activeExecutingModel(rt), input, msg)
}

func (s *serveServer) dictationInput(ctx context.Context, rt *serveRuntime, provider, model string, input dictationSubmission, msg core.Message) core.Message {
	id, fallback := input.id, input.fallback
	// Clients can report a reason for sending text only, not claim attachment.
	switch fallback {
	case "edited", "multiple", "unavailable", "unsupported":
		msg.VoiceInput = &core.VoiceInput{Source: "dictation", Reason: fallback}
		if id != "" {
			s.ensureVoiceHandoverStore().Discard(id)
		}
		return msg
	}
	if strings.TrimSpace(id) == "" {
		return msg
	}
	store := s.ensureVoiceHandoverStore()
	msg.VoiceInput = &core.VoiceInput{Source: "dictation"}
	if !llm.ProviderSupportsNativeAudioInput(ctx, s.cfgRef, provider, model, rt.selection().Provider) {
		store.Discard(id)
		msg.VoiceInput.Reason = "unsupported"
		return msg
	}
	clip, ok := store.Take(id, input.scope, input.clientMessageID, input.purpose)
	if !ok {
		msg.VoiceInput.Reason = "unavailable"
		return msg
	}
	return s.attachVoiceClip(ctx, msg, clip, core.VoiceHandoverInstruction, input.save)
}

func activeExecutingModel(rt *serveRuntime) string {
	if rt == nil {
		return ""
	}
	return cmp.Or(rt.activeInterruptModel(), strings.TrimSpace(rt.selection().Model))
}
