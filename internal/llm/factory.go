package llm

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/debug"
	"github.com/term-llm/term-llm/internal/llm/factory"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

func removedProviderError(name string) error {
	if name == "gemini-cli" {
		return fmt.Errorf("provider %q is no longer supported; use provider %q with GEMINI_API_KEY", name, "gemini")
	}
	return nil
}

// ProviderUnavailableError reports providers that cannot be created: removed
// ones, ones disabled with providers.<name>.enabled: false, and ones that
// provider_discovery does not enable.
func ProviderUnavailableError(cfg *config.Config, name string) error {
	if err := removedProviderError(name); err != nil {
		return err
	}
	if cfg.ProviderDisabled(name) {
		return fmt.Errorf("provider %q is disabled in config (providers.%s.enabled: false)", name, name)
	}
	return cfg.ProviderNotEnabledError(name)
}

// ParseProviderModel parses "provider:model" or just "provider" from a flag value.
// Returns (provider, model, error). Model will be empty if not specified.
// For the new config format, we validate against configured providers or built-in types.
func ParseProviderModel(s string, cfg *config.Config) (string, string, error) {
	parts := strings.SplitN(s, ":", 2)
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return "", "", fmt.Errorf("invalid provider format: %q", s)
	}
	provider := strings.TrimSpace(parts[0])
	if err := removedProviderError(provider); err != nil {
		return "", "", err
	}
	model := ""
	if len(parts) == 2 {
		model = strings.TrimSpace(parts[1])
	}

	// Exact names take precedence over effort profiles (e.g. claude-bin).
	if _, builtin := config.BuiltinProvider(provider); builtin || provider == "debug" {
		return provider, model, nil
	}
	if cfg != nil {
		if _, ok := cfg.Providers[provider]; ok {
			return provider, model, nil
		}
		if len(parts) == 1 {
			if baseProvider, baseModel, effort, configured, supported := parseConfiguredProviderEffort(provider, cfg); configured {
				if !supported {
					return "", "", fmt.Errorf("provider %q does not support reasoning effort %q", baseProvider, effort)
				}
				return baseProvider, baseModel + "-" + effort, nil
			}
			// Profiles without declared capabilities retain the standard effort suffixes.
			if i := strings.LastIndexByte(provider, '-'); i >= 0 {
				name := provider[:i]
				_, effort := opencompat.ParseModelEffort(strings.ToLower(provider[i:]))
				if pc, ok := cfg.Providers[name]; ok && effort != "" {
					base, _ := opencompat.ParseModelEffort(strings.TrimSpace(pc.Model))
					if base == "" {
						return "", "", fmt.Errorf("provider %q has no configured model for effort suffix %q", name, effort)
					}
					return name, base + "-" + effort, nil
				}
			}
		}
	}

	return "", "", fmt.Errorf("unknown provider: %s", provider)
}

// parseConfiguredProviderEffort selects the longest exact provider prefix before
// interpreting its suffix; a shorter profile's capabilities are irrelevant.
func parseConfiguredProviderEffort(value string, cfg *config.Config) (provider, model, effort string, configured, supported bool) {
	if cfg == nil {
		return
	}
	for name := range cfg.Providers {
		if len(name) > len(provider) && strings.HasPrefix(value, name+"-") {
			provider = name
		}
	}
	if provider == "" {
		return
	}
	pc := cfg.Providers[provider]
	model = strings.TrimSpace(pc.Model)
	effort = strings.ToLower(value[len(provider)+1:])
	if entry, ok := config.ModelConfigForProviderModel(cfg, provider, model); ok && len(entry.ReasoningEfforts) > 0 {
		model = trimDeclaredModelEffort(model, entry)
		supported = effort != "" && model != "" && slices.ContainsFunc(entry.ReasoningEfforts, func(declared string) bool {
			return strings.EqualFold(strings.TrimSpace(declared), effort)
		})
		return provider, model, effort, true, supported
	}
	if config.InferProviderType(provider, pc.Type) == config.ProviderTypeGemini {
		base, levels := geminiProfileEfforts(cfg, provider, model)
		return provider, base, effort, true, slices.Contains(levels, effort)
	}
	return "", "", "", false, false
}

func trimDeclaredModelEffort(model string, entry config.ProviderModelConfig) string {
	model = strings.TrimSpace(model)
	for _, name := range []string{entry.ID, entry.Alias} {
		if strings.EqualFold(model, strings.TrimSpace(name)) {
			return model
		}
	}
	efforts := append([]string(nil), entry.ReasoningEfforts...)
	sort.SliceStable(efforts, func(i, j int) bool {
		return len(strings.TrimSpace(efforts[i])) > len(strings.TrimSpace(efforts[j]))
	})
	for _, effort := range efforts {
		effort = strings.TrimSpace(effort)
		if effort != "" && strings.HasSuffix(strings.ToLower(model), "-"+strings.ToLower(effort)) {
			return model[:len(model)-len(effort)-1]
		}
	}
	return model
}

// NewProvider creates a new LLM provider based on the config.
// Providers are wrapped with automatic retry for rate limits (429) and transient errors.
func NewProvider(cfg *config.Config) (core.Provider, error) {
	return NewProviderByName(cfg, cfg.DefaultProvider, "")
}

// NewProviderByName creates a provider by name from the config, with an optional model override.
// This is useful for per-command provider overrides.
// A built-in provider without a providers.<name> block runs with an empty one.
func NewProviderByName(cfg *config.Config, name string, model string) (core.Provider, error) {
	provider, err := newNamedProvider(cfg, name, model, factoryOptions())
	if err != nil {
		return nil, err
	}
	return wrapWithProviderModelPolicy(cfg, name, model, provider, DefaultRetryConfig()), nil
}

// ErrSignInRequired is returned by NewProviderWithoutLogin.
var ErrSignInRequired = rp.ErrSignInRequired

// NewProviderWithoutLogin is NewProviderByName for callers that must not start
// an interactive login.
func NewProviderWithoutLogin(cfg *config.Config, name string, model string) (core.Provider, error) {
	opts := factoryOptions()
	opts.NoLogin = true
	provider, err := newNamedProvider(cfg, name, model, opts)
	if err != nil {
		return nil, err
	}
	return wrapWithProviderModelPolicy(cfg, name, model, provider, DefaultRetryConfig()), nil
}

// newNamedProvider creates provider name without the retry wrapper.
func newNamedProvider(cfg *config.Config, name string, model string, opts factory.Options) (core.Provider, error) {
	if err := ProviderUnavailableError(cfg, name); err != nil {
		return nil, err
	}
	if providerModelsRestricted(cfg, name) {
		RefreshChatGPTSpeedModelCatalog(context.Background(), cfg, name, model)
	}
	if err := CheckProviderModelAllowed(cfg, name, model); err != nil {
		return nil, err
	}
	if name == "debug" {
		if model == "" {
			model = cfg.Providers["debug"].Model
		}
		return debug.NewDebugProvider(model), nil
	}
	providerCfg, err := resolvedProviderConfig(cfg, name)
	if err != nil {
		return nil, err
	}
	if model != "" {
		providerCfg.Model = model
	}
	return factory.Create(name, &providerCfg, opts)
}

// resolvedProviderConfig returns provider name's config with credentials
// resolved. A built-in provider without a providers.<name> block gets an empty
// one, so its API key comes from the registry environment variable.
func resolvedProviderConfig(cfg *config.Config, name string) (config.ProviderConfig, error) {
	if _, ok := cfg.Providers[name]; ok {
		if err := cfg.ResolveProviderCredentials(name); err != nil {
			return config.ProviderConfig{}, fmt.Errorf("provider %q: %w", name, err)
		}
		return cfg.Providers[name], nil
	}
	spec, ok := config.BuiltinProvider(name)
	if !ok {
		return config.ProviderConfig{}, fmt.Errorf("provider %q not configured", name)
	}
	providerCfg := config.ProviderConfig{Type: spec.Type}
	if err := providerCfg.ResolveCredentials(name); err != nil {
		return config.ProviderConfig{}, fmt.Errorf("provider %q: %w", name, err)
	}
	return providerCfg, nil
}

// NewProviderByNameNoRetry creates the same provider as NewProviderByName but
// disables automatic retries while retaining provider model restrictions. It is
// intended for controlled callers such as benchmarks where an implicit retry
// would hide attempt boundaries and could reuse a now-cacheable payload.
// Restricted providers retain a request-admission wrapper with one attempt;
// unrestricted providers return the underlying adapter.
func NewProviderByNameNoRetry(cfg *config.Config, name string, model string) (core.Provider, error) {
	provider, err := newNamedProvider(cfg, name, model, factoryOptions())
	if err != nil {
		return nil, err
	}
	if len(cfg.Providers[name].AllowedModels) == 0 {
		return provider, nil
	}
	return wrapWithProviderModelPolicy(cfg, name, model, provider, RetryConfig{MaxAttempts: 1}), nil
}

// ResolveFastTarget resolves the provider and lightweight model for background
// work on behalf of the named provider. A model is only ever paired with the
// provider it was configured or defined for. Resolution order:
//  1. providers.<name>.fast_model, sent to fast_provider when set, else <name>
//  2. the redirect target's own fast_model, or its built-in default
//  3. the built-in default fast model when <name> runs on its stock endpoint
//  4. the same resolution (steps 1–3) for the configured default provider
//
// Custom endpoints (for example type: openai with a base_url) never inherit a
// built-in fast model, because that endpoint is unlikely to serve it.
func ResolveFastTarget(cfg *config.Config, name string) (string, string, bool) {
	if cfg == nil {
		return "", "", false
	}
	name = strings.TrimSpace(name)
	if target, model, ok := ownFastTarget(cfg, name); ok {
		return target, model, true
	}
	if fallback := cfg.GuardianDefaultProvider(); fallback != "" && fallback != name {
		return ownFastTarget(cfg, fallback)
	}
	return "", "", false
}

// ownFastTarget resolves a fast target without falling back to another provider.
func ownFastTarget(cfg *config.Config, name string) (string, string, bool) {
	if name == "" {
		return "", "", false
	}
	target := name
	if pc, ok := cfg.Providers[name]; ok {
		if fastProvider := strings.TrimSpace(pc.FastProvider); fastProvider != "" {
			target = fastProvider
		}
		if model := strings.TrimSpace(pc.FastModel); model != "" {
			return target, model, true
		}
	}
	model := BuiltinFastModel(cfg, target)
	if target != name {
		model = FastProviderModel(cfg, target)
	}
	if model != "" {
		return target, model, true
	}
	return "", "", false
}

// FastProviderModel returns the fast model of a provider named by another's
// fast_provider: its own fast_model, else its built-in default. Redirects are
// not followed further.
func FastProviderModel(cfg *config.Config, target string) string {
	if pc, ok := cfg.Providers[target]; ok && strings.TrimSpace(pc.FastProvider) == "" {
		if model := strings.TrimSpace(pc.FastModel); model != "" {
			return model
		}
	}
	return BuiltinFastModel(cfg, target)
}

// BuiltinFastModel returns the built-in default fast model for the named
// provider when it talks to its provider type's stock endpoint. Providers with
// a custom base_url or url get no default: the built-in model belongs to a
// different service.
func BuiltinFastModel(cfg *config.Config, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	var pc config.ProviderConfig
	if cfg != nil {
		pc = cfg.Providers[name]
	}
	providerType := config.InferProviderType(name, pc.Type)
	if strings.TrimSpace(pc.URL) != "" {
		return ""
	}
	if baseURL := strings.TrimSpace(pc.BaseURL); baseURL != "" {
		stock, _ := config.DefaultProviderValue(string(providerType), "base_url")
		if stockURL, _ := stock.(string); strings.TrimRight(baseURL, "/") != strings.TrimRight(stockURL, "/") {
			return ""
		}
	}
	return ProviderFastModels[string(providerType)]
}

// NewFastProvider creates the provider chosen by ResolveFastTarget.
// Returns nil, nil if no fast model can be resolved.
func NewFastProvider(cfg *config.Config, name string) (core.Provider, error) {
	target, model, ok := ResolveFastTarget(cfg, name)
	if !ok {
		return nil, nil
	}
	return NewProviderByName(cfg, target, model)
}

// factoryOptions injects root-only hooks into the leaf factory. It reads
// defaultHTTPClient at call time so replacements are honoured.
func factoryOptions() factory.Options {
	return factory.Options{
		FileUploadPolicyOverride: FileUploadPolicyOverrideForProviderConfig,
		HTTPClient:               defaultHTTPClient,
		ClampOutputTokens:        ClampOutputTokens,
	}
}
