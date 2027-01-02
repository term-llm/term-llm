package serve

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	bootstrap "github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	mcpstart "github.com/term-llm/term-llm/internal/app/runtime/mcpstart"
	"github.com/term-llm/term-llm/internal/app/runtime/progressive"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/restart"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session"
	transcriptstore "github.com/term-llm/term-llm/internal/session/transcript"
	"github.com/term-llm/term-llm/internal/tools"
)

type cmdRunner struct {
	baseCfg  *config.Config
	defaults cmdRunnerOptions
}

func newCmdRunner(cfg *config.Config, opts cmdRunnerOptions) runpkg.Runner {
	if opts.ErrWriter == nil {
		opts.ErrWriter = io.Discard
	}
	return &cmdRunner{baseCfg: cfg, defaults: opts}
}

type cmdRunEnvironment struct {
	cfg           *config.Config
	req           runpkg.Request
	runtime       *serveRuntime
	engine        *engine.Engine
	provider      core.Provider
	modelName     string
	settings      SessionSettings
	store         session.Store
	closeStore    func()
	sess          *session.Session
	llmReq        core.Request
	inputMessages []core.Message
	runCtx        context.Context
	agentOwner    *appruntime.AgentHostOwner
}

func (env *cmdRunEnvironment) Close() {
	if env == nil {
		return
	}
	if env.runtime != nil && env.req.Platform == runpkg.PlatformJob && env.runCtx != nil && env.runCtx.Err() != nil {
		env.runtime.CloseAfterRun(env.runCtx)
		if env.closeStore != nil {
			env.closeStore()
		}
		return
	}
	if env.runtime != nil && !env.req.IsSubagent {
		if env.agentOwner != nil {
			env.agentOwner.Adopt(env.runtime, env.closeStore)
		} else {
			// One-shot callers have no host owner to shut down adopted children.
			env.runtime.CloseAfterRun(env.runCtx)
			if env.closeStore != nil {
				env.closeStore()
			}
		}
		return
	}
	if env.runtime != nil {
		env.runtime.CloseAfterRun(env.runCtx)
	}
	if env.closeStore != nil {
		env.closeStore()
	}
}

func (r *cmdRunner) Run(ctx context.Context, req runpkg.Request, sink runpkg.EventSink) (runpkg.Result, error) {
	if req.SwarmModel != "" && (req.Platform != runpkg.PlatformChat || req.IsSubagent || req.Progressive != nil || req.Continuation != nil || req.Persistent != nil) {
		return runpkg.Result{}, fmt.Errorf("/swarm requires a new root chat turn")
	}
	if req.Persistent != nil && (req.IsSubagent || req.Progressive != nil || req.Continuation != nil || (req.Platform != runpkg.PlatformConsole && req.Platform != runpkg.PlatformChat)) {
		return runpkg.Result{}, fmt.Errorf("persistent reasoning requires a new root ask or chat turn")
	}
	if req.IsSubagent {
		// Child sessions own their transcripts, not the invoking web response's
		// fence, durability ledger, message identity, or turn boundaries.
		ctx = withoutResponseRunOwnership(ctx)
	}
	ctx, release, reloadErr := restart.Default.Activity(ctx)
	if reloadErr != nil {
		if req.IsSubagent {
			return runpkg.Result{}, &tools.AgentRunAdmissionError{Err: reloadErr}
		}
		return runpkg.Result{}, reloadErr
	}
	defer release()
	env, err := r.prepare(ctx, req, sink)
	if err != nil {
		if req.IsSubagent {
			return runpkg.Result{}, &tools.AgentRunAdmissionError{Err: err}
		}
		return runpkg.Result{}, err
	}
	defer env.Close()
	if env.req.OnEngineReady != nil {
		env.req.OnEngineReady(env.engine)
	}
	if env.req.OnEngineDone != nil {
		defer env.req.OnEngineDone(env.engine)
	}

	collector := &runnerEventCollector{sink: sink}
	if hosted, ok := sink.(interface{ ChildRunSession() childRunSession }); ok {
		if child := hosted.ChildRunSession(); child != nil {
			// A hosted child drives its own turns through the same lifecycle
			// driver, on the runtime borrowed from this environment.
			return child.Execute(ctx, env, sink)
		}
	}
	if env.req.Progressive != nil {
		// Progressive runs are job-owned (jobs-v2), never delegated children:
		// no spawn path sets Progressive together with IsSubagent. Keep the
		// branch explicit so a future caller cannot silently bypass the child
		// barrier.
		if env.req.IsSubagent {
			runtimeoutput.Logf("[agents] delegated child %s requested a progressive run; the subagent barrier is not applied", env.req.SessionID)
		}
		return r.runProgressive(ctx, env.runtime, env.engine, env.llmReq, env.inputMessages, env.req, env.sess, env.store, env.provider, collector)
	}
	// A delegated child's run also owns the lifecycle turns that deliver its
	// finished children's results. Every other run is a single turn.
	return env.runChildLifecycleTurns(ctx, sink, env.directTurn)
}

// directTurn executes one turn on the runner's own runtime. It is the CLI-side
// half of the shared single-turn operation used by both delegated paths.
func (env *cmdRunEnvironment) directTurn(ctx context.Context, own bool, messages []core.Message, req core.Request, onEvent func(core.Event) error) (serveRunResult, error) {
	// History replacement belongs to the child's own turn only: a lifecycle turn
	// appended to the retained history must never wipe it.
	replaceHistory := own && env.req.ReplaceHistory
	return env.runtime.RunWithEvents(ctx, env.childTurnsStateful(), replaceHistory, messages, req, onEvent)
}

// childTurnsStateful reports whether a run's turns retain runtime state.
// Lifecycle turns reuse the child's runtime and its history, so a delegated
// child is always stateful; a resumed child already was.
func (env *cmdRunEnvironment) childTurnsStateful() bool {
	return env.req.IsSubagent || env.req.Stateful
}

// resolvedRunnerApprovalMode keeps runpkg.Request Auto/Yolo compatibility for
// generic top-level runners. Owning surfaces set ApprovalModeSet, while child
// runners with a parent manager always stay locally prompt and inherit policy.
func resolvedRunnerApprovalMode(defaults cmdRunnerOptions, req runpkg.Request) tools.ApprovalMode {
	if defaults.ParentApprovalMgr != nil {
		return tools.ModePrompt
	}
	if defaults.ApprovalModeSet {
		return defaults.ApprovalMode
	}
	if defaults.Yolo || req.Yolo {
		return tools.ModeYolo
	}
	if defaults.Auto || req.Auto {
		return tools.ModeAuto
	}
	return tools.ModePrompt
}

func prepareRunnerAgent(agent *agents.Agent, req runpkg.Request) (*agents.Agent, string, string, string, string) {
	if agent == nil {
		return nil, "", "", "", ""
	}
	if req.HostOutputTool != nil {
		agentCopy := *agent
		agentCopy.Output = ""
		agentCopy.OnComplete = ""
		agentCopy.OutputTool = agents.OutputToolConfig{Name: req.HostOutputTool.Name, Param: req.HostOutputTool.Param, Description: req.HostOutputTool.Description, Schema: req.HostOutputTool.Schema}
		agent = &agentCopy
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		agentCopy := *agent
		agentCopy.Model = model
		agent = &agentCopy
	}
	return agent, agent.Provider, agent.Model, agent.Skills, agents.Reference(agent)
}

func includeConfiguredRunnerTools(req runpkg.Request) bool {
	return req.IncludeConfiguredTools == nil || *req.IncludeConfiguredTools
}

// resolveRunModel admits the same immutable request used to build the runtime.
// Child preflight calls this before emitting a started event.
// runModelPolicies separates the rules inherited from ancestors (persisted on
// the session) from the effective chain that also includes the agent's own rule.
type runModelPolicies struct{ Effective, Inherited modelpolicy.Policy }

func (r *cmdRunner) resolveRunModel(ctx context.Context, req runpkg.Request) (*config.Config, *agents.Agent, appruntime.ModelSelection, runModelPolicies, error) {
	cfg := cloneConfigForServeJob(r.baseCfg)
	agent, inherited, resume, err := appruntime.ResolveRunAgent(ctx, req, cfg, r.defaults.Store)
	if err != nil {
		return nil, nil, appruntime.ModelSelection{}, runModelPolicies{}, err
	}
	providerFlag := strings.TrimSpace(req.Provider)
	if providerFlag == "" && req.ParentModel.Provider == "" && !req.IsSubagent {
		providerFlag = strings.TrimSpace(r.defaults.Provider)
	}
	cmdProvider, cmdModel, _, _ := r.commandConfig(cfg)
	selected, effective, err := appruntime.SelectRunModel(ctx, cfg, appruntime.ModelSelectionInput{Agent: agent, CmdProvider: cmdProvider, CmdModel: cmdModel, ProviderFlag: providerFlag, ModelOverride: req.Model, Fast: r.defaults.Fast, Inherited: inherited, Parent: req.ParentModel, ResumeModel: resume})
	if err != nil {
		return nil, nil, appruntime.ModelSelection{}, runModelPolicies{}, err
	}
	if r.defaults.Fast {
		// Provider construction, session metadata and child inheritance must all
		// describe the concrete fast target that was checked above.
		cfg.ApplyOverrides(selected.Provider, selected.Model)
	}
	return cfg, agent, selected, runModelPolicies{Effective: effective, Inherited: inherited}, nil
}

func (r *cmdRunner) prepare(ctx context.Context, req runpkg.Request, sink runpkg.EventSink) (prepared *cmdRunEnvironment, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req.Platform = cmp.Or(req.Platform, runpkg.PlatformConsole)
	if err := appruntime.ValidateRunnerEngine(req); err != nil {
		return nil, err
	}
	cfg, agent, selected, policies, err := r.resolveRunModel(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.Persistent != nil {
		if err := policies.Effective.CheckPersistent(cfg, agents.PolicyIdentity(agent), selected.Provider, selected.Model); err != nil {
			return nil, err
		}
	}
	req.ModelPolicy = policies.Inherited
	agent, _, _, agentSkills, agentName := prepareRunnerAgent(agent, req)
	if strings.TrimSpace(req.SessionID) == "" && !req.DeferSession {
		req.SessionID = session.NewID()
	}

	settings, err := r.prepareRunnerSettings(cfg, agent, &req)
	if err != nil {
		return nil, err
	}

	if r.defaults.RestoreAgentSkills != nil {
		agentSkills = *r.defaults.RestoreAgentSkills
	}
	agentSkills = runnerFirstNonEmpty(req.Skills, agentSkills)
	mcpLoad := mcpstart.ProxyLoader(cfg, r.defaults.LoadMCPConfig)
	preparedMCP, err := r.prepareRunnerMCP(mcpLoad, agents.PolicyIdentity(agent), &req, &settings)
	if err != nil {
		return nil, err
	}
	settings.SessionID = req.SessionID
	baseSystemPrompt := applyRunnerChildPolicy(&settings, req)
	skillsSetup := SetupSkillsInDir(&cfg.Skills, "", agentSkills, r.errWriter(), settings.BaseDir)
	borrowedEngine := req.Engine != nil
	switch {
	case borrowedEngine:
		settings.SystemPrompt = req.SystemMessage
	case r.defaults.Inputs != nil:
		settings.SystemPrompt = r.defaults.Inputs.Prompt
	default:
		settings.SystemPrompt = baseSystemPrompt
	}

	provider, err := selectedRunnerProvider(cfg, selected, &req)
	if err != nil {
		return nil, err
	}
	AlignSettingsToActiveProvider(&settings, cfg, provider)

	store := r.defaults.Store
	var closeStore func()
	if store == nil && req.Persist {
		store, closeStore = appruntime.InitSessionStoreWith(cfg, r.errWriter(), r.defaults.SessionStore)
	}
	var runtime *serveRuntime
	var spawnRunner *SpawnAgentRunner
	defer func() {
		if prepared != nil {
			return
		}
		// Once assembled, the runtime owns the spawn runner. Close the store last.
		if runtime != nil {
			runtime.Close()
		} else if spawnRunner != nil {
			ShutdownSpawnAgentRunner(spawnRunner)
		}
		if closeStore != nil {
			closeStore()
		}
	}()

	approval := runapproval.ResolvedMode{
		Mode: resolvedRunnerApprovalMode(r.defaults, req), Source: cmp.Or(r.defaults.ApprovalSource, runapproval.ModeSourceCLI),
	}
	yoloMode := approval.Mode == tools.ModeYolo
	wireSpawn := r.defaults.WireSpawn
	if wireSpawn == nil {
		wireSpawn = func(cfg *config.Config, toolMgr *tools.ToolManager, _ bool) error {
			var err error
			spawnRunner, err = wireSpawnAgentWithBudget(cfg, toolMgr, yoloMode, store, req.SessionID, req.Depth, req.RemainingDepth, r.defaults.SessionStore, r.defaults.MemoryPaths)
			if err != nil || spawnRunner == nil {
				return err
			}
			// A child's cmdRunner must pass the host observer on to grandchildren.
			spawnRunner.SetChildRunObserver(r.defaults.ChildRunObserver)
			return nil
		}
	}
	engine, toolMgr, err := r.prepareRunnerEngine(cfg, &req, agent, &settings, provider, selected, store, approval, wireSpawn, skillsSetup)
	if err != nil {
		return nil, err
	}
	if !borrowedEngine && r.defaults.Inputs == nil {
		settings.SystemPrompt = InjectSkillsMetadata(baseSystemPrompt, skillsSetup)
	}
	if err := applyChildSkillRuntime(engine, toolMgr, req.ChildSkill); err != nil {
		return nil, err
	}
	req.ContextEstimate.Restore(engine)
	if err := r.configureRunnerApproval(toolMgr, approval, req.Debug); err != nil {
		return nil, err
	}
	configureInteractiveSink(toolMgr, sink)

	forceExternalSearch := bootstrap.ResolveForceExternalSearch(cfg, r.defaults.NativeSearch, r.defaults.NoNativeSearch)
	if req.ForceExternalSearch != nil {
		forceExternalSearch = *req.ForceExternalSearch
	}

	runtimeStore := store
	if req.DisableRuntimePersistence {
		runtimeStore = nil
	}
	runtime = &serveRuntime{
		spawnRunner:         spawnRunner,
		agentOwner:          r.defaults.AgentOwner,
		settings:            &settings,
		serveRuntimeSkills:  serveRuntimeSkills{agentSkills: agentSkills, skillsDir: settings.BaseDir, skillsSetup: skillsSetup},
		provider:            provider,
		providerKey:         cfg.DefaultProvider,
		modelPolicy:         policies.Effective,
		modelPolicyConfig:   cfg,
		engine:              engine,
		toolMgr:             toolMgr,
		toolDiscovery:       cfg.ToolDiscovery,
		store:               runtimeStore,
		goalStore:           store,
		baseSystemPrompt:    baseSystemPrompt,
		systemPrompt:        settings.SystemPrompt,
		promptFrozen:        r.defaults.Inputs != nil && r.defaults.Inputs.PromptFrozen,
		search:              settings.Search,
		forceExternalSearch: forceExternalSearch,
		maxTurns:            settings.MaxTurns,
		debug:               r.defaults.Debug || req.Debug,
		debugRaw:            r.defaults.DebugRaw || req.DebugRaw,
		autoCompact:         cfg.AutoCompact,
		borrowedEngine:      borrowedEngine,
		skipProviderCleanup: req.ProviderInstance != nil,
		defaultModel:        selected.Model,
		approvalDefault:     approval.Mode,
		yoloMode:            yoloMode,
		toolsSetting:        settings.Tools,
		mcpSetting:          settings.MCP,
		agentName:           agentName,
		mcpIdentity:         agents.PolicyIdentity(agent),
		historyAgent:        agents.SessionHistoryIdentity(agent),
		extensionBuilder:    agent != nil && agent.Name == "extension-builder" && agent.Source == agents.SourceBuiltin,
		platform:            templatePlatform(req.Platform),
	}
	wireAgentModelAdmission(r.baseCfg, toolMgr, spawnRunner, runtime.parentModelState)
	r.bindRunnerSink(runtime, &req, agent, sink)
	if err := r.bindRunnerSession(ctx, runtime, &req, store); err != nil {
		return nil, err
	}

	llmReq, err := r.prepareRunnerRequest(ctx, runtime, &req, agent, preparedMCP, mcpLoad)
	if err != nil {
		return nil, err
	}
	inputMessages := runnerApprovalInputs(&req)

	return &cmdRunEnvironment{
		runCtx:        ctx,
		agentOwner:    r.defaults.AgentOwner,
		cfg:           cfg,
		req:           req,
		runtime:       runtime,
		engine:        engine,
		provider:      provider,
		modelName:     selected.Model,
		settings:      settings,
		store:         store,
		closeStore:    closeStore,
		sess:          runtime.sessionMeta,
		llmReq:        llmReq,
		inputMessages: inputMessages,
	}, nil
}

func (r *cmdRunner) resolveSettings(cfg *config.Config, agent *agents.Agent, req runpkg.Request, providerFlag string) (SessionSettings, error) {
	configuredTools := req.IncludeConfiguredTools == nil || *req.IncludeConfiguredTools
	if !configuredTools && agent != nil {
		agentCopy := *agent
		agentCopy.Tools = agents.ToolsConfig{}
		agentCopy.MCP = nil
		agentCopy.Skills = "none"
		agentCopy.Search = false
		agent = &agentCopy
	}
	toolsFlag := r.defaults.Tools
	if !configuredTools {
		toolsFlag = ""
	} else if strings.TrimSpace(req.Tools) != "" {
		toolsFlag = req.Tools
	}
	systemMessage := r.defaults.SystemMessage
	if strings.TrimSpace(req.SystemMessage) != "" {
		systemMessage = req.SystemMessage
	}
	maxTurns := r.defaults.MaxTurns
	maxTurnsSet := false
	if req.MaxTurnsSet || req.MaxTurns > 0 {
		maxTurns = req.MaxTurns
		maxTurnsSet = true
	}
	readDirs := append(append([]string{}, r.defaults.ReadDirs...), req.ReadDirs...)
	writeDirs := append(append([]string{}, r.defaults.WriteDirs...), req.WriteDirs...)
	shellAllow := append([]string{}, r.defaults.ShellAllow...)
	if len(req.ShellAllow) > 0 {
		shellAllow = append(shellAllow, req.ShellAllow...)
	}
	search := r.defaults.Search
	noSearch := r.defaults.NoSearch
	if req.Search != nil {
		search = *req.Search
		noSearch = !*req.Search
	}
	if req.NoSearch {
		search = false
		noSearch = true
	}
	defaultMaxTurns := r.defaults.DefaultMaxTurns
	if defaultMaxTurns <= 0 {
		defaultMaxTurns = 50
	}
	cmdProvider, cmdModel, cmdInstructions, cmdMaxTurns := r.commandConfig(cfg)
	mcpFlag := runnerFirstNonEmpty(req.MCP, r.defaults.MCP)
	if !configuredTools {
		mcpFlag = ""
	}
	inputs := runnerInputSelection(req, r.defaults.Inputs)
	promptProvider, promptModel := activeLLMFlags(cfg)
	settings, err := ResolveSettingsInDir(cfg, agent, CLIFlags{
		Inputs:           inputs,
		ActiveProvider:   promptProvider,
		ActiveModel:      promptModel,
		ToolsSet:         r.defaults.ToolsSet,
		SystemMessageSet: r.defaults.SystemMessageSet,
		Provider:         providerFlag,
		Tools:            toolsFlag,
		ReadDirs:         readDirs,
		WriteDirs:        writeDirs,
		ShellAllow:       shellAllow,
		MCP:              mcpFlag,
		SystemMessage:    systemMessage,
		MaxTurns:         maxTurns,
		MaxTurnsSet:      maxTurnsSet,
		MaxOutputTokens:  req.MaxOutputTokens,
		Search:           search,
		NoSearch:         noSearch,
		Platform:         templatePlatform(req.Platform),
		MemoryPaths:      r.defaults.MemoryPaths,
	}, cmdProvider, cmdModel, cmdInstructions, cmdMaxTurns, defaultMaxTurns, req.Cwd)
	if err != nil {
		return SessionSettings{}, err
	}
	explicitBinding := strings.TrimSpace(req.Cwd) != ""
	localLaunch := req.Platform == runpkg.PlatformConsole || req.Platform == runpkg.PlatformChat || req.Platform == runpkg.PlatformExec
	if explicitBinding || localLaunch {
		settings.PrimaryWorkspace = settings.BaseDir
	} else if req.Platform == runpkg.PlatformWeb || req.Platform == runpkg.PlatformTelegram {
		// ResolveSettingsInDir uses process CWD for project-sensitive prompt setup,
		// but an unbound daemon runtime must not retain that ambient directory as a
		// tool-path or process-execution default. A later explicit session/worktree
		// binding sets BaseDir and makes relative operations well-defined again.
		settings.BaseDir = ""
		settings.ShellWorkingDir = ""
		settings.RequireExplicitWorkingDir = true
	}
	return settings, nil
}

func appendHostOutputToolSpec(specs []core.ToolSpec, host *runpkg.HostOutputTool) []core.ToolSpec {
	if host == nil {
		return specs
	}
	name := strings.TrimSpace(host.Name)
	for _, spec := range specs {
		if spec.Name == name {
			return specs
		}
	}
	output := tools.NewSetOutputTool(name, host.Param, host.Description, host.Schema)
	return append(specs, output.Spec())
}

func (r *cmdRunner) errWriter() io.Writer {
	if r.defaults.ErrWriter != nil {
		return r.defaults.ErrWriter
	}
	return io.Discard
}

func (r *cmdRunner) commandConfig(cfg *config.Config) (provider, model, instructions string, maxTurns int) {
	if r.defaults.ConfigSet {
		return r.defaults.ConfigProvider, r.defaults.ConfigModel, r.defaults.ConfigInstructions, r.defaults.ConfigMaxTurns
	}
	if cfg == nil {
		return "", "", "", 0
	}
	return cfg.Ask.Provider, cfg.Ask.Model, cfg.Ask.Instructions, cfg.Ask.MaxTurns
}

func configureInteractiveSink(toolMgr *tools.ToolManager, sink runpkg.EventSink) {
	if toolMgr == nil || sink == nil {
		return
	}
	if prompter, ok := sink.(runpkg.ApprovalPrompter); ok {
		toolMgr.ApprovalMgr.PromptUIFunc = prompter.PromptApproval
	}
	if prompter, ok := sink.(runpkg.WorkspaceApprovalPrompter); ok {
		toolMgr.ApprovalMgr.WorkspacePromptFunc = prompter.PromptWorkspaceApproval
	}
	if guardian, ok := sink.(runpkg.GuardianEventSink); ok {
		toolMgr.ApprovalMgr.GuardianEventFunc = guardian.GuardianEvent
	}
}

func (r *cmdRunner) ensureRunSession(ctx context.Context, store session.Store, req runpkg.Request, provider core.Provider, providerKey, modelName, agentName string, settings SessionSettings) (*session.Session, error) {
	if store == nil || strings.TrimSpace(req.SessionID) == "" {
		return nil, nil
	}
	if existing, err := store.Get(ctx, req.SessionID); err == nil && existing != nil {
		return existing, nil
	}
	name := strings.TrimSpace(req.SessionName)
	summary := name
	providerName := "unknown"
	if provider != nil {
		if n := strings.TrimSpace(provider.Name()); n != "" {
			providerName = n
		}
	}
	if strings.TrimSpace(modelName) == "" && (provider == nil || !provider.Capabilities().ManagesOwnContext) {
		modelName = "unknown"
	}
	sess := &session.Session{
		ID:          req.SessionID,
		Name:        name,
		Summary:     summary,
		Provider:    providerName,
		ProviderKey: strings.TrimSpace(providerKey),
		Model:       modelName,
		ModelPolicy: req.ModelPolicy,
		Mode:        sessionModeForPlatform(req.Platform),
		Origin:      sessionOriginForPlatform(req.Platform),
		Agent:       agentName,
		ParentID:    strings.TrimSpace(req.ParentSessionID),
		IsSubagent:  req.IsSubagent,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
		Search:      settings.Search,
		Tools:       settings.Tools,
		MCP:         settings.MCP,
		Status:      session.StatusActive,
	}
	if cwd := strings.TrimSpace(settings.PrimaryWorkspace); cwd != "" {
		sess.CWD = cwd
	}
	if err := store.Create(ctx, sess); err != nil {
		if existing, getErr := store.Get(ctx, req.SessionID); getErr == nil && existing != nil {
			return existing, nil
		}
		runtimeoutput.Logf("[runner] session Create failed for %s: %v", req.SessionID, err)
		return nil, fmt.Errorf("create session %q: %w", req.SessionID, err)
	}
	return sess, nil
}

func (r *cmdRunner) runProgressive(ctx context.Context, runtime *serveRuntime, engine *engine.Engine, llmReq core.Request, inputMessages []core.Message, req runpkg.Request, sess *session.Session, store session.Store, provider core.Provider, collector *runnerEventCollector) (runpkg.Result, error) {
	if req.Progressive != nil && req.Progressive.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Progressive.Timeout)
		defer cancel()
	}

	releaseRootLease, err := runtime.acquireRootCheckoutRunLease(ctx, llmReq)
	if err != nil {
		return runpkg.Result{}, err
	}
	defer releaseRootLease()

	messages := append([]core.Message(nil), inputMessages...)
	if runtime.systemPrompt != "" && !containsSystemMessage(messages) {
		messages = append([]core.Message{core.SystemText(runtime.systemPrompt)}, messages...)
	}
	if platformText := runtime.platformMessages.For(runtime.platform); platformText != "" {
		messages = llm.InsertPlatformContext(messages, []core.Message{llm.PlatformContextMessage(platformText)})
	}
	if runtime.timeGroundingEnabled() && req.Continuation == nil && (sess == nil || sess.UserTurns == 0) {
		messages = llm.BeginConversation(messages, time.Now())
	}
	llmReq.Messages = messages

	persistStore := store
	if req.DisableRuntimePersistence {
		persistStore = nil
	}
	if persistStore != nil && sess != nil {
		rows := make([]*session.Message, 0, len(messages))
		for _, msg := range messages {
			rows = append(rows, session.NewMessage(sess.ID, msg, -1))
		}
		if err := transcriptstore.AppendTurnInput(ctx, persistStore, sess.ID, rows...); err != nil {
			runtime.persistStatus(ctx, sess.ID, session.StatusError)
			return runpkg.Result{}, fmt.Errorf("%w: %w", errServeSessionPersistence, err)
		}
		req = appruntime.WithProgressivePersistence(req, engine, persistStore, sess)
	}

	engine.SetRuntimeSwitchCallback(runtime.progressiveSwitch(req.OnRuntimeSwitch))
	defer engine.SetRuntimeSwitchCallback(nil)
	progressiveResult, err := progressive.RunSession(ctx, engine, llmReq, progressive.RunOptions{
		StopWhen:               progressive.StopWhen(strings.TrimSpace(req.Progressive.StopWhen)),
		ContinueWith:           req.Progressive.ContinueWith,
		SessionID:              req.SessionID,
		ForceNamedFinalization: provider != nil && provider.Capabilities().SupportsToolChoice,
		OnSyntheticUserMessage: req.OnSyntheticUserMessage,
		OnResponseCompleted:    req.OnResponseCompleted,
		OnTurnCompleted:        req.OnTurnCompleted,
		OnEvent: func(ev core.Event) error {
			return collector.Event(ev)
		},
	})
	if persistStore != nil && sess != nil {
		status := session.StatusComplete
		switch progressiveResult.ExitReason {
		case exitReasonTimeout, exitReasonCancelled:
			status = session.StatusInterrupted
		}
		if err != nil && status != session.StatusInterrupted {
			status = session.StatusError
		}
		_ = persistStore.UpdateStatus(context.Background(), sess.ID, status)
		_ = persistStore.SetCurrent(context.Background(), sess.ID)
	}
	result := collector.Result(req.SessionID)
	provider = runtime.selection().Provider
	if provider != nil {
		result.Provider = provider.Name()
	}
	result.Model = runtime.selection().Model
	result.Engine = engine
	result.ProviderInstance = provider
	result.Progressive = progressiveToRunResult(progressiveResult)
	result.ExitReason = progressiveResult.ExitReason
	result.Response = progressive.OutputText(progressiveResult)
	return result, err
}

func requestInputMessages(req runpkg.Request) []core.Message {
	if len(req.Messages) > 0 {
		return append([]core.Message(nil), req.Messages...)
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil
	}
	return []core.Message{core.UserText(prompt)}
}

func runnerFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func progressiveToRunResult(result progressive.RunResult) *runpkg.ProgressiveResult {
	return &runpkg.ProgressiveResult{
		ExitReason:    result.ExitReason,
		Finalized:     result.Finalized,
		SessionID:     result.SessionID,
		Sequence:      result.Sequence,
		Reason:        result.Reason,
		Message:       result.Message,
		Progress:      result.Progress,
		FinalResponse: result.FinalResponse,
		FallbackText:  result.FallbackText,
	}
}

func progressiveFromRunResult(result *runpkg.ProgressiveResult) *progressive.RunResult {
	return progressive.FromRunResult(result)
}

type eventSinkFunc func(core.Event)

func (f eventSinkFunc) Event(ev core.Event) {
	if f != nil {
		f(ev)
	}
}

type runnerEventCollector struct {
	sink runpkg.EventSink

	appruntime.RunnerOutput
	turns  int
	input  int
	output int
}

func (c *runnerEventCollector) Event(ev core.Event) error {
	if c == nil {
		return nil
	}
	c.RunnerOutput.Event(ev)
	switch ev.Type {
	case core.EventUsage:
		if ev.Use != nil {
			c.turns++
			c.input += ev.Use.InputTokens
			c.output += ev.Use.OutputTokens
		}
	}
	if c.sink != nil {
		if sinkWithError, ok := c.sink.(runpkg.ErrorEventSink); ok {
			return sinkWithError.EventWithError(ev)
		}
		c.sink.Event(ev)
	}
	return nil
}

func (c *runnerEventCollector) Result(sessionID string) runpkg.Result {
	if c == nil {
		return runpkg.Result{SessionID: sessionID}
	}
	return runpkg.Result{
		SessionID:    sessionID,
		Response:     c.Response(),
		Thinking:     c.Thinking(),
		Turns:        c.turns,
		InputTokens:  c.input,
		OutputTokens: c.output,
	}
}
