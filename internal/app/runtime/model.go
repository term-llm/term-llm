package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/agent"
	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type ModelSelection struct{ Provider, Model string }
type ModelSelectionInput struct {
	Agent                                              *agents.Agent
	CmdProvider, CmdModel, ProviderFlag, ModelOverride string
	Fast                                               bool
	CachedCatalogOnly                                  bool // Preflight must not refresh provider catalogs or initiate authentication.
	Inherited                                          modelpolicy.Policy
	Parent                                             runpkg.ParentModel
	ResumeModel                                        runpkg.ParentModel
}

// SelectRunModel is the single selection/admission path for CLI and delegated
// launches. The caller passes an isolated config clone; both policy and provider
// construction use the returned concrete selection.
func SelectRunModel(ctx context.Context, cfg *config.Config, in ModelSelectionInput) (ModelSelection, modelpolicy.Policy, error) {
	agentName, agentProvider, agentModel := "", "", ""
	if in.Agent != nil {
		agentName, agentProvider, agentModel = in.Agent.Name, in.Agent.Provider, in.Agent.Model
	}
	providerFlag := in.ProviderFlag
	if in.ResumeModel.Provider != "" && providerFlag == "" && in.ModelOverride == "" {
		// A continuation keeps the session's admitted identity even when the
		// agent definition has since changed its default model.
		providerFlag = in.ResumeModel.Provider + ":" + in.ResumeModel.Model
	} else if agentProvider == "" && agentModel == "" && providerFlag == "" && in.ModelOverride == "" && in.Parent.Provider != "" {
		providerFlag = in.Parent.Provider + ":" + in.Parent.Model
	}
	if err := bootstrap.ApplyProviderOverridesWithAgent(cfg, in.CmdProvider, in.CmdModel, providerFlag, agentProvider, agentModel); err != nil {
		return ModelSelection{}, modelpolicy.Policy{}, err
	}
	if in.ModelOverride != "" {
		if err := agent.ApplyModelOverride(cfg, in.ModelOverride); err != nil {
			return ModelSelection{}, modelpolicy.Policy{}, fmt.Errorf("apply model override %q: %w", in.ModelOverride, err)
		}
	}
	selected := ModelSelection{Provider: strings.TrimSpace(cfg.DefaultProvider), Model: strings.TrimSpace(bootstrap.ActiveModel(cfg))}
	if in.Fast {
		key, model, ok := llm.ResolveFastTarget(cfg, selected.Provider)
		if !ok {
			return ModelSelection{}, modelpolicy.Policy{}, fmt.Errorf("no fast model configured for provider %q", selected.Provider)
		}
		selected = ModelSelection{Provider: key, Model: model}
	}
	policy := in.Inherited
	if in.Agent != nil {
		policy = policy.With(agentName, in.Agent.AllowedModels)
	}
	if !in.CachedCatalogOnly && len(cfg.Providers[selected.Provider].AllowedModels) != 0 {
		llm.RefreshChatGPTSpeedModelCatalog(ctx, cfg, selected.Provider, selected.Model)
		if err := ctx.Err(); err != nil {
			return selected, policy, err
		}
	}
	if err := policy.CheckWithConfig(cfg, agentName, selected.Provider, selected.Model); err != nil {
		return selected, policy, err
	}
	return selected, policy, nil
}

func ModelPolicyForSession(sess *session.Session, agent *agents.Agent) modelpolicy.Policy {
	var policy modelpolicy.Policy
	if sess != nil {
		policy = sess.ModelPolicy
	}
	if agent != nil {
		policy = policy.With(agent.Name, agent.AllowedModels)
	}
	return policy
}

// ResolveParentModel resolves a child runner's parent model policy and identity
// from a live runtime when available, falling back to the persisted session row
// when the runtime is absent or does not name both its provider and model.
func ResolveParentModel(
	ctx context.Context,
	cfg *config.Config,
	store session.Store,
	sessionID string,
	hasRuntime bool,
	livePolicy modelpolicy.Policy,
	live runpkg.ParentModel,
	sessionPolicy func(*session.Session) (modelpolicy.Policy, error),
) (modelpolicy.Policy, runpkg.ParentModel, error) {
	policy, parent := livePolicy, runpkg.ParentModel{
		Provider: strings.TrimSpace(live.Provider),
		Model:    strings.TrimSpace(live.Model),
	}
	if !hasRuntime || parent.Provider == "" || parent.Model == "" {
		if store == nil {
			if !hasRuntime {
				return modelpolicy.Policy{}, runpkg.ParentModel{}, fmt.Errorf("parent session store is unavailable")
			}
		} else {
			sess, err := store.Get(ctx, sessionID)
			if err != nil {
				return modelpolicy.Policy{}, runpkg.ParentModel{}, fmt.Errorf("load parent session for child: %w", err)
			}
			if sess == nil {
				if !hasRuntime {
					return modelpolicy.Policy{}, runpkg.ParentModel{}, fmt.Errorf("parent session %q is unavailable", sessionID)
				}
			} else {
				if !hasRuntime {
					policy, err = sessionPolicy(sess)
					if err != nil {
						return modelpolicy.Policy{}, runpkg.ParentModel{}, err
					}
				}
				parent = parent.Or(runpkg.ParentModel{Provider: ResolveSessionProviderKey(cfg, sess), Model: strings.TrimSpace(sess.Model)})
			}
		}
	}
	// An empty model is valid: the provider chooses its own default.
	if parent.Provider == "" {
		return modelpolicy.Policy{}, runpkg.ParentModel{}, fmt.Errorf("parent session %q has no provider identity", sessionID)
	}
	return policy, parent, nil
}
