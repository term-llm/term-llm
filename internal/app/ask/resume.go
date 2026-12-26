package ask

import (
	"context"
	"fmt"
	"io"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
)

func finalizeAskSessionSettings(settings *appserve.SessionSettings, sess *session.Session, selected *appserve.SessionInputSelection, setup *skills.Setup, cfg *config.Config, provider core.Provider, resuming, promptFrozen bool) string {
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	sessionID = appserve.EnsureRequestSessionID(sessionID, resuming)
	settings.SessionID = sessionID
	if !promptFrozen {
		settings.SystemPrompt = appserve.InjectSkillsMetadata(settings.SystemPrompt, setup)
		if selected != nil {
			settings.SystemPrompt = selected.Prompt
		}
	}
	appserve.AlignSettingsToActiveProvider(settings, cfg, provider)
	return sessionID
}

func prepareAskResume(ctx context.Context, opts Options, stderr io.Writer, cfg *config.Config, agent *agents.Agent, store session.Store, settings *appserve.SessionSettings, sess *session.Session) (*session.Session, *appserve.SessionInputTicket, *appserve.SessionInputSelection, bool, bool, error) {
	resuming := opts.Changed.Resume
	if !resuming {
		return nil, nil, nil, false, false, nil
	}
	if store == nil {
		return nil, nil, nil, false, true, fmt.Errorf("session storage is disabled; cannot resume")
	}
	if sess == nil {
		return nil, nil, nil, false, true, fmt.Errorf("no session to resume")
	}
	// Structured attachments imply transient tools even when the raw persisted
	// tool list is empty. Derive these before SetupToolManager; file existence is
	// intentionally not required here because exact grants are restored later.
	deriveAskResumeAutoTools(ctx, store, sess, settings)

	// ask applied its provider overrides to cfg before resuming; build the
	// prompt for that provider/model rather than the agent's preference.
	promptProvider, promptModel := appruntime.ActiveLLMFlags(cfg)
	settings.Search = appruntime.ResumedSessionSearch(settings.Search, sess.Search, opts.Changed.Search, opts.NoSearch)
	if !opts.Changed.MCP {
		settings.MCP = sess.MCP
	}
	if err := appserve.RestoreWorktreeBinding(ctx, store, sess, nil); err != nil {
		fmt.Fprintf(stderr, "warning: failed to restore session directory: %v\n", err)
	}
	if dir := appruntime.EffectiveSessionDirectory(sess); dir != "" {
		if canonical, err := appserve.CanonicalRuntimeDir(dir); err == nil {
			settings.BaseDir = canonical
			settings.ShellWorkingDir = canonical
			settings.PrimaryWorkspace = canonical
		}
	}

	cliFlags := appserve.CLIFlags{
		Provider: opts.Provider, ActiveProvider: promptProvider, ActiveModel: promptModel,
		Tools: opts.Tools, ToolsSet: opts.Changed.Tools,
		SystemMessage: opts.SystemMessage, SystemMessageSet: opts.Changed.System,
		Files: opts.Files, Platform: "console", MemoryPaths: settings.MemoryPaths,
	}
	// Tools are always resolved fresh from CLI or live agent config so revocations
	// apply immediately; agentless sessions without --tools retain persisted tools.
	if opts.Changed.Tools || agent != nil {
		settings.Tools = appserve.ResolveSessionTools(agent, cliFlags)
	} else {
		settings.Tools = sess.Tools
	}

	if _, supported := session.AsSessionInputRefresher(store); !supported {
		prompt, err := appserve.ResolveSessionPrompt(cfg, agent, cliFlags, cfg.Ask.Instructions, settings.BaseDir, settings.Provider, settings.Model)
		if err != nil {
			return nil, nil, nil, false, true, err
		}
		settings.SystemPrompt = prompt
		return sess, nil, nil, false, true, nil
	}

	binding := appserve.InputBinding(sess.Agent, settings.BaseDir)
	forcePrompt := opts.Changed.System
	var (
		ticket *appserve.SessionInputTicket
		err    error
	)
	if forcePrompt {
		ticket, err = appserve.ProcessSessionInputs().AcquireFresh(ctx, store, sess.ID, binding)
	} else {
		ticket, err = appserve.ProcessSessionInputs().Acquire(ctx, store, sess.ID, binding)
	}
	if err != nil {
		return nil, nil, nil, false, true, err
	}
	selected := ticket.Selected()
	promptFrozen := false
	if !forcePrompt {
		if selected != nil && selected.PromptFrozen {
			settings.SystemPrompt = selected.Prompt
			promptFrozen = true
		} else if pinned, hit, durErr := appserve.ResolveOrSeedDurablePrompt(ctx, store, sess.ID, binding); durErr != nil {
			ticket.Fail()
			return nil, ticket, nil, false, true, durErr
		} else if hit {
			settings.SystemPrompt = pinned
			promptFrozen = true
		}
	}
	if !promptFrozen {
		prompt, promptErr := appserve.ResolveSessionPrompt(cfg, agent, cliFlags, cfg.Ask.Instructions, settings.BaseDir, cfg.Ask.Provider, cfg.Ask.Model)
		if promptErr != nil {
			ticket.Fail()
			return nil, ticket, nil, false, true, promptErr
		}
		settings.SystemPrompt = prompt
	}
	return sess, ticket, selected, promptFrozen, true, nil
}

func deriveAskResumeAutoTools(ctx context.Context, store session.Store, sess *session.Session, settings *appserve.SessionSettings) {
	if store == nil || sess == nil || settings == nil {
		return
	}
	rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		return
	}
	history := make([]core.Message, 0, len(rows))
	for i := range rows {
		history = append(history, rows[i].ToLLMMessage())
	}
	settings.AutoTools = AddAutoTools(settings.AutoTools, history)
}

func askContextEstimate(cfg *config.Config, sess *session.Session) run.ContextEstimate {
	if sess == nil {
		return run.ContextEstimate{}
	}
	key := sess.ProviderKey
	if key == "" { // Legacy Ask rows stored only the display name.
		key = appruntime.ResolveSessionProviderKey(cfg, sess)
	}
	return run.ContextEstimate{TotalTokens: sess.LastTotalTokens, MessageCount: sess.LastMessageCount, Window: sess.LastContextWindow, Provider: key, Model: sess.Model}
}
