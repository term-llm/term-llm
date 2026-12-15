package webagents

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tools"
)

// Settings is the Web UI-only agent policy resolved once at serve startup.
type Settings struct {
	DefaultAgent        string
	ProjectDefaultAgent string
	PickerCommon        []string
}

// Resolve validates the Web UI defaults. A pin takes precedence over both.
// defaultOverride is non-nil for an explicit flag, including an empty value.
func Resolve(cfg *config.Config, pinnedAgent string, available []string, projectsEnabled, hasWeb bool, defaultOverride *string) (Settings, error) {
	settings := Settings{}
	if cfg == nil || !hasWeb {
		return settings, nil
	}
	settings.PickerCommon = append([]string{}, cfg.Web.AgentPicker.CommonAgents()...)
	if strings.TrimSpace(pinnedAgent) != "" {
		return settings, nil
	}
	defaultAgent, key := cfg.Web.DefaultAgent, "web.default_agent"
	if defaultOverride != nil {
		defaultAgent, key = *defaultOverride, "--default-agent"
	}
	defaultAgent = strings.TrimSpace(defaultAgent)
	if defaultAgent != "" && !contains(available, defaultAgent) {
		return settings, fmt.Errorf("invalid %s %q: not an available agent (available: %s)", key, defaultAgent, strings.Join(available, ", "))
	}
	settings.DefaultAgent = defaultAgent
	projectDefault := strings.TrimSpace(cfg.Web.ProjectDefaultAgent)
	if projectsEnabled {
		if projectDefault == "" {
			return settings, fmt.Errorf("invalid web.project_default_agent %q: projects require an available default agent (set web.project_default_agent or start serve with --no-projects)", cfg.Web.ProjectDefaultAgent)
		}
		if !contains(available, projectDefault) {
			return settings, fmt.Errorf("invalid web.project_default_agent %q: not an available agent (available: %s)", projectDefault, strings.Join(available, ", "))
		}
	}
	settings.ProjectDefaultAgent = projectDefault
	return settings, nil
}

// AppendGlobals injects the agent identity and draft capability map. The map is
// omitted entirely when it could not be resolved so the UI stays conservative.
func AppendGlobals(headSnippet, agentName string, settings Settings, choices ChoiceSnapshot) string {
	inject := func(name string, value any) {
		encoded, _ := json.Marshal(value)
		headSnippet += `<script>window.` + name + `=` + string(encoded) + `;</script>`
	}
	inject("TERM_LLM_AGENT_NAME", agentName)
	inject("TERM_LLM_AGENT_NAMES", choices.Names)
	inject("TERM_LLM_DEFAULT_AGENT", settings.DefaultAgent)
	inject("TERM_LLM_PROJECT_DEFAULT_AGENT", settings.ProjectDefaultAgent)
	inject("TERM_LLM_ALLOW_PROJECT_CHAT", choices.AllowProjectChat)
	inject("TERM_LLM_AGENT_PICKER_COMMON", settings.PickerCommon)
	if choices.ApprovalActions != nil {
		inject("TERM_LLM_AGENT_APPROVAL_ACTIONS", choices.ApprovalActions)
	}
	return headSnippet
}

// ApprovalPolicy is the session approval payload. ApprovalActions is omitted
// when the runtime cannot be inspected so the UI keeps its warnings.
func ApprovalPolicy(defaultMode, requestedMode string, mgr *tools.ApprovalManager, provider core.Provider, eng *engine.Engine) map[string]any {
	policy := map[string]any{
		"default_mode":            tools.ModePrompt.String(),
		"requested_mode":          tools.ModePrompt.String(),
		"effective_mode":          tools.ModePrompt.String(),
		"controls_available":      false,
		"guardian_available":      false,
		"guardian_auto_suspended": false,
	}
	if defaultMode == "" {
		return policy
	}
	policy["default_mode"] = defaultMode
	policy["requested_mode"] = requestedMode
	actions, actionsKnown := RuntimeApprovalActions(provider, eng, mgr)
	if actionsKnown {
		policy["approval_actions"] = actions
	}
	if mgr == nil {
		if requestedMode == tools.ModeYolo.String() {
			policy["effective_mode"] = requestedMode
		}
		return policy
	}
	policy["effective_mode"] = mgr.ApprovalMode().String()
	if actionsKnown && !actions {
		return policy
	}
	policy["controls_available"] = !mgr.HasParent()
	policy["guardian_available"] = mgr.GuardianReviewerAvailable()
	policy["guardian_auto_suspended"] = mgr.GuardianAutoSuspended()
	return policy
}

// RuntimeApprovalActions reports whether the runtime exposes any tool that can
// use local approvals. MCP wrappers are governed separately by MCP server
// access policy and credentials, even when their names are not namespaced.
// Known=false means the runtime could not be inspected.
func RuntimeApprovalActions(provider core.Provider, eng *engine.Engine, mgr *tools.ApprovalManager) (actions bool, known bool) {
	if provider != nil && !provider.Capabilities().ToolCalls {
		return false, true
	}
	if eng == nil || eng.Tools() == nil {
		return false, false
	}
	specs := eng.FilterAllowedToolSpecs(eng.Tools().AllSpecsIncludingDeferred())
	for _, spec := range tools.FilterToolSpecsForApprovalMode(specs, mgr) {
		if tool, ok := eng.Tools().Get(spec.Name); ok && usesRuntimeApprovals(tool) {
			return true, true
		}
	}
	return false, true
}

// Use the implementation, not its configurable name. Installed scripts run
// under installation trust, project scripts keep their execution-time trust
// gate, and structured output tools only capture arguments.
func usesRuntimeApprovals(tool core.Tool) bool {
	if inner, _, ok := skills.ProjectScriptToolBinding(tool); ok {
		tool = inner
	}
	switch tool.(type) {
	case *mcp.MCPTool, *tools.CustomScriptTool, *tools.SetOutputTool:
		return false
	}
	return tools.ApprovalGoverned(tool.Spec().Name)
}

func contains(names []string, name string) bool {
	for _, candidate := range names {
		if candidate == name {
			return true
		}
	}
	return false
}

// DraftApprovalActions classifies every registered agent plus the no-agent Chat
// mode under "". Registry failures leave entries out rather than guessing.
func DraftApprovalActions(cfg *config.Config, toolsFlag string, toolsSet bool) map[string]bool {
	actions := map[string]bool{}
	registryCfg := agents.RegistryConfig{UseBuiltin: cfg.Agents.UseBuiltin, SearchPaths: cfg.Agents.SearchPaths}
	registry, err := agents.NewRegistry(registryCfg)
	if err != nil {
		return nil
	}
	registry.SetPreferences(cfg.Agents.Preferences)
	names, err := registry.ListNames()
	if err != nil {
		return nil
	}
	vision := visionRoutingConfigured(cfg)
	for _, name := range names {
		agent, err := registry.Get(name)
		if err != nil {
			continue
		}
		actions[name] = vision || tools.AnyApprovalGoverned(effectiveDraftToolNames(cfg, agent, toolsFlag, toolsSet))
	}
	actions[""] = vision || tools.AnyApprovalGoverned(effectiveDraftToolNames(cfg, nil, toolsFlag, toolsSet))
	return actions
}

// effectiveDraftToolNames mirrors the tool precedence used when a run starts:
// an explicit serve/CLI selection, then the agent's allow/deny list, then the
// global config selection. It intentionally does not resolve prompts.
func effectiveDraftToolNames(cfg *config.Config, agent *agents.Agent, toolsFlag string, toolsSet bool) []string {
	if toolsSet || strings.TrimSpace(toolsFlag) != "" {
		return tools.ParseToolsFlag(toolsFlag)
	}
	if agent != nil {
		if agent.HasEnabledList() {
			return expandToolSelection(agent.Tools.Enabled)
		}
		if agent.HasDisabledList() {
			return agent.GetEnabledTools(tools.StandardToolNames(), tools.LegacyDisabledName)
		}
	}
	if cfg == nil {
		return nil
	}
	return expandToolSelection(cfg.Tools.Enabled)
}

func expandToolSelection(names []string) []string {
	for _, name := range names {
		if name == "all" || name == "*" {
			return tools.StandardToolNames()
		}
	}
	return append([]string(nil), names...)
}

// visionRoutingConfigured reports whether any provider or model routes image
// understanding through another model. That path registers view_image even for
// a tool-less agent, and view_image can request path approval. The draft UI
// cannot know the eventual provider/model, so any configured route is treated
// as a potential approval source.
func visionRoutingConfigured(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, provider := range cfg.Providers {
		if strings.TrimSpace(provider.VisionVia) != "" {
			return true
		}
		for _, model := range provider.ModelConfigs {
			if strings.TrimSpace(model.VisionVia) != "" {
				return true
			}
		}
	}
	return false
}
