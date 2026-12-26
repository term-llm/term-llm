package ask

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/runtime"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	transcriptstore "github.com/term-llm/term-llm/internal/session/transcript"
)

// initializeAskPersistence stores the turn's opening rows before the provider is
// called; a turn whose input is not stored must not run.
func initializeAskPersistence(ctx context.Context, cfg *config.Config, store session.Store, sess *session.Session, instructions string, persistPrompt, resuming bool, messages []core.Message, conversationStartedAt time.Time, userMessage core.Message, question string) (*AssistantPersistence, error) {
	if store == nil || sess == nil {
		return nil, nil
	}
	reasoningCfg := config.DefaultReasoningConfig()
	if cfg != nil {
		reasoningCfg = cfg.ResolveReasoning("ask")
	}
	var opening []*session.Message
	if instructions != "" && persistPrompt {
		opening = append(opening, &session.Message{SessionID: sess.ID, Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: instructions}}, TextContent: instructions, CreatedAt: time.Now(), Sequence: -1})
	}
	if start, ok := llm.ConversationStartFrom(messages); ok && !resuming {
		persisted := session.NewMessage(sess.ID, start, -1)
		persisted.CreatedAt = conversationStartedAt
		opening = append(opening, persisted)
	}
	opening = append(opening, session.NewMessage(sess.ID, userMessage, -1))
	if err := transcriptstore.AppendTurnInput(ctx, store, sess.ID, opening...); err != nil {
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = store.UpdateStatus(statusCtx, sess.ID, session.StatusError)
		return nil, err
	}
	sess.UserTurns++
	if sess.Summary == "" {
		sess.Summary = session.TruncateSummary(askInputSummary(question, userMessage))
		_ = store.Update(ctx, sess)
	}
	if resuming {
		// A failed startup must not redirect a later bare --resume.
		_ = store.SetCurrent(ctx, sess.ID)
		if err := store.UpdateStatus(ctx, sess.ID, session.StatusActive); err == nil {
			sess.Status = session.StatusActive
		}
	}
	return &AssistantPersistence{store: store, sess: sess, reasoningCfg: reasoningCfg}, nil
}

func newAskResponseCompletedCallback(persistence *AssistantPersistence, turnStart *time.Time) engine.ResponseCompletedCallback {
	if persistence == nil {
		return nil
	}
	return func(ctx context.Context, _ int, message core.Message, _ core.TurnMetrics) error {
		return persistence.persist(ctx, message, time.Since(*turnStart).Milliseconds(), true)
	}
}

func newAskTurnCompletedCallback(persistence *AssistantPersistence, store session.Store, sess **session.Session, engine *engine.Engine, turnStart *time.Time, keepReportedWindow bool) engine.TurnCompletedCallback {
	if persistence == nil {
		return nil
	}
	return func(ctx context.Context, _ int, messages []core.Message, metrics core.TurnMetrics) error {
		appendStart := 0
		if len(messages) > 0 && messages[0].Role == core.RoleAssistant {
			persistence.mu.Lock()
			finalizeText := !persistence.pendingTextSet
			persistence.mu.Unlock()
			if finalizeText {
				if err := persistence.persist(ctx, messages[0], time.Since(*turnStart).Milliseconds(), true); err != nil {
					return err
				}
			}
			appendStart = 1
		}
		current := *sess
		for _, message := range messages[appendStart:] {
			stored := session.NewMessageWithReasoningPolicy(current.ID, message, -1, persistence.reasoningCfg)
			if message.Role == core.RoleAssistant {
				stored.DurationMs = time.Since(*turnStart).Milliseconds()
			}
			_ = store.AddMessage(ctx, current.ID, stored)
		}
		persistence.reset()
		runtime.RecordStoreTurnUsage(ctx, store, current.ID, current.Model, session.ModelUsageMain, metrics.Usage(), metrics.ToolCalls)
		if total, count, window := engine.ContextEstimateSnapshot(); total > 0 {
			if !keepReportedWindow {
				window = 0
			}
			_ = session.PersistContextEstimate(ctx, store, current, total, count, window)
		}
		return nil
	}
}

func newAskSyntheticUserCallback(store session.Store, sess **session.Session, turnStart *time.Time) func(context.Context, core.Message) error {
	if store == nil || sess == nil || *sess == nil {
		return nil
	}
	return func(ctx context.Context, message core.Message) error {
		*turnStart = time.Now()
		current := *sess
		return store.AddMessage(ctx, current.ID, session.NewMessage(current.ID, message, -1))
	}
}

func newAskAssistantSnapshotCallback(persistence *AssistantPersistence, turnStart *time.Time) engine.AssistantSnapshotCallback {
	if persistence == nil {
		return nil
	}
	return func(ctx context.Context, _ int, message core.Message) error {
		return persistence.persist(ctx, message, time.Since(*turnStart).Milliseconds(), false)
	}
}

func newAskCompactionCallback(persistence *AssistantPersistence, store session.Store, sess **session.Session, hooks CompactionHooks) engine.CompactionCallback {
	return func(ctx context.Context, result *engine.CompactionResult) error {
		if hooks.Record != nil {
			hooks.Record(result)
		}
		if *sess == nil {
			return nil
		}
		if persistence != nil {
			persistence.mu.Lock()
			ctx, _ = session.WithPendingAssistant(ctx, store, (*sess).ID, persistence.pendingAssistantID)
			persistence.mu.Unlock()
		}
		compactCtx := ctx
		var nextPrompt string
		hasPromptWindow := session.SupportsPromptWindow(store)
		if hasPromptWindow {
			if hooks.CurrentPrompt != nil {
				nextPrompt = *hooks.CurrentPrompt
			}
			if hooks.RenderPrompt != nil {
				if rendered, err := hooks.RenderPrompt(ctx); err != nil {
					if hooks.Stderr != nil {
						fmt.Fprintf(hooks.Stderr, "warning: compaction prompt re-render failed; retaining previous prompt: %v\n", err)
					}
				} else {
					nextPrompt = rendered
				}
			}
			compactCtx = session.WithCompactionPromptWindow(ctx, store, nextPrompt, session.NormalizePromptWindowBinding(hooks.Binding.Agent, hooks.Binding.Dir))
		}
		_, _, refreshed, err := session.ApplyCompaction(compactCtx, store, *sess, nil, result)
		if err != nil {
			return err
		}
		if refreshed != nil {
			*sess = refreshed
		}
		if hasPromptWindow {
			if result != nil {
				result.SetSystemPrompt(nextPrompt)
			}
			appserve.ProcessSessionInputs().UpdatePrompt(store, (*sess).ID, hooks.Binding, nextPrompt)
			if hooks.CurrentPrompt != nil {
				*hooks.CurrentPrompt = nextPrompt
			}
		}
		if result != nil && !result.Usage.BillableCountersZero() {
			current := *sess
			runtime.RecordStoreHelperUsage(ctx, store, current.ID, result.Model, session.ModelUsageCompaction, result.Usage)
		}
		return nil
	}
}

func PrepareAskPersistenceCallbacks(ctx context.Context, cfg *config.Config, store session.Store, sess **session.Session, engine *engine.Engine, turnStart *time.Time, instructions string, persistPrompt, resuming, keepReportedWindow bool, messages []core.Message, conversationStartedAt time.Time, userMessage core.Message, question string, compactionHooks CompactionHooks) (PersistenceCallbacks, error) {
	persistence, err := initializeAskPersistence(ctx, cfg, store, *sess, instructions, persistPrompt, resuming, messages, conversationStartedAt, userMessage, question)
	if err != nil {
		return PersistenceCallbacks{}, err
	}
	return PersistenceCallbacks{
		Persistence:       persistence,
		ResponseCompleted: newAskResponseCompletedCallback(persistence, turnStart),
		TurnCompleted:     newAskTurnCompletedCallback(persistence, store, sess, engine, turnStart, keepReportedWindow),
		SyntheticUser:     newAskSyntheticUserCallback(store, sess, turnStart),
		AssistantSnapshot: newAskAssistantSnapshotCallback(persistence, turnStart),
		Compaction:        newAskCompactionCallback(persistence, store, sess, compactionHooks),
	}, nil
}

type AssistantPersistence struct {
	store session.Store
	// Compaction may refresh the session object, but preserves its durable ID.
	// Callbacks that update mutable session metadata follow the separate **Session.
	sess         *session.Session
	reasoningCfg config.ReasoningConfig

	mu                 sync.Mutex
	pendingAssistantID int64
	pendingTextSet     bool
	lastAssistant      core.Message
	lastAssistantSet   bool
}

func (p *AssistantPersistence) persist(ctx context.Context, assistantMsg core.Message, durationMs int64, finalizeText bool) error {
	if p == nil || p.store == nil || p.sess == nil {
		return nil
	}
	sessionMsg := session.NewMessageWithReasoningPolicy(p.sess.ID, assistantMsg, -1, p.reasoningCfg)
	sessionMsg.DurationMs = durationMs

	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAssistant = assistantMsg
	p.lastAssistantSet = true
	if p.pendingAssistantID != 0 {
		sessionMsg.ID = p.pendingAssistantID
		err := session.UpdateStreamingMessage(ctx, p.store, p.sess.ID, sessionMsg, finalizeText)
		if err == nil {
			if finalizeText {
				p.pendingTextSet = true
			}
			return nil
		}
		if !errors.Is(err, session.ErrNotFound) {
			return err
		}
		p.pendingAssistantID = 0
		p.pendingTextSet = false
		sessionMsg.ID = 0
	}

	if err := p.store.AddMessage(ctx, p.sess.ID, sessionMsg); err != nil {
		return err
	}
	p.pendingAssistantID = sessionMsg.ID
	p.pendingTextSet = finalizeText
	return nil
}

func (p *AssistantPersistence) persistCollectedText(ctx context.Context, text string, durationMs int64) error {
	if p == nil || text == "" {
		return nil
	}
	return p.persist(ctx, core.AssistantText(text), durationMs, true)
}

func (p *AssistantPersistence) PersistInterrupted(ctx context.Context, collectedText string, durationMs int64) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	hasPendingSnapshot := p.pendingAssistantID != 0 && p.lastAssistantSet
	assistantMsg := p.lastAssistant
	p.mu.Unlock()
	if hasPendingSnapshot {
		return p.persist(ctx, assistantMsg, durationMs, true)
	}
	return p.persistCollectedText(ctx, collectedText, durationMs)
}

func (p *AssistantPersistence) reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.pendingAssistantID = 0
	p.pendingTextSet = false
	p.lastAssistant = core.Message{}
	p.lastAssistantSet = false
	p.mu.Unlock()
}

type engineCompactionResult = engine.CompactionResult

// CompactionHooks lets the command layer observe compaction results without
// the ask package depending on command internals.
type CompactionHooks struct {
	// Record receives every compaction result (for stats aggregation).
	Record        func(*engine.CompactionResult)
	RenderPrompt  func(context.Context) (string, error)
	CurrentPrompt *string
	Binding       appserve.SessionInputBinding
	Stderr        io.Writer
}

type PersistenceCallbacks struct {
	Persistence       *AssistantPersistence
	ResponseCompleted engine.ResponseCompletedCallback
	TurnCompleted     engine.TurnCompletedCallback
	SyntheticUser     func(context.Context, core.Message) error
	AssistantSnapshot engine.AssistantSnapshotCallback
	Compaction        engine.CompactionCallback
}
