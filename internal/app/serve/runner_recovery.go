package serve

import (
	"errors"

	"github.com/term-llm/term-llm/internal/agents"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	scratchwire "github.com/term-llm/term-llm/internal/scratch/wire"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tools"
)

func applyChildParentModel(req *runpkg.Request, state ParentModelState) {
	req.ParentModel = runpkg.ParentModel{Provider: state.Provider, Model: state.Model}
	if req.ChildKind == runpkg.ChildRunCommitRecovery && state.Provider != "" {
		// A registry preference may give developer a model of its own. Recovery
		// uses the parent's identity, still subject to inherited model policy.
		req.Provider = state.Provider + ":" + state.Model
	}
}

func runnerInputSelection(req runpkg.Request, defaults *SessionInputSelection) *SessionInputSelection {
	if req.ChildKind == runpkg.ChildRunCommitRecovery {
		// Do not discover AGENTS.md, expand templates/includes, or load memory.
		// The host's recovery policy supplies the entire system prompt.
		return &SessionInputSelection{}
	}
	if req.Engine != nil {
		return &SessionInputSelection{BasePrompt: req.SystemMessage, Prompt: req.SystemMessage, Tools: req.Tools}
	}
	return defaults
}

func runnerChildPlatformMessages(agent *agents.Agent, kind runpkg.ChildRunKind) agents.PlatformMessagesConfig {
	if agent == nil || kind == runpkg.ChildRunCommitRecovery {
		return agents.PlatformMessagesConfig{}
	}
	return agent.PlatformMessages
}

func newChildAwareProvider(cfg *config.Config, name, model string, kind runpkg.ChildRunKind) (core.Provider, error) {
	if pc, ok := cfg.Providers[name]; ok && kind == runpkg.ChildRunCommitRecovery && config.InferProviderType(name, pc.Type) == config.ProviderTypeClaudeBin {
		// This is an isolated config clone, not the live parent's provider or config.
		pc.EnableHooks = false
		cfg.Providers[name] = pc
	}
	return llm.NewProviderByName(cfg, name, model)
}

func prepareChildAwareEngine(req runpkg.Request, cfg *config.Config, settings SessionSettings, provider core.Provider, selectedProvider, model string, approval runapproval.ResolvedMode, opts runapproval.RuntimeOptions, wireSpawn func(*config.Config, *tools.ToolManager, bool) error, setup *skills.Setup) (*engine.Engine, *tools.ToolManager, error) {
	if req.ChildKind != runpkg.ChildRunCommitRecovery {
		return newServeEngineWithToolsMode(cfg, settings, provider, cfg.DefaultProvider, model, approval, opts, wireSpawn, setup)
	}
	caps := provider.Capabilities()
	// Claude's ephemeral bridge is isolated: built-ins, other MCP servers,
	// user/project settings and repository instructions are disabled at launch.
	claude := config.InferProviderType(selectedProvider, cfg.Providers[selectedProvider].Type) == config.ProviderTypeClaudeBin
	if !caps.ToolCalls || (!claude && (caps.InlineToolLoop || caps.ManagesOwnContext)) {
		return nil, nil, errors.New("push recovery cannot safely isolate tools for the parent provider")
	}
	// Start with an empty registry, not the usual default search/web tools,
	// implicit vision tools, or any agent-configured tool manager.
	return engine.NewEngine(provider, engine.NewToolRegistry()), nil, nil
}

func wireRunnerSessionHooks(cfg *config.Config, store session.Store, req runpkg.Request, provider core.Provider, eng *engine.Engine, toolMgr *tools.ToolManager) {
	eng.SetCodeModeCellIDReserver(session.CodeCellIDReserver(store))
	eng.SetSessionRecords(session.EngineRecords(store))
	scratchwire.BindRuntime(cfg, store, req.SessionID, req.Persist && !req.DeferSession, provider, eng, toolMgr)
}

func applyRecoveryRequestPolicy(dst *core.Request, req runpkg.Request) {
	if req.ChildKind != runpkg.ChildRunCommitRecovery {
		return
	}
	dst.Ephemeral = true // Do not inherit provider-side programmatic/multi-agent execution settings.
	dst.Search, dst.ForceExternalSearch, dst.DisableExternalWebFetch = false, false, true
	dst.ParallelToolCalls = false
	dst.AllowedToolsPresent = true
	if req.HostOutputTool != nil {
		dst.AllowedTools = []string{req.HostOutputTool.Name}
	}
}

func completeChildRun(agent *agents.Agent, result runpkg.Result, streamedOutput, baseDir string, request runpkg.ChildRunRequest) (string, error) {
	if request.Kind == runpkg.ChildRunCommitRecovery {
		// Never accept lookalike JSON sent as model prose.
		output, _ := capturedChildOutput(agent, result)
		return output, nil
	}
	return completeChildAgent(agent, result, streamedOutput, baseDir, request.SkipOnComplete)
}

func capturedChildOutput(agent *agents.Agent, result runpkg.Result) (string, bool) {
	if agent == nil || !agent.OutputTool.IsConfigured() || result.Engine == nil {
		return "", false
	}
	registered, _ := result.Engine.Tools().Get(agent.OutputTool.Name)
	if output, ok := registered.(*tools.SetOutputTool); ok && output.Captured() {
		return output.Value(), true
	}
	return "", false
}
