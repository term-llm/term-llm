package llm

import (
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

func completionModelCandidates(provider string, isImage bool, providerCfg config.ProviderConfig, cfg *config.Config, getModelIDs func(string) []string) ([]string, bool) {
	providerType := string(config.InferProviderType(provider, providerCfg.Type))
	if !isImage {
		switch {
		case providerType == string(config.ProviderTypeAgyBin):
			return delegatedModelIDs(cachedAgyModels(&providerCfg), providerCfg.Model), true
		case UsesEndpointModelCatalog(provider, providerCfg):
			// The endpoint defines the catalog: never offer the curated
			// models of the provider's type, which belong to another API.
			models := delegatedModelIDs(CachedEndpointModelInfos(provider, providerCfg), "")
			if providerCfg.Model != "" && !slices.Contains(models, providerCfg.Model) {
				models = append([]string{providerCfg.Model}, models...)
			}
			return models, true
		case hasPrivateOAuthCatalog(provider, providerCfg):
			if models := delegatedModelIDs(cachedOAuthDiscoveryInfos(provider, providerCfg), providerCfg.Model); len(models) > 0 {
				return models, true
			}
			return defaultCompletionModelCandidates(provider, providerType, providerCfg.Model, curatedProviderModelIDs)
		case UsesScopedEndpointCatalog(provider, providerCfg):
			// Public-host authenticated catalogs are still private live data.
			// Their curated suggestions do not depend on the last account used.
			if models := delegatedModelIDs(CachedEndpointModelInfos(provider, providerCfg), ""); len(models) > 0 {
				if providerCfg.Model != "" && !slices.Contains(models, providerCfg.Model) {
					models = append([]string{providerCfg.Model}, models...)
				}
				return models, true
			}
			return defaultCompletionModelCandidates(provider, providerType, providerCfg.Model, curatedProviderModelIDs)
		case providerType == "zen":
			models := rp.GetCachedZenModels()
			if len(models) > 0 {
				models = rp.ExpandCachedZenReasoningVariants(models)
			} else {
				models = getModelIDs("zen")
			}
			if len(models) == 0 && providerCfg.Model != "" {
				models = []string{providerCfg.Model}
			}
			return models, true
		case providerType == "opencode-go":
			models := delegatedModelIDs(cachedOpenCodeGoDiscoveryInfos(provider, providerCfg), "")
			if len(models) == 0 && providerCfg.Model != "" {
				models = []string{providerCfg.Model}
			}
			return models, true
		case providerType == "ollama":
			models := delegatedModelIDs(cachedOllamaDiscoveryInfos(provider, providerCfg), "")
			if len(models) == 0 && providerCfg.Model != "" {
				models = []string{providerCfg.Model}
			}
			return models, true
		}
	}
	return defaultCompletionModelCandidates(provider, providerType, providerCfg.Model, getModelIDs)
}
