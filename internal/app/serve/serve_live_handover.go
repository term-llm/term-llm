package serve

import (
	"context"
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func (l *liveSession) requestDelegationAudio(ctx context.Context, sessionID, delegationID string) (voicehandover.Clip, bool) {
	if l == nil {
		return voicehandover.Clip{}, false
	}
	return l.audioHandover.Request(ctx, sessionID, delegationID, func(payload map[string]any) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.ended || l.sessionID != sessionID {
			return false
		}
		l.appendEventLocked(voicehandover.LiveEventRequested, payload)
		return true
	})
}

func (l *liveSession) consumeDelegationAudio(delegationID string) {
	if l != nil {
		l.audioHandover.Consume(delegationID)
	}
}

func (s *serveServer) handleLiveDelegationAudio(w http.ResponseWriter, r *http.Request, liveID, delegationID string) {
	record, ok := s.lookupLiveSession(liveID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		return
	}
	record.audioHandover.HandleLiveUpload(w, r, delegationID, record.touch, writeOpenAIError)
}

// maybeAttachLiveHandover checks whether the actual executing model for this
// delegated run or steer supports native audio input; only when eligible does
// it request the pinned mic audio from the browser and attach it ephemerally.
func (d *serveLiveDelegator) maybeAttachLiveHandover(ctx context.Context, runtime *serveRuntime, sessionID, delegationID, model string, msg core.Message) core.Message {
	if d == nil || d.server == nil || d.live == nil || runtime == nil || strings.TrimSpace(delegationID) == "" {
		return msg
	}
	msg.VoiceInput = &core.VoiceInput{Source: "live"}
	if live.IsSpeechHandover(delegationID) {
		msg.VoiceInput.Reason = "unavailable"
		return msg
	}
	provider := runtimeProviderKey(runtime)
	if !llm.ProviderSupportsNativeAudioInput(ctx, d.server.cfgRef, provider, model, runtime.provider) {
		msg.VoiceInput.Reason = "unsupported"
		return msg
	}
	clip, ok := d.live.requestDelegationAudio(ctx, sessionID, delegationID)
	if !ok {
		msg.VoiceInput.Reason = d.live.audioHandover.FallbackReason(delegationID)
		return msg
	}
	return d.server.attachVoiceClip(linkedLiveContext(ctx, d.live), msg, clip, core.LiveVoiceHandoverInstruction, true)
}
