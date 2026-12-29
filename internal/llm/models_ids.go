package llm

import (
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// cachedProviderModels reads each provider's saved catalog, without a network
// request. Curated fallbacks remain in ProviderModels.
var cachedProviderModels = map[string]func(string) []core.ModelInfo{
	"chatgpt":     rp.OfflineChatGPTModels,
	"copilot":     func(string) []core.ModelInfo { return rp.GetCachedCopilotModelInfos() },
	"opencode-go": func(string) []core.ModelInfo { return appendDiscoveryIDs(nil, rp.GetCachedOpenCodeGoModels()) },
	"zen":         func(string) []core.ModelInfo { return rp.GetCachedZenModelInfos() },
	"anthropic": func(provider string) []core.ModelInfo {
		// The cached catalog is the public API's; custom-named Anthropic
		// gateways keep the curated list (or their configured models).
		if provider == "anthropic" && strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")) == "" {
			return anthropic.GetCachedAnthropicModelInfos()
		}
		return nil
	},
	"agy-bin":    func(string) []core.ModelInfo { return cachedAgyModels(nil) },
	"claude-bin": func(string) []core.ModelInfo { return clibin.GetCachedClaudeBinModelInfos() },
	"vibe-bin":   func(string) []core.ModelInfo { return clibin.GetCachedVibeBinModelInfos() },
	"cursor-bin": func(string) []core.ModelInfo { return clibin.GetCachedCursorBinModelInfos() },
	"grok": func(string) []core.ModelInfo {
		models, _, _ := rp.CachedGrokModels()
		return models
	},
	"grok-bin": func(string) []core.ModelInfo { return clibin.GetCachedGrokBinModelInfos() },
}

// ProviderModelIDs returns model IDs for a built-in provider. Dynamic providers
// prefer cached catalogs and otherwise use their curated starter lists.
// For callers that might receive a custom alias name, use ResolveProviderModelIDs.
func ProviderModelIDs(provider string) []string {
	return modelIDs(savedProviderModels(provider))
}

func savedProviderModels(provider string) []core.ModelInfo {
	kind := resolveProviderType(provider)
	if cached := cachedProviderModels[kind]; cached != nil {
		models := cached(provider)
		if spec, ok := config.BuiltinProviderOfType(config.ProviderType(kind)); len(models) > 0 || ok && spec.CacheOnly {
			return models
		}
	}
	return appendDiscoveryIDs(nil, curatedProviderModelIDs(provider))
}

func modelIDs(models []core.ModelInfo) []string {
	var ids []string
	for _, model := range models {
		if id := strings.TrimSpace(model.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func curatedProviderModelIDs(provider string) []string {
	entries := ProviderModels[provider]
	if entries == nil {
		return nil
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return ids
}

// ResolveProviderModelIDs returns curated model IDs for a provider, resolving
// custom aliases (e.g., "acme" → "venice") via registered provider aliases
// and built-in type inference.
func ResolveProviderModelIDs(name string) []string {
	return modelIDs(resolveSavedProviderModels(name))
}

func resolveSavedProviderModels(name string) []core.ModelInfo {
	if models := savedProviderModels(name); len(models) > 0 {
		return models
	}
	if resolved := resolveProviderType(name); resolved != name {
		return savedProviderModels(resolved)
	}
	return nil
}
