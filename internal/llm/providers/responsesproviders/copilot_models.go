package responsesproviders

import (
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
)

// The old "copilot" cache could contain results from delegated or custom
// routes. Start with a new key rather than importing an unscoped catalog.
const copilotModelCacheKey = "copilot-direct-v2"

// GetCachedCopilotModelInfos returns cached live Copilot model metadata. Stale
// cache entries are still returned because they are preferable to hardcoded
// model lists and keep non-network callers fast.
func GetCachedCopilotModelInfos() []ModelInfo {
	cached, err := cache.ReadModelCache(copilotModelCacheKey)
	if err != nil || cached == nil || (len(cached.ModelInfos) == 0 && len(cached.Models) == 0) {
		return nil
	}
	return modelInfosFromCache(cached)
}

func copilotCachedInputLimit(model string) int {
	return copilotCatalogInputLimit(GetCachedCopilotModelInfos(), model)
}

func copilotCatalogInputLimit(models []ModelInfo, model string) int {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return 0
	}
	lookup := func(id string) int {
		for _, m := range models {
			if strings.ToLower(strings.TrimSpace(m.ID)) == id {
				return m.InputLimit
			}
		}
		return 0
	}
	if limit := lookup(model); limit > 0 {
		return limit
	}
	if base, ok := trimKnownEffortSuffix(model); ok {
		return lookup(base)
	}
	return 0
}

// RefreshCopilotCacheSync stores a freshly fetched Copilot model list for
// completions and offline provider/model pickers.
func RefreshCopilotCacheSync(models []ModelInfo) {
	if len(models) == 0 {
		return
	}
	modelInfos := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		if m.ID != "" {
			modelInfos = append(modelInfos, m)
		}
	}
	_ = cache.WriteModelInfoCache(copilotModelCacheKey, modelInfosToCache(modelInfos))
}
