package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/factory"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/ollama"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"golang.org/x/sync/singleflight"
)

// ModelLister lists the provider's available models.
type ModelLister interface {
	ListModels(context.Context) ([]core.ModelInfo, error)
}

// catalogHeaders expands only non-deferred references, without mutating the
// profile. A private scope is unknown until all its effective inputs are known.
func catalogHeaders(pc config.ProviderConfig, reserved ...string) (map[string]string, error) {
	headers, err := providerhttp.NormalizeHeaders(pc.Headers, reserved...)
	if err != nil || pc.HeadersResolved() {
		return headers, err
	}
	for key, value := range headers {
		ref := config.Cred(value)
		if ref.IsDeferred() {
			return nil, errors.New("configured catalog headers are unresolved")
		}
		headers[key], err = ref.Resolve()
		if err != nil {
			return nil, err
		}
	}
	return providerhttp.NormalizeHeaders(headers, reserved...)
}

func usesCompatibleCatalogRoot(kind config.ProviderType) bool {
	return kind == config.ProviderTypeOpenAICompat || kind == config.ProviderTypeVLLM
}

// CatalogRequiresBaseURL reports whether the provider has no catalog root.
// An exact chat URL does not authorize a request to any /models endpoint.
func CatalogRequiresBaseURL(provider string, pc config.ProviderConfig) bool {
	return usesCompatibleCatalogRoot(config.InferProviderType(provider, pc.Type)) && strings.TrimSpace(pc.BaseURL) == ""
}

// ResolveModelDiscoveryConfig snapshots the catalog connection without
// running commands, reading secret files, or unlocking vaults. The caller may
// also pass an already-resolved config from an explicitly requested listing.
func ResolveModelDiscoveryConfig(provider string, pc config.ProviderConfig) (config.ProviderConfig, error) {
	pc.Type = config.InferProviderType(provider, pc.Type)
	if CatalogRequiresBaseURL(provider, pc) {
		return pc, fmt.Errorf("provider %q requires base_url to list models", provider)
	}
	if pc.ProxyBinding != "" {
		if err := pc.ResolveCredentials(provider); err != nil {
			return pc, err
		}
		_, bound := proxyclient.Lookup(pc.BaseURL)
		if pc.ProxyBinding != pc.BaseURL || pc.ResolvedAPIKey == "" && !bound {
			return pc, errors.New("invalid model discovery proxy binding")
		}
		pc.Headers = nil
	}
	if config.Cred(pc.BaseURL).IsDeferred() {
		return pc, errors.New("configured catalog root is unresolved")
	}
	fallback := ""
	if pc.Type == config.ProviderTypeAnthropic {
		fallback = os.Getenv("ANTHROPIC_BASE_URL")
	}
	base, err := config.ResolveBaseURL("base_url", pc.BaseURL, fallback)
	if err != nil {
		return pc, err
	}
	pc.BaseURL = base
	if _, delegated := proxyclient.Lookup(base); delegated {
		pc.Headers = nil
	}
	pc.Headers, err = catalogHeaders(pc, providerspec.ManagedHeaders(pc.Type)...)
	if err != nil {
		return pc, err
	}
	pc.ResolvedAPIKey, err = catalogAPIKey(provider, pc)
	if err != nil {
		return pc, err
	}
	switch pc.Type {
	case config.ProviderTypeOpenAI:
		endpoint := pc.OpenAIEndpoint()
		pc.BaseURL, pc.Headers = endpoint.BaseURL, endpoint.Headers
	case config.ProviderTypeOpenRouter:
		pc.AppURL = catalogOptionalValue(pc.AppURL)
		pc.AppTitle = catalogOptionalValue(pc.AppTitle)
	}
	return pc, nil
}

func catalogOptionalValue(raw string) string {
	ref := config.Cred(raw)
	if ref.IsDeferred() {
		return ""
	}
	value, _ := ref.Resolve()
	return value
}

func catalogAPIKey(provider string, pc config.ProviderConfig) (string, error) {
	if pc.Type == config.ProviderTypeAnthropic && pc.Credentials == "env" && pc.ProxyBinding == "" {
		return strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")), nil
	}
	if pc.ResolvedAPIKey != "" {
		return pc.ResolvedAPIKey, nil
	}
	ref := config.Cred(pc.APIKey)
	if ref.IsDeferred() {
		return "", errors.New("configured catalog credential is unresolved")
	}
	if usesCompatibleCatalogRoot(pc.Type) && provider != "" {
		ref.Env = []string{strings.ToUpper(provider) + "_API_KEY"}
	} else if spec, ok := providerspec.ByType(pc.Type); ok && spec.APIKeyEnv != "" {
		ref.Env = []string{spec.APIKeyEnv}
	}
	return ref.Resolve()
}

// UsesEndpointModelCatalog reports whether discovery is scoped to a private
// connection rather than a curated list or the unmodified public API.
func UsesEndpointModelCatalog(provider string, pc config.ProviderConfig) bool {
	custom := strings.TrimSpace(pc.BaseURL) != "" || pc.ProxyBinding != "" || len(pc.Headers) > 0
	switch config.InferProviderType(provider, pc.Type) {
	case config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM:
		return true
	case config.ProviderTypeOpenAI:
		return pc.ProxyBinding != "" || !usesPublicCatalogRoot(pc.BaseURL, os.Getenv(openaiapi.EnvBaseURL), openaiapi.DefaultBaseURL)
	case config.ProviderTypeAnthropic:
		return pc.ProxyBinding != "" || !usesPublicCatalogRoot(pc.BaseURL, os.Getenv("ANTHROPIC_BASE_URL"), "https://api.anthropic.com")
	case config.ProviderTypeOpenRouter:
		return pc.ProxyBinding != "" || len(pc.Headers) != 0 || !usesPublicCatalogRoot(pc.BaseURL, "", "https://openrouter.ai/api/v1")
	case config.ProviderTypeVenice, config.ProviderTypeZen,
		config.ProviderTypeXAI, config.ProviderTypeNearAI, config.ProviderTypeSambaNova, providerspec.TypeObscurify, providerspec.TypeHopscotch:
		return custom
	case config.ProviderTypeOpenCodeGo:
		// The headerless native OpenCode Go path has its own endpoint/key
		// scoped metadata cache. Delegated routes use their /models list.
		return pc.ProxyBinding != "" || len(pc.Headers) > 0
	default:
		return false
	}
}

func usesPublicCatalogRoot(raw, env, public string) bool {
	if config.Cred(raw).IsDeferred() {
		return false
	}
	base, err := config.ResolveBaseURL("base_url", raw, env)
	return err == nil && (base == "" || providerhttp.SameRoot(base, public))
}

// UsesScopedEndpointCatalog includes native authenticated catalogs whose
// default hosts are public but whose live responses are scoped by credential.
func UsesScopedEndpointCatalog(provider string, pc config.ProviderConfig) bool {
	switch config.InferProviderType(provider, pc.Type) {
	case config.ProviderTypeOpenRouter, config.ProviderTypeVenice:
		return true
	case config.ProviderTypeOpenAI:
		return len(pc.Headers) != 0 || len(pc.OpenAIEndpoint().Headers) != 0 || UsesEndpointModelCatalog(provider, pc)
	case config.ProviderTypeAnthropic:
		return len(pc.Headers) != 0 || !anthropic.AnthropicUsesPublicCatalog(pc) || UsesEndpointModelCatalog(provider, pc)
	default:
		return UsesEndpointModelCatalog(provider, pc)
	}
}

// endpointModelCacheKey uses the same endpoint normalization as the lister.
// The provider name isn't part of the scope: aliases can share an identical
// connection, but type, endpoint, auth and extras must all match.
func endpointModelCacheKey(pc config.ProviderConfig) string {
	base := pc.BaseURL
	if usesCompatibleCatalogRoot(pc.Type) {
		base = opencompat.NewOpenAICompatProvider(base, "", "", "").BaseURL()
	}
	parts := []string{"endpoint-models-v2", string(pc.Type), base, pc.ResolvedAPIKey, pc.ProxyBinding}
	if pc.Type == config.ProviderTypeOpenRouter {
		parts = append(parts, pc.AppURL, pc.AppTitle)
	}
	if binding, ok := proxyclient.Lookup(base); ok {
		parts = append(parts, binding.Root, binding.Kind, binding.Token)
	}
	return "endpoint-" + providerhttp.ScopeFingerprint(parts, pc.Headers)
}

// NewEndpointModelLister shares the chat factory where it has the same catalog
// semantics. Optional-key/public catalogs retain their native constructors.
// Explicit listings and completion refresh capture the same cache scope.
func NewEndpointModelLister(provider string, pc config.ProviderConfig) (ModelLister, error) {
	pc, err := ResolveModelDiscoveryConfig(provider, pc)
	if err != nil {
		return nil, err
	}
	lister, err := newNativeEndpointModelLister(provider, catalogFactoryConfig(pc))
	if err != nil || !UsesScopedEndpointCatalog(provider, pc) {
		return lister, err
	}
	return scopedEndpointLister{lister, endpointModelCacheKey(pc)}, nil
}

func newNativeEndpointModelLister(provider string, pc config.ProviderConfig) (ModelLister, error) {
	switch pc.Type {
	case config.ProviderTypeAnthropic:
		if pc.Credentials == "env" && pc.ResolvedAPIKey != "" {
			pc.Credentials = "api_key" // Pin the credential already captured for this scope.
		}
		return anthropic.NewAnthropicProviderWithOptions(pc.ResolvedAPIKey, pc.Model, pc.Credentials,
			anthropic.AnthropicProviderOptions{BaseURL: pc.BaseURL, Headers: pc.Headers})
	case config.ProviderTypeOpenAI:
		if pc.ResolvedAPIKey == "" {
			return nil, errors.New("OpenAI API key not configured. Set OPENAI_API_KEY or configure api_key")
		}
		return responsesproviders.NewOpenAIProviderWithOptions(pc.ResolvedAPIKey, pc.Model, responsesproviders.OpenAIProviderOptions{
			ProviderName: provider, Endpoint: openaiapi.Endpoint{BaseURL: pc.BaseURL, Headers: pc.Headers},
		}), nil
	case config.ProviderTypeOllama:
		return ollama.New(pc.BaseURL, pc.Model, OllamaDiscoveryOptions(pc)), nil
	case config.ProviderTypeNearAI:
		p := opencompat.NewNearAIProvider(pc.ResolvedAPIKey, pc.Model)
		p.SetBaseURL(pc.BaseURL)
		return p, factory.ConfigureHeaders(p, pc.Headers)
	case config.ProviderTypeZen:
		p := responsesproviders.NewZenProvider(pc.ResolvedAPIKey, pc.Model)
		p.SetBaseURL(pc.BaseURL)
		return p, factory.ConfigureHeaders(p, pc.Headers)
	case config.ProviderTypeOpenCodeGo:
		p := responsesproviders.NewOpenCodeGoProviderWithBaseURL(pc.ResolvedAPIKey, pc.Model, pc.BaseURL)
		return p, factory.ConfigureHeaders(p, pc.Headers)
	case providerspec.TypeObscurify:
		p := opencompat.NewObscurifyProvider(pc.ResolvedAPIKey, pc.Model)
		p.SetBaseURL(pc.BaseURL)
		return p, factory.ConfigureHeaders(p, pc.Headers)
	case providerspec.TypeHopscotch:
		p := opencompat.NewHopscotchProvider(pc.ResolvedAPIKey, pc.Model)
		p.SetBaseURL(pc.BaseURL)
		return p, factory.ConfigureHeaders(p, pc.Headers)
	}
	// The headers already contain wire values. Do not pass them through the
	// inference factory's config resolver again.
	headers := pc.Headers
	pc.Headers = nil
	p, err := factory.Create(provider, &pc, factory.Options{})
	if err != nil {
		return nil, err
	}
	lister, ok := p.(ModelLister)
	if !ok {
		return nil, fmt.Errorf("provider %q does not support model listing", provider)
	}
	return lister, factory.ConfigureHeaders(p, headers)
}

type scopedEndpointLister struct {
	ModelLister
	key string
}

func (l scopedEndpointLister) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	models, err := l.ModelLister.ListModels(ctx)
	if err == nil {
		writeEndpointCatalog(l.key, models)
	}
	return models, err
}

var endpointCatalogRefresh singleflight.Group

// RefreshEndpointModelsIfStale refreshes the endpoint-specific model cache
// when it is missing or stale. A failed refresh leaves stale entries usable.
func RefreshEndpointModelsIfStale(ctx context.Context, pc config.ProviderConfig) error {
	return RefreshProviderEndpointModelsIfStale(ctx, endpointModelProviderName(pc), pc)
}

// RefreshProviderEndpointModelsIfStale retains the selected profile name when
// deriving provider-specific environment fallbacks.
func RefreshProviderEndpointModelsIfStale(ctx context.Context, provider string, pc config.ProviderConfig) error {
	pc, err := ResolveModelDiscoveryConfig(provider, pc)
	if err != nil {
		return err
	}
	key := endpointModelCacheKey(pc)
	result := endpointCatalogRefresh.DoChan(key, func() (any, error) {
		cached, err := cache.ReadModelCache(key)
		if err == nil && cache.IsCacheValid(cached) && (len(cached.ModelInfos) > 0 || len(cached.Models) > 0) {
			return nil, nil
		}
		// Only carry resolved catalog fields to the inference factory: a
		// lazy chat URL or CLI environment is unrelated to a catalog read.
		lister, err := newNativeEndpointModelLister(provider, catalogFactoryConfig(pc))
		if err != nil {
			return nil, err
		}
		_, err = (scopedEndpointLister{lister, key}).ListModels(ctx)
		return nil, err
	})
	select {
	case result := <-result:
		return result.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CachedEndpointModelInfos returns the last successful catalog in the
// selected connection's scope, without networking or secret resolution.
func CachedEndpointModelInfos(provider string, pc config.ProviderConfig) []core.ModelInfo {
	pc, err := ResolveModelDiscoveryConfig(provider, pc)
	if err != nil {
		return nil
	}
	cached, err := cache.ReadModelCache(endpointModelCacheKey(pc))
	if err != nil {
		return nil
	}
	return opencompat.ModelInfosFromCache(cached)
}

// GetCachedEndpointModels is the ID-only form for already typed configs.
func GetCachedEndpointModels(pc config.ProviderConfig) []string {
	return delegatedModelIDs(CachedEndpointModelInfos(endpointModelProviderName(pc), pc), "")
}

func endpointModelProviderName(pc config.ProviderConfig) string {
	if pc.Type == "" {
		return "openai"
	}
	return string(pc.Type)
}

// RefreshEndpointCacheSync stores models fetched with the supplied connection.
// Callers making the request should prefer NewEndpointModelLister, which
// captures the key before making the request rather than resolving it twice.
func RefreshEndpointCacheSync(pc config.ProviderConfig, models []core.ModelInfo) {
	if pc, err := ResolveModelDiscoveryConfig(endpointModelProviderName(pc), pc); err == nil {
		writeEndpointCatalog(endpointModelCacheKey(pc), models)
	}
}

func catalogFactoryConfig(pc config.ProviderConfig) config.ProviderConfig {
	return config.ProviderConfig{
		Type: pc.Type, Model: pc.Model, BaseURL: pc.BaseURL, ResolvedAPIKey: pc.ResolvedAPIKey,
		ProxyBinding: pc.ProxyBinding, Headers: pc.Headers, Credentials: pc.Credentials,
		AppURL: pc.AppURL, AppTitle: pc.AppTitle,
	}
}

func writeEndpointCatalog(key string, models []core.ModelInfo) {
	if len(models) > 0 {
		_ = cache.WriteModelInfoCache(key, opencompat.ModelInfosToCache(models))
	}
}
