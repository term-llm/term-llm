package llm

import (
	"context"
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

func isChatGPTModelPolicy(cfg *config.Config, provider string) bool {
	var pc config.ProviderConfig
	if cfg != nil {
		pc = cfg.Providers[provider]
	}
	return config.InferProviderType(provider, pc.Type) == config.ProviderTypeChatGPT
}

func modelPolicyCatalog(cfg *config.Config, provider string) ([]core.ModelInfo, bool) {
	models, fresh, delegated := DelegatedModelCatalog(cfg, provider)
	pc := providerConfigForCompletion(provider, false, cfg)
	if !delegated && isChatGPTModelPolicy(cfg, provider) && !hasPrivateOAuthCatalog(provider, pc) {
		models, fresh, _ = rp.CachedDirectChatGPTModelsForAdmission()
	}
	return models, fresh
}

// RefreshChatGPTSpeedModelCatalog prepares a route-scoped catalog for model
// admission. Only explicit speed spellings need a refresh before admission;
// normal selections and offline discovery continue to use cached facts.
func RefreshChatGPTSpeedModelCatalog(ctx context.Context, cfg *config.Config, provider, model string) {
	if cfg == nil || !isChatGPTModelPolicy(cfg, provider) || !rp.HasChatGPTSpeedSuffix(providerPolicyModel(cfg, provider, model)) {
		return
	}
	pc := cfg.Providers[provider]
	if root := delegatedModelRoute(pc); root != "" {
		_ = rp.RefreshDelegatedChatGPTModelsIfStale(ctx, root)
	} else if !hasPrivateOAuthCatalog(provider, pc) {
		_ = rp.RefreshDirectChatGPTModelsIfStale(ctx)
	}
}

// checkChatGPTSpeedWireModel rechecks the actual model and effort before
// dispatch: the catalog may have changed since startup admission, and an
// explicit or inherited effort may differ from the suffix.
func checkChatGPTSpeedWireModel(cfg *config.Config, provider, selected, base, effort string, catalog []core.ModelInfo, fresh bool) error {
	if base != selected && !fresh {
		return deniedProviderModel(cfg, provider, selected)
	}
	check := providerModelCheckWithCatalog(cfg, provider, catalog, fresh)
	if err := check(selected); err != nil {
		return err
	}
	if effort == "" {
		return nil
	}
	model, _ := rp.ChatGPTCatalogModelServiceTier(catalog, selected)
	if _, suffixEffort, _, _ := rp.SplitCatalogModelEffort(catalog, model); effort == suffixEffort && model != selected {
		return nil
	}
	effective := base + "-" + effort
	if !fresh || !slices.ContainsFunc(catalog, func(info core.ModelInfo) bool {
		return info.ID == base && slices.Contains(info.ReasoningEfforts, effort)
	}) {
		return deniedProviderModel(cfg, provider, effective)
	}
	if slices.ContainsFunc(catalog, func(info core.ModelInfo) bool { return info.ID == effective }) {
		// Allowlisting the literal ID cannot authorize a different wire model
		// with this effort. Only a rule for the actual base can cover it.
		return check(base)
	}
	return check(effective)
}
