package llm

import (
	"context"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

type delegatedCatalog struct {
	cached  func(string) ([]core.ModelInfo, bool, error)
	refresh func(context.Context, string) error
}

var delegatedCatalogs = map[config.ProviderType]delegatedCatalog{
	config.ProviderTypeGrok:    {rp.CachedDelegatedGrokModels, rp.RefreshDelegatedGrokModelsIfStale},
	config.ProviderTypeChatGPT: {rp.CachedDelegatedChatGPTModels, rp.RefreshDelegatedChatGPTModelsIfStale},
	config.ProviderTypeCopilot: {rp.CachedDelegatedCopilotModels, rp.RefreshDelegatedCopilotModelsIfStale},
	// The Claude CLI refresher already uses the selected provider's model,
	// environment and startup budget. Reuse its cache without a second probe.
	config.ProviderTypeClaudeBin: {cached: clibin.CachedDelegatedClaudeBinModels},
}

func delegatedModelRoute(pc config.ProviderConfig) string {
	if pc.ProxyBinding != "" && pc.ProxyBinding == pc.BaseURL {
		return pc.BaseURL
	}
	return ""
}

func delegatedModelCatalogFor(provider string, pc config.ProviderConfig) (delegatedCatalog, string) {
	kind := config.InferProviderType(provider, pc.Type)
	discovery := delegatedCatalogs[kind]
	root := delegatedModelRoute(pc)
	if kind == config.ProviderTypeClaudeBin && root == "" {
		root = clibin.ClaudeBinProxyRoot(pc.Env)
	}
	return discovery, root
}

// RefreshDelegatedModelDiscovery primes completion without prompting for local
// OAuth. Explicit model lists override discovery, except for ChatGPT where the
// live catalog supplements configured entries.
func RefreshDelegatedModelDiscovery(ctx context.Context, cfg *config.Config, provider string) {
	if cfg == nil || !ProviderSelectable(cfg, provider) {
		return
	}
	pc := cfg.Providers[provider]
	if len(pc.Models) > 0 && config.InferProviderType(provider, pc.Type) != config.ProviderTypeChatGPT {
		return
	}
	if discovery, root := delegatedModelCatalogFor(provider, pc); discovery.refresh != nil && root != "" {
		_ = discovery.refresh(ctx, root)
	}
}

// DelegatedModelCatalog returns the route's last known catalog without network
// access. The final bool distinguishes a cold delegated cache from direct auth.
func DelegatedModelCatalog(cfg *config.Config, provider string) (models []core.ModelInfo, fresh, delegated bool) {
	if cfg == nil {
		return nil, false, false
	}
	pc := cfg.Providers[provider]
	if discovery, root := delegatedModelCatalogFor(provider, pc); discovery.cached != nil && root != "" {
		models, fresh, _ = discovery.cached(root)
		if len(models) == 0 && config.InferProviderType(provider, pc.Type) == config.ProviderTypeClaudeBin {
			// A cold scoped cache still offers Claude Code's built-in aliases,
			// never full IDs learned under the local login or another route.
			for _, model := range ProviderModels["claude-bin"] {
				if clibin.IsClaudeModelAlias(model.ID) {
					models = append(models, core.ModelInfo{ID: model.ID, ReasoningEfforts: model.ReasoningEfforts})
				}
			}
		}
		return models, fresh, true
	}
	return nil, false, false
}

func delegatedModelIDs(models []core.ModelInfo, fallback string) []string {
	if len(models) == 0 && fallback != "" {
		return []string{fallback}
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

// UsesDelegatedModelCatalog reports whether discovery is scoped to a proxy route.
func UsesDelegatedModelCatalog(cfg *config.Config, provider string) bool {
	if cfg == nil {
		return false
	}
	discovery, root := delegatedModelCatalogFor(provider, cfg.Providers[provider])
	return discovery.cached != nil && root != ""
}
