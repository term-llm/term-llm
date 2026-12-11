package ollama

import (
	"context"
	"strings"

	"golang.org/x/sync/singleflight"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

var modelCacheRefresh singleflight.Group

func ollamaModelCacheKey(baseURL, apiKey string, headers map[string]string, binding proxyclient.Binding) string {
	parts := []string{"ollama-native-catalog", baseURL}
	if binding.Root != "" {
		secret, _ := proxyprofile.SplitCallerToken(binding.Token)
		parts = append(parts, "delegated", binding.Root, binding.Kind, secret)
	} else {
		parts = append(parts, "direct", apiKey)
	}
	return "ollama-v3-" + providerhttp.ScopeFingerprint(parts, headers)
}

// RefreshOllamaModelsIfStale refreshes the resolved connection's model cache
// when it is missing or stale. A failed refresh leaves stale completions usable.
func RefreshOllamaModelsIfStale(ctx context.Context, baseURL, model string, opts Options) error {
	p := New(baseURL, model, opts)
	if p.hasFreshModelCache() {
		return nil
	}
	done := modelCacheRefresh.DoChan(p.cacheKey, func() (any, error) {
		if p.hasFreshModelCache() {
			return nil, nil
		}
		_, err := p.ListModels(ctx)
		return nil, err
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-done:
		return result.Err
	}
}

func (p *Provider) hasFreshModelCache() bool {
	cached, err := cache.ReadModelCache(p.cacheKey)
	return err == nil && cache.IsCacheValid(cached) && (len(cached.ModelInfos) > 0 || len(cached.Models) > 0)
}

// GetCachedOllamaModelInfos returns the last live model metadata for a
// resolved connection without resolving credentials or performing network access.
// If the effective connection is unknown, callers should skip the lookup.
func GetCachedOllamaModelInfos(baseURL string, opts Options) []core.ModelInfo {
	return New(baseURL, "", opts).cachedModelInfos()
}

func (p *Provider) cachedModelInfos() []core.ModelInfo {
	cached, err := cache.ReadModelCache(p.cacheKey)
	if err != nil || cached == nil {
		return nil
	}
	return modelInfosFromCache(cached)
}

// CachedOllamaModelEffort resolves a live Ollama model or one of its advertised
// effort variants using endpoint-specific /api/show metadata.
func CachedOllamaModelEffort(baseURL, model string, opts Options) (base, effort string, efforts []string, ok bool) {
	return cachedModelEffort(GetCachedOllamaModelInfos(baseURL, opts), model)
}

func cachedModelEffort(infos []core.ModelInfo, model string) (base, effort string, efforts []string, ok bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", "", nil, false
	}
	for _, info := range infos {
		base = strings.TrimSpace(info.ID)
		if strings.EqualFold(model, base) && len(info.ReasoningEfforts) > 0 {
			return base, "", cloneEfforts(info.ReasoningEfforts), true
		}
	}
	for _, info := range infos {
		base = strings.TrimSpace(info.ID)
		for _, candidateEffort := range info.ReasoningEfforts {
			candidateEffort = strings.ToLower(strings.TrimSpace(candidateEffort))
			if candidateEffort != "" && strings.EqualFold(model, base+"-"+candidateEffort) {
				return base, candidateEffort, cloneEfforts(info.ReasoningEfforts), true
			}
		}
	}
	return "", "", nil, false
}

func CachedOllamaReasoningEfforts(baseURL, model string, opts Options) []string {
	_, _, efforts, ok := CachedOllamaModelEffort(baseURL, model, opts)
	if ok {
		return efforts
	}
	return nil
}

func (p *Provider) writeModelCache(models []core.ModelInfo) {
	_ = cache.WriteModelInfoCache(p.cacheKey, modelInfosToCache(models))
}
