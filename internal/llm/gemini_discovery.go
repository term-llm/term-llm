package llm

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
)

// GeminiDiscoveryScope uses the inference endpoint and resolved credential.
// The client and opaque cache key are a single snapshot; never reuse either
// across a credential or endpoint change. Picker lookups must not execute commands or unlock a vault.
func GeminiDiscoveryScope(pc config.ProviderConfig) (*gemini.Provider, string, error) {
	if config.InferProviderType("gemini", pc.Type) != config.ProviderTypeGemini {
		return nil, "", errors.New("not a Gemini provider")
	}
	if pc.ProxyBinding != "" && (pc.ProxyBinding != pc.BaseURL || pc.ResolvedAPIKey == "") {
		return nil, "", errors.New("invalid Gemini proxy binding")
	}
	if config.Cred(pc.BaseURL).IsDeferred() {
		return nil, "", errors.New("deferred Gemini discovery endpoint")
	}
	base, err := config.ResolveBaseURL("gemini.base_url", pc.BaseURL, "")
	if err != nil {
		return nil, "", err
	}
	apiKey, err := geminiDiscoveryKey(pc, base)
	if err != nil {
		return nil, "", err
	}
	if apiKey == "" {
		if base != "" {
			return nil, "", errors.New("Gemini model discovery at a custom base_url requires an explicit api_key")
		}
		return nil, "", errors.New("missing Gemini API key: configure api_key or GEMINI_API_KEY")
	}
	p := gemini.NewWithOptions(apiKey, "", gemini.Options{BaseURL: gemini.ModelsURL(base)})
	headers, err := catalogHeaders(pc, providerspec.ManagedHeaders(config.ProviderTypeGemini)...)
	if err != nil {
		return nil, "", err
	}
	if err := p.SetConfiguredHeaders(headers); err != nil {
		return nil, "", err
	}
	key := providerhttp.ScopeFingerprint([]string{"gemini-models-v2", p.BaseURL(), apiKey, pc.ProxyBinding}, headers)
	return p, "gemini-" + key, nil
}

// LiveGeminiDiscoveryScope resolves the local file-backed key supported by
// interactive web discovery. Read it afresh so rotation changes the request
// and its cache key together. Passive lookups must use GeminiDiscoveryScope.
func LiveGeminiDiscoveryScope(pc config.ProviderConfig) (*gemini.Provider, string, error) {
	if pc.ProxyBinding == "" {
		if ref := config.Cred(pc.APIKey); strings.HasPrefix(ref.Raw, "file://") {
			key, err := config.ResolveValue(ref.Raw)
			if err != nil || strings.TrimSpace(key) == "" {
				return nil, "", errors.New("could not read Gemini discovery credential")
			}
			pc.ResolvedAPIKey = key
		}
	}
	return GeminiDiscoveryScope(pc)
}

func geminiDiscoveryKey(pc config.ProviderConfig, base string) (string, error) {
	if pc.ProxyBinding != "" {
		return pc.ResolvedAPIKey, nil // bound token, not a vendor-key fallback
	}
	ref := config.Cred(pc.APIKey)
	// ResolvedAPIKey alone is not proof of an explicit key: config resolution
	// can populate it from GEMINI_API_KEY even for an empty env reference.
	if base == "" {
		ref.Env = []string{"GEMINI_API_KEY"}
	}
	if pc.ResolvedAPIKey != "" && (base == "" || ref.IsDeferred()) {
		return pc.ResolvedAPIKey, nil
	}
	if !ref.IsDeferred() {
		return ref.Resolve()
	}
	return "", errors.New("interactive Gemini discovery cannot resolve this credential source")
}

// RefreshGeminiModelsIfStale writes only complete, nonempty Gemini catalogs.
// A failed refresh leaves the last known model IDs available offline.
func RefreshGeminiModelsIfStale(ctx context.Context, pc config.ProviderConfig) error {
	p, key, err := GeminiDiscoveryScope(pc)
	if err != nil {
		return err
	}
	cached, err := cache.ReadModelCache(key)
	if err == nil && cache.IsCacheValid(cached) && len(cached.Models) > 0 {
		return nil
	}
	models, err := ListGeminiModelsForRefresh(ctx, key, p.ListModels)
	if err != nil {
		return err
	}
	return WriteGeminiCatalog(key, models)
}

// WriteGeminiCatalog saves models under the scope captured before the request.
func WriteGeminiCatalog(key string, models []core.ModelInfo) error {
	if len(models) == 0 {
		return errors.New("no Gemini models support generateContent")
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return cache.WriteModelCache(key, ids)
}

func geminiDiscoveryIDs(cfg *config.Config, provider string, pc config.ProviderConfig) []string {
	if explicit, ok := configuredCompletionModels(cfg, provider, false, pc); ok {
		return explicit
	}
	var ids []string
	if _, key, err := GeminiDiscoveryScope(pc); err == nil {
		if cached, err := cache.ReadModelCache(key); err == nil {
			ids = cached.Models
		}
	}
	if len(ids) == 0 && pc.BaseURL == "" && pc.ProxyBinding == "" {
		ids = ProviderModelIDs("gemini")
	}
	if pc.Model != "" && !slices.Contains(ids, pc.Model) {
		ids = append([]string{pc.Model}, ids...)
	}
	return ids
}
