package llm

import (
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp/agybound"
	"github.com/term-llm/term-llm/internal/llm/providers/ollama"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// ModelIDsForConfiguredProvider gives offline pickers the route-specific list
// rather than unscoped type defaults for delegated OAuth providers.
func ModelIDsForConfiguredProvider(cfg *config.Config, provider string) []string {
	pc := providerConfigForCompletion(provider, false, cfg)
	if config.InferProviderType(provider, pc.Type) == config.ProviderTypeGemini {
		return geminiDiscoveryIDs(cfg, provider, pc)
	}
	if catalog, _, delegated := DelegatedModelCatalog(cfg, provider); delegated {
		if explicit, ok := configuredCompletionModels(cfg, provider, false, cfg.Providers[provider]); ok {
			return explicit
		}
		return delegatedDiscoveryIDs(provider, pc, catalog)
	}
	if explicit, ok := configuredCompletionModels(cfg, provider, false, pc); ok {
		return explicit
	}
	return cachedCompletionCandidates(provider, false, pc, cfg, ResolveProviderModelIDs)
}

func delegatedDiscoveryIDs(provider string, pc config.ProviderConfig, catalog []core.ModelInfo) []string {
	ids := delegatedModelIDs(catalog, pc.Model)
	if config.InferProviderType(provider, pc.Type) == config.ProviderTypeClaudeBin && pc.Model != "" && !slices.Contains(ids, pc.Model) {
		ids = append([]string{pc.Model}, ids...)
	}
	return ids
}

func discoveryEffortSplitter(cfg *config.Config, provider string) func(string) (string, string) {
	catalog, private := scopedDiscoveryCatalog(cfg, provider)
	if private {
		catalog = withCuratedDiscoveryEfforts(cfg, provider, catalog)
	}
	return func(model string) (string, string) {
		if base, effort, _, ok := responsesproviders.SplitCatalogModelEffort(catalog, model); ok {
			return base, effort
		}
		if private {
			return model, ""
		}
		return BaseModelAndEffortForProvider(provider, model)
	}
}

func cachedCompletionCandidates(provider string, isImage bool, pc config.ProviderConfig, cfg *config.Config, getModelIDs func(string) []string) []string {
	if !isImage {
		if config.InferProviderType(provider, pc.Type) == config.ProviderTypeGemini {
			return geminiDiscoveryIDs(cfg, provider, pc)
		}
		if models, _, delegated := DelegatedModelCatalog(cfg, provider); delegated {
			return delegatedDiscoveryIDs(provider, pc, models)
		}
	}
	ids, _ := completionModelCandidates(provider, isImage, pc, cfg, getModelIDs)
	return ids
}

func expandModelIDsForDiscovery(cfg *config.Config, provider string, ids []string) []string {
	catalog, private := scopedDiscoveryCatalog(cfg, provider)
	if !private {
		return ExpandWithEffortVariantsForProvider(provider, ids)
	}
	catalog = withCuratedDiscoveryEfforts(cfg, provider, catalog)
	return expandEffortVariants(ids, func(id string) []string {
		if entry, ok := config.ModelConfigForProviderModel(cfg, provider, id); ok && len(entry.ReasoningEfforts) != 0 {
			if trimDeclaredModelEffort(id, entry) == id {
				return entry.ReasoningEfforts
			}
			return nil
		}
		base, effort, efforts, known := responsesproviders.SplitCatalogModelEffort(catalog, id)
		if known && base == id && effort == "" {
			return efforts
		}
		return nil
	})
}

func scopedDiscoveryCatalog(cfg *config.Config, provider string) ([]core.ModelInfo, bool) {
	if catalog, _, delegated := DelegatedModelCatalog(cfg, provider); delegated {
		return catalog, true
	}
	pc := providerConfigForCompletion(provider, false, cfg)
	switch config.InferProviderType(provider, pc.Type) {
	case config.ProviderTypeAgyBin:
		return cachedAgyModels(&pc), true
	case config.ProviderTypeOllama:
		return cachedOllamaDiscoveryInfos(provider, pc), true
	case config.ProviderTypeOpenCodeGo:
		if _, err := ResolveModelDiscoveryConfig(provider, pc); err != nil {
			return nil, true
		}
	}
	if UsesScopedEndpointCatalog(provider, pc) {
		return CachedEndpointModelInfos(provider, pc), true
	}
	if config.InferProviderType(provider, pc.Type) == config.ProviderTypeOpenCodeGo {
		return cachedOpenCodeGoDiscoveryInfos(provider, pc), true
	}
	if hasPrivateOAuthCatalog(provider, pc) {
		return cachedOAuthDiscoveryInfos(provider, pc), true
	}
	return nil, false
}

func cachedAgyModels(pc *config.ProviderConfig) []core.ModelInfo {
	root, err := pc.AgyProxyRoot()
	if err != nil {
		return nil
	}
	if root == "" {
		return agyacp.CachedModels()
	}
	// A bound account reads only its own route-and-caller catalog.
	store, err := agybound.StoreRoot(root)
	if err != nil {
		return nil
	}
	return agyacp.CachedModelsForKey(agyacp.BoundModelCacheKey(store))
}

func cachedOAuthDiscoveryInfos(provider string, pc config.ProviderConfig) []core.ModelInfo {
	resolved, err := ResolveModelDiscoveryConfig(provider, pc)
	if err != nil || resolved.ProxyBinding != "" {
		return nil
	}
	return responsesproviders.CachedScopedOAuthModels(resolved.Type, provider, resolved.BaseURL, resolved.Headers)
}

// curatedScopedDiscoveryFacts are bundled facts only, independent of live
// catalogs fetched under other credentials. Use them on native public roots.
func curatedScopedDiscoveryFacts(cfg *config.Config, provider string) []core.ModelInfo {
	pc := providerConfigForCompletion(provider, false, cfg)
	kind := config.InferProviderType(provider, pc.Type)
	switch kind {
	case config.ProviderTypeOpenAI, config.ProviderTypeAnthropic, config.ProviderTypeOpenRouter:
		if UsesEndpointModelCatalog(provider, pc) {
			return nil
		}
	default:
		return nil
	}
	var facts []core.ModelInfo
	for _, entry := range ProviderModels[string(kind)] {
		efforts := cloneEfforts(entry.ReasoningEfforts)
		if len(efforts) == 0 && kind == config.ProviderTypeOpenAI {
			efforts = defaultReasoningEffortsForProviderModel("openai", entry.ID)
		}
		facts = append(facts, core.ModelInfo{ID: entry.ID, InputLimit: entry.InputLimit, OutputLimit: entry.OutputLimit, ReasoningEfforts: efforts})
	}
	return facts
}

func withCuratedDiscoveryEfforts(cfg *config.Config, provider string, catalog []core.ModelInfo) []core.ModelInfo {
	curated := curatedScopedDiscoveryFacts(cfg, provider)
	if len(curated) == 0 {
		return catalog
	}
	catalog = slices.Clone(catalog)
	byID := make(map[string]int, len(catalog))
	for i, info := range catalog {
		byID[info.ID] = i
	}
	for _, info := range curated {
		if i, ok := byID[info.ID]; !ok {
			catalog = append(catalog, info)
		} else if len(catalog[i].ReasoningEfforts) == 0 {
			catalog[i].ReasoningEfforts = info.ReasoningEfforts
		}
	}
	return catalog
}

func hasPrivateOAuthCatalog(provider string, pc config.ProviderConfig) bool {
	switch config.InferProviderType(provider, pc.Type) {
	case config.ProviderTypeChatGPT, config.ProviderTypeGrok, config.ProviderTypeCopilot:
		// Native public caches are keyed by the local account, not by a
		// configured gateway. Never consult them for an unknown new scope.
		return pc.ProxyBinding != "" || pc.BaseURL != "" || len(pc.Headers) != 0
	}
	return false
}

// OllamaDiscoveryOptions must be used with the same resolved provider config
// for live requests and passive reads of the native model and effort cache.
func OllamaDiscoveryOptions(pc config.ProviderConfig) ollama.Options {
	return ollama.Options{APIKey: pc.ResolvedAPIKey, Headers: pc.Headers}
}

func cachedOllamaDiscoveryInfos(provider string, pc config.ProviderConfig) []core.ModelInfo {
	if resolved, err := ResolveModelDiscoveryConfig(provider, pc); err == nil {
		return ollama.GetCachedOllamaModelInfos(resolved.BaseURL, OllamaDiscoveryOptions(resolved))
	}
	return nil
}

func cachedOpenCodeGoDiscoveryInfos(provider string, pc config.ProviderConfig) []core.ModelInfo {
	if resolved, err := ResolveModelDiscoveryConfig(provider, pc); err == nil && resolved.ResolvedAPIKey != "" {
		return responsesproviders.CachedOpenCodeGoModelInfosForScope(resolved.ResolvedAPIKey, resolved.BaseURL, resolved.Headers)
	}
	return nil
}

func providerBaseEfforts(provider, model string) []string {
	base, effort := BaseModelAndEffortForProvider(provider, model)
	if base != model || effort != "" {
		return nil
	}
	return ReasoningEffortsForProviderModel(provider, base)
}

func expandEffortVariants(ids []string, efforts func(string) []string) []string {
	var expanded []string
	seen := make(map[string]bool, len(ids))
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			expanded = append(expanded, id)
		}
	}
	for _, id := range ids {
		add(id)
		for _, effort := range efforts(id) {
			add(id + "-" + effort)
		}
	}
	return expanded
}

func chatGPTCompletionCatalogIDs(cfg *config.Config, provider string) []string {
	if models, _, delegated := DelegatedModelCatalog(cfg, provider); delegated {
		return delegatedModelIDs(models, "")
	}
	if hasPrivateOAuthCatalog(provider, providerConfigForCompletion(provider, false, cfg)) {
		return nil
	}
	return ProviderModelIDs("chatgpt")
}
