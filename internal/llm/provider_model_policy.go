package llm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// CheckProviderModelAllowed enforces the operator's provider-wide model ceiling.
// Configured aliases are matched by upstream identity; moving backend aliases
// such as Claude Code's "opus" are not resolved to a pinned generation.
func CheckProviderModelAllowed(cfg *config.Config, provider, model string) error {
	return providerModelCheck(cfg, provider)(model)
}

// providerModelCheck shares one catalog snapshot and validated allowlist
// across a batch. Unrestricted providers do not need a catalog read.
func providerModelCheck(cfg *config.Config, provider string) func(string) error {
	if cfg == nil || len(cfg.Providers[provider].AllowedModels) == 0 {
		return func(string) error { return nil }
	}
	pc := cfg.Providers[provider]
	if err := config.ValidateProviderAllowedModels(provider, pc.AllowedModels); err != nil {
		return func(string) error { return err }
	}
	catalog, fresh := modelPolicyCatalog(cfg, provider)
	check := providerModelCheckWithCatalog(cfg, provider, catalog, fresh)
	return func(model string) error {
		return check(providerPolicyModel(cfg, provider, model))
	}
}

func providerModelCheckWithCatalog(cfg *config.Config, provider string, catalog []core.ModelInfo, fresh bool) func(string) error {
	chatGPT := isChatGPTModelPolicy(cfg, provider)
	allowed := ProviderAllowedModelIDs(cfg, provider)
	return func(selected string) error {
		speedSpelling := chatGPT && rp.HasChatGPTSpeedSuffix(selected)
		model := selected
		if speedSpelling && fresh {
			model, _ = rp.ChatGPTCatalogModelServiceTier(catalog, selected)
		}
		for _, base := range allowed {
			if selected == base || ((!speedSpelling || model != selected) && isModelOrEffortVariantForConfig(cfg, provider, model, base, catalog)) {
				return nil
			}
		}
		return deniedProviderModel(cfg, provider, selected)
	}
}

func deniedProviderModel(cfg *config.Config, provider, model string) error {
	return fmt.Errorf("model %q is not allowed by providers.%s.allowed_models (allowed: %s)", provider+":"+model, provider, strings.Join(cfg.Providers[provider].AllowedModels, ", "))
}

func providerPolicyModel(cfg *config.Config, provider, model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		pc := cfg.Providers[provider]
		model = strings.TrimSpace(pc.Model)
		if model == "" {
			model = config.DefaultProviderModel(string(config.InferProviderType(provider, pc.Type)))
		}
	}
	return config.UpstreamModelForProviderModel(cfg, provider, model)
}

// The existing request wrapper owns dispatch and forwards optional capabilities,
// so adding admission here preserves CLI tool loops, state and helper forks.
func wrapWithProviderModelPolicy(cfg *config.Config, name, model string, provider core.Provider, retry RetryConfig) core.Provider {
	wrapped := &RetryProvider{inner: provider, config: normalizeRetryConfig(retry), providerKey: name}
	pc := cfg.Providers[name]
	if len(pc.AllowedModels) == 0 {
		return wrapped
	}
	pc.AllowedModels = append([]string(nil), pc.AllowedModels...)
	pc.Models = append([]string(nil), pc.Models...)
	pc.ModelConfigs = append([]config.ProviderModelConfig(nil), pc.ModelConfigs...)
	for i := range pc.ModelConfigs {
		pc.ModelConfigs[i].ReasoningEfforts = append([]string(nil), pc.ModelConfigs[i].ReasoningEfforts...)
	}
	// Freeze the selected default: later ApplyOverrides calls must not change the
	// fallback identity of a provider already constructed for another session.
	rawDefault := model
	if rawDefault == "" {
		rawDefault = pc.Model
	}
	pc.Model = providerPolicyModel(cfg, name, model)
	snapshot := &config.Config{Providers: map[string]config.ProviderConfig{name: pc}}
	chatGPT, hasSpeedAdmission := provider.(*rp.ChatGPTProvider)
	if hasSpeedAdmission {
		chatGPT.SetSpeedModelAdmission(func(selected, base, effort string, catalog []core.ModelInfo, fresh bool) error {
			return checkChatGPTSpeedWireModel(snapshot, name, selected, base, effort, catalog, fresh)
		})
	}
	wrapped.checkModel = func(req *core.Request) error {
		// An effort-only allowlist entry must not grant a different execution
		// mode that discards that effort, even via a default or speed suffix.
		if req.Persistent != nil && !slices.Contains(ProviderAllowedModelIDs(snapshot, name), rp.Astra63) {
			return deniedProviderModel(snapshot, name, rp.Astra63)
		}
		model, effort := req.Model, req.ReasoningEffort
		if hasSpeedAdmission {
			requested := model
			if requested == "" {
				requested = rawDefault
			}
			if rp.HasChatGPTSpeedSuffix(requested) {
				// Check in the adapter using the same catalog as wire resolution.
				return nil
			}
		}
		model = providerPolicyModel(snapshot, name, model)
		if effort = strings.TrimSpace(effort); effort != "" {
			base, _ := BaseModelAndEffortForProvider(name, model)
			if config.InferProviderType(name, pc.Type) == config.ProviderTypeGemini {
				// Compare the effective native selection, not an invented literal
				// ID made by appending an effort to an unrelated request model.
				var levels []string
				base, levels = geminiProfileEfforts(snapshot, name, model)
				effort = strings.ToLower(effort)
				if !slices.Contains(levels, effort) {
					return fmt.Errorf("cannot match reasoning effort %q on model %q against providers.%s.allowed_models", effort, model, name)
				}
			} else if entry, ok := config.ModelConfigForProviderModel(snapshot, name, model); ok {
				base = trimDeclaredModelEffort(model, entry)
			}
			model = base + "-" + effort
		}
		return CheckProviderModelAllowed(snapshot, name, model)
	}
	return wrapped
}
