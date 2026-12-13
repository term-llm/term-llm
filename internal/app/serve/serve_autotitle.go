package serve

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/sessiontitle"
)

// scheduleAutoTitle starts a best-effort title request after a successful,
// persisted serve run. It never delays or changes the response run itself.
func (s *serveServer) scheduleAutoTitle(sessionID, providerKey string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || s == nil || s.store == nil || s.cfgRef == nil || !s.cfgRef.Serve.AutoTitle {
		return
	}

	s.autoTitles.Schedule(sessionID, func(ctx context.Context) {
		s.runAutoTitle(ctx, sessionID, providerKey)
	})
}

func (s *serveServer) runAutoTitle(ctx context.Context, sessionID, providerKey string) {
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || !serveSessionNeedsAutoTitle(sess) {
		return
	}
	messages, err := appruntime.LoadTitleMessages(ctx, s.store, sessionID)
	if err != nil || len(messages) == 0 {
		return
	}
	basisSeq := messages[len(messages)-1].Sequence

	release := s.autoTitles.Acquire(ctx, sessionID, basisSeq, "")
	if release == nil {
		return
	}
	defer release()

	provider, err := s.autoTitleProvider(sess, providerKey)
	if err != nil || provider == nil {
		return
	}
	candidate, err := sessiontitle.Generate(ctx, provider, sess, messages)
	if err != nil {
		if !errors.Is(err, sessiontitle.ErrRejected) {
			log.Printf("[serve] automatic title generation failed for %s: %v", sessionID, err)
		}
		// Persist the skip as a cross-restart damper. Updated conversations may
		// retry, while the in-memory attempt cap prevents per-turn amplification.
		_ = s.store.MarkTitleSkipped(ctx, sessionID, time.Now().UTC())
		return
	}

	latest, err := s.store.Get(ctx, sessionID)
	if err != nil || !serveSessionNeedsAutoTitle(latest) {
		return
	}
	generatedAt := time.Now().UTC()
	if err := session.UpdateGeneratedTitle(ctx, s.store, latest, candidate.ShortTitle, candidate.LongTitle, generatedAt, basisSeq); err != nil {
		log.Printf("[serve] automatic title save failed for %s: %v", sessionID, err)
		return
	}

	latest.GeneratedShortTitle = candidate.ShortTitle
	latest.GeneratedLongTitle = candidate.LongTitle
	latest.TitleGeneratedAt = generatedAt
	latest.TitleBasisMsgSeq = basisSeq
	if latest.TitleSource != session.TitleSourceUser && strings.TrimSpace(latest.Name) == "" {
		latest.TitleSource = session.TitleSourceGenerated
	}
	s.publishGeneratedTitle(sessionID, latest)
}

func (s *serveServer) publishGeneratedTitle(sessionID string, latest *session.Session) {
	if s.sessionMgr != nil {
		if runtime, ok := s.sessionMgr.Get(sessionID); ok {
			trySyncRuntimeSessionMetadata(runtime, latest)
		}
	}
	s.publishEvent(serveEventInput{Type: serveEventSessionMetadataChanged, SessionID: sessionID, Reason: "generated_title"})
}

func serveSessionNeedsAutoTitle(sess *session.Session) bool {
	return sess != nil &&
		strings.TrimSpace(sess.Name) == "" &&
		strings.TrimSpace(sess.GeneratedShortTitle) == "" &&
		strings.TrimSpace(sess.GeneratedLongTitle) == ""
}

func (s *serveServer) autoTitleProvider(sess *session.Session, providerKey string) (core.Provider, error) {
	policy, err := s.sessionModelPolicy(sess)
	if err != nil {
		log.Printf("[serve] auto-title policy unavailable for %s: %v", sess.ID, err)
		return nil, err
	}
	if !policy.Restricted() {
		return s.newAutoTitleProvider(providerKey)
	}
	return appruntime.AuxProviderForPolicy(s.cfgRef, policy, appruntime.ModelSelection{Provider: appruntime.ResolveSessionProviderKey(s.cfgRef, sess), Model: sess.Model}, providerKey, s.cfgRef.DefaultProvider)
}

func (s *serveServer) newAutoTitleProvider(providerKey string) (core.Provider, error) {
	providerKey = strings.TrimSpace(providerKey)
	if s.autoTitleProviderFactory != nil {
		return s.autoTitleProviderFactory(providerKey)
	}
	return s.fastProvider(providerKey)
}

// fastProvider resolves the cheap model behind term-llm's small background turns —
// automatic titles and the live session assistant. The named provider wins, and the
// configured default is the fallback, so a session pinned to a provider that cannot
// serve a cheap turn still gets an answer instead of failing.
func (s *serveServer) fastProvider(providerKey string) (core.Provider, error) {
	providerKey = strings.TrimSpace(providerKey)
	if s.cfgRef == nil {
		return nil, nil
	}
	if providerKey == "" {
		providerKey = strings.TrimSpace(s.cfgRef.DefaultProvider)
	}
	provider, firstErr := llm.NewFastProvider(s.cfgRef, providerKey)
	if provider != nil {
		return provider, nil
	}
	fallback := strings.TrimSpace(s.cfgRef.DefaultProvider)
	if fallback == "" || fallback == providerKey {
		return nil, firstErr
	}
	provider, fallbackErr := llm.NewFastProvider(s.cfgRef, fallback)
	if provider != nil {
		return provider, nil
	}
	if firstErr != nil && fallbackErr != nil {
		return nil, fmt.Errorf("fast providers %q and %q unavailable: %v; %v", providerKey, fallback, firstErr, fallbackErr)
	}
	if fallbackErr != nil {
		return nil, fallbackErr
	}
	return nil, firstErr
}

func (s *serveServer) stopAutoTitles() {
	if s == nil {
		return
	}
	s.autoTitles.Stop()
}

func (s *serveServer) sessionModelPolicy(sess *session.Session) (modelpolicy.Policy, error) {
	if sess == nil {
		return modelpolicy.Policy{}, fmt.Errorf("session is unavailable")
	}
	if strings.TrimSpace(sess.Agent) == "" {
		return sess.ModelPolicy, nil
	}
	if s.cfgRef == nil {
		return modelpolicy.Policy{}, fmt.Errorf("load session agent %q: configuration is unavailable", sess.Agent)
	}
	agent, err := appruntime.LoadPersistedAgent(sess.Agent, s.cfgRef)
	if err != nil {
		return modelpolicy.Policy{}, fmt.Errorf("load session agent %q for model policy: %w", sess.Agent, err)
	}
	return appruntime.ModelPolicyForSession(sess, agent), nil
}
