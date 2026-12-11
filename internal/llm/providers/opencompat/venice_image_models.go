package opencompat

import (
	"slices"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/venice"
)

const (
	veniceImageCacheKey = venice.ImageCacheKey
)

// GetVeniceImageModelIDs offers cached/configured media IDs without resolving
// credentials or fetching catalogs. Explicit models --type refreshes the cache.
func GetVeniceImageModelIDs(cfg *config.Config, modelType string) []string {
	key := cachedVeniceMediaKey(cfg)
	var cached *cache.ModelCache
	if key != "" {
		cached, _ = cache.ReadModelCache(key)
	}
	var ids []string
	if cached != nil {
		for _, model := range cached.ModelInfos {
			if (model.Type == "image" || model.Type == "inpaint") && (modelType == "" || model.Type == modelType) {
				ids = append(ids, model.ID)
			}
		}
		// Older untyped cache entries are still useful for combined suggestions.
		if len(cached.ModelInfos) == 0 && modelType == "" {
			ids = append(ids, cached.Models...)
		}
	}
	if cfg != nil {
		if modelType == "" || modelType == "image" {
			ids = append(ids, cfg.Image.Venice.Model)
		}
		if modelType == "" || modelType == "inpaint" {
			ids = append(ids, cfg.Image.Venice.EditModel)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && ids[0] == "" {
		ids = ids[1:]
	}
	return ids
}

// Completion must know the entire connection without evaluating a deferred
// credential, endpoint or header. Otherwise only configured IDs are shown.
func cachedVeniceMediaKey(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	feature := cfg.Image.Venice
	ref := cfg.Image.VeniceKey()
	if ref.IsDeferred() || config.Cred(feature.BaseURL).IsDeferred() || hasDeferredVeniceHeaders(feature.Headers) {
		return ""
	}
	if pc := cfg.GetProviderConfig("venice"); pc != nil && config.InferProviderType("venice", pc.Type) == config.ProviderTypeVenice &&
		(config.Cred(pc.BaseURL).IsDeferred() || hasDeferredVeniceHeaders(pc.Headers)) {
		return ""
	}
	key, err := ref.Resolve()
	if err != nil || key == "" {
		return ""
	}
	endpoint, err := cfg.ResolveFeatureEndpoint("venice", "image.venice.base_url", feature.BaseURL, venice.BaseURL, feature.Headers)
	if err != nil {
		return ""
	}
	return venice.MediaCacheKey(venice.CatalogScope(endpoint, key))
}

func hasDeferredVeniceHeaders(headers map[string]string) bool {
	for _, value := range headers {
		if config.Cred(value).IsDeferred() {
			return true
		}
	}
	return false
}
