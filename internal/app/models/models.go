package models

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
	"github.com/term-llm/term-llm/internal/llm/providers/ollama"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/providerspec"
)

// Options holds model-listing flags and the application's config loader.
type Options struct {
	Type       string
	Provider   string
	JSON       bool
	Refresh    bool
	Stale      bool
	LoadConfig func() (*config.Config, error)
}

// ModelLister is an interface for providers that can list available models
type ModelLister interface {
	ListModels(ctx context.Context) ([]core.ModelInfo, error)
}

// supportsModelListing reports whether providerType can list models upstream:
// built-ins per the provider registry, plus generic OpenAI-compatible servers.
func supportsModelListing(providerType config.ProviderType) bool {
	if providerType == config.ProviderTypeOpenAICompat {
		return true
	}
	spec, ok := config.BuiltinProviderOfType(providerType)
	return ok && spec.ListModels
}

func SupportedModelListProviderTypes() []string {
	types := []string{string(config.ProviderTypeOpenAICompat)}
	for _, spec := range config.BuiltinProviders() {
		if spec.ListModels {
			types = append(types, string(spec.Type))
		}
	}
	sort.Strings(types)
	return types
}

func (o *Options) Run(cmd *cobra.Command, args []string) error {
	load := o.LoadConfig
	if load == nil {
		load = config.Load
	}
	cfg, err := load()
	if err != nil {
		return err
	}

	if o.Type != "" {
		return o.runMedia(cmd, cfg)
	}

	// Determine which provider to query
	providerName := o.Provider
	if providerName == "" {
		providerName = cfg.DefaultProvider
	}
	if err := llm.ProviderUnavailableError(cfg, providerName); err != nil {
		return err
	}

	// Get provider config - handle built-in providers that may not be explicitly configured
	providerCfg, configured := cfg.Providers[providerName]
	if configured && !o.Stale {
		if err := cfg.ResolveProviderCredentials(providerName); err != nil {
			return fmt.Errorf("provider %q: %w", providerName, err)
		}
		providerCfg = cfg.Providers[providerName]
		if err := providerCfg.ResolveForInference(); err != nil {
			return fmt.Errorf("provider %q: %w", providerName, err)
		}
	}

	providerType := config.InferProviderType(providerName, providerCfg.Type)
	if err := config.ValidateProviderCompatibility(providerName, &providerCfg); err != nil {
		return err
	}

	if o.Refresh && providerType != config.ProviderTypeChatGPT {
		return fmt.Errorf("--refresh is only supported for ChatGPT model listings")
	}

	if o.Stale {
		return o.runStale(cfg, providerName, providerType)
	}

	handled, err := handleUnsupportedModelListProvider(cfg, providerName, providerType, configured, o.JSON)
	if handled {
		return err
	}

	lister, err := newModelLister(providerName, providerType, providerCfg, configured)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), modelListTimeout(providerType))
	defer cancel()

	var models []core.ModelInfo
	if o.Refresh {
		models, err = lister.(interface {
			RefreshModelsForProvider(context.Context, string) ([]core.ModelInfo, error)
		}).RefreshModelsForProvider(ctx, providerName)
	} else if scoped, ok := lister.(interface {
		ListModelsForProvider(context.Context, string) ([]core.ModelInfo, error)
	}); ok {
		models, err = scoped.ListModelsForProvider(ctx, providerName)
	} else {
		models, err = lister.ListModels(ctx)
	}
	if err == nil {
		refreshModelListCaches(providerName, providerCfg, models)
	}
	if err != nil {
		// Provide helpful error messages for common issues
		if strings.Contains(err.Error(), "connection refused") {
			return fmt.Errorf("cannot connect to %s server.\n"+
				"Make sure the server is running and accessible.\n\n"+
				"For Ollama: run 'ollama serve'\n"+
				"For LM Studio: start LM Studio and enable the server", providerName)
		}
		return fmt.Errorf("failed to list models: %w", err)
	}
	return o.writeModels(cfg, providerName, providerType, models)
}

func (o *Options) runStale(cfg *config.Config, providerName string, providerType config.ProviderType) error {
	if providerType != config.ProviderTypeGemini {
		return fmt.Errorf("--stale is only supported for Gemini model listings")
	}
	ids := llm.ModelIDsForConfiguredProvider(cfg, providerName)
	if len(ids) == 0 {
		return fmt.Errorf("no local Gemini models for %s; run without --stale to query the models API", providerName)
	}
	models := make([]core.ModelInfo, 0, len(ids))
	for _, id := range ids {
		models = append(models, core.ModelInfo{ID: id, InputPrice: -1, OutputPrice: -1, ReasoningEfforts: gemini.ReasoningEfforts(id)})
	}
	fmt.Fprintln(os.Stderr, "Using local Gemini discovery (configured, cached, or built-in IDs); availability not verified.")
	return o.writeModels(cfg, providerName, providerType, models)
}

func (o *Options) writeModels(cfg *config.Config, providerName string, providerType config.ProviderType, models []core.ModelInfo) error {
	models = llm.ProviderModelsForDiscovery(cfg, providerName, models)

	if len(models) == 0 {
		fmt.Println("No models found.")
		return nil
	}

	if o.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(models)
	}

	return printModelList(providerName, providerType, models)
}

func handleUnsupportedModelListProvider(cfg *config.Config, providerName string, providerType config.ProviderType, configured, jsonOutput bool) (bool, error) {
	if supportsModelListing(providerType) {
		return false, nil
	}

	staticModels := llm.ProviderModelIDsForDiscovery(cfg, providerName, llm.ResolveProviderModelIDs(providerName))
	if len(staticModels) > 0 {
		return true, printStaticModels(providerName, staticModels, jsonOutput)
	}
	if !configured {
		return true, fmt.Errorf("provider '%s' is not configured", providerName)
	}
	return true, fmt.Errorf("provider '%s' (type: %s) does not support model listing.\n"+
		"Model listing is supported for: %s", providerName, providerType, strings.Join(SupportedModelListProviderTypes(), ", "))
}

type modelListerConstructor func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error)

// modelListerConstructors binds model listing behavior to registry listing kinds.
var modelListerConstructors = map[providerspec.ModelListing]modelListerConstructor{
	providerspec.ModelListingAnthropic: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newAnthropicModelLister(providerCfg)
	},
	providerspec.ModelListingAPIKey: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newAPIKeyModelLister(providerType, providerCfg)
	},
	providerspec.ModelListingChatGPT: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newChatGPTModelLister(providerCfg.Model, providerCfg.BaseURL)
	},
	providerspec.ModelListingCopilot: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newCopilotModelLister(providerCfg.Model, configured, providerCfg.BaseURL)
	},
	providerspec.ModelListingCursorBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return clibin.NewCursorBinProvider(providerCfg.Model, providerCfg.Env), nil
	},
	providerspec.ModelListingGrokBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return clibin.NewGrokBinProvider(providerCfg.Model, providerCfg.Env), nil
	},
	providerspec.ModelListingAgyBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return clibin.NewAgyBinProvider(providerCfg.Model, providerCfg.Env), nil
	},
	providerspec.ModelListingClaudeBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		lister := liveCLIBinModelLister{list: clibin.NewClaudeBinProvider(providerCfg.Model, providerCfg.Env).ListModels, providerName: providerName}
		if root := clibin.ClaudeBinProxyRoot(providerCfg.Env); root != "" {
			lister.cached = func() []core.ModelInfo {
				models, _, _ := clibin.CachedDelegatedClaudeBinModels(root)
				return models
			}
		}
		return lister, nil
	},
	providerspec.ModelListingVibeBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return liveCLIBinModelLister{list: clibin.NewVibeBinProvider(providerCfg.Model, providerCfg.Env).ListModels, providerName: providerName}, nil
	},
	providerspec.ModelListingCompatible: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newOpenAICompatibleModelLister(providerName, providerCfg)
	},
	providerspec.ModelListingOllama: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return ollama.New(providerCfg.BaseURL, providerCfg.Model, ollama.Options{}), nil
	},
	providerspec.ModelListingZen: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		p := responsesproviders.NewZenProvider(providerCfg.ResolvedAPIKey, "")
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	providerspec.ModelListingOpenCodeGo: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		apiKey := modelListAPIKey(providerCfg.ResolvedAPIKey, "OPENCODE_API_KEY")
		// The Go model and metadata endpoints are public; a key is required only
		// when the returned provider is used for inference.
		return responsesproviders.NewOpenCodeGoProviderWithBaseURL(apiKey, providerCfg.Model, providerCfg.BaseURL), nil
	},
	providerspec.ModelListingGrok: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return newGrokModelLister(providerCfg.Model, providerCfg.BaseURL)
	},
	providerspec.ModelListingNearAI: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		apiKey := modelListAPIKey(providerCfg.ResolvedAPIKey, "NEARAI_API_KEY")
		p := opencompat.NewNearAIProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
}

func newModelLister(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
	if providerCfg.BaseURL != "" {
		base, err := config.ResolveBaseURL("providers."+providerName+".base_url", providerCfg.BaseURL, "")
		if err != nil {
			return nil, err
		}
		providerCfg.BaseURL = base
	}
	spec, registered := providerspec.ByType(providerType)
	if !registered {
		return nil, nil
	}
	constructor, ok := modelListerConstructors[spec.ModelListing]
	if !ok {
		return nil, nil
	}
	return constructor(providerName, providerType, providerCfg, configured)
}

func newAnthropicModelLister(providerCfg config.ProviderConfig) (ModelLister, error) {
	provider, err := anthropic.NewAnthropicProviderWithOptions(providerCfg.ResolvedAPIKey, providerCfg.Model, providerCfg.Credentials, anthropic.AnthropicProviderOptions{BaseURL: providerCfg.BaseURL, Headers: providerCfg.Headers})
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	return provider, nil
}

// liveCLIBinModelLister asks a companion CLI (claude-bin, vibe-bin) for its
// live catalog and falls back to the last cached or curated list when the CLI
// is missing or cannot answer.
type liveCLIBinModelLister struct {
	list         func(context.Context) ([]core.ModelInfo, error)
	providerName string
	cached       func() []core.ModelInfo
}

func (l liveCLIBinModelLister) ListModels(ctx context.Context) ([]core.ModelInfo, error) {
	models, err := l.list(ctx)
	if err == nil {
		return models, nil
	}
	if l.cached != nil {
		if models := l.cached(); len(models) > 0 {
			fmt.Fprintf(os.Stderr, "Warning: %v; showing the last known model list\n\n", err)
			return models, nil
		}
		return nil, err
	}
	ids := llm.DedupeEffortVariantsForProvider(l.providerName, llm.ResolveProviderModelIDs(l.providerName))
	if len(ids) == 0 {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "Warning: %v; showing the last known model list\n\n", err)
	fallback := make([]core.ModelInfo, 0, len(ids))
	for _, id := range ids {
		fallback = append(fallback, core.ModelInfo{ID: id, InputPrice: -1, OutputPrice: -1, ReasoningEfforts: llm.ReasoningEffortsForProviderModel(l.providerName, id)})
	}
	return fallback, nil
}

func newChatGPTModelLister(model, baseURL string) (ModelLister, error) {
	provider, err := responsesproviders.NewChatGPTProviderWithOptions(model, responsesproviders.ChatGPTProviderOptions{BaseURL: baseURL})
	if err != nil {
		return nil, fmt.Errorf("chatgpt provider: %w", err)
	}
	return provider, nil
}

func newCopilotModelLister(configuredModel string, configured bool, baseURL string) (ModelLister, error) {
	// Copilot uses OAuth - create provider which will prompt for auth if needed
	model := ""
	if configured {
		model = configuredModel
	}
	provider, err := responsesproviders.NewCopilotProviderWithBaseURL(model, baseURL)
	if err != nil {
		return nil, fmt.Errorf("copilot provider: %w", err)
	}
	provider.SetBaseURL(baseURL)
	return provider, nil
}

func newOpenAICompatibleModelLister(providerName string, providerCfg config.ProviderConfig) (ModelLister, error) {
	if providerCfg.BaseURL == "" {
		return nil, fmt.Errorf("provider '%s' requires base_url to be configured", providerName)
	}
	return opencompat.NewOpenAICompatProvider(providerCfg.BaseURL, providerCfg.ResolvedAPIKey, "", providerName), nil
}

func newGrokModelLister(model, baseURL string) (ModelLister, error) {
	provider, err := responsesproviders.NewGrokProviderWithOptions(model, responsesproviders.GrokProviderOptions{BaseURL: baseURL})
	if err != nil {
		return nil, fmt.Errorf("grok provider: %w", err)
	}
	return provider, nil
}

// apiKeyModelListers retain provider-specific endpoint and error semantics.
var apiKeyModelListers = map[config.ProviderType]func(config.ProviderConfig) (ModelLister, error){
	config.ProviderTypeGemini: newGeminiModelLister,
	config.ProviderTypeOpenAI: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey, err := requiredModelListAPIKey(providerCfg.ResolvedAPIKey, "OPENAI_API_KEY", "openai")
		if err != nil {
			return nil, err
		}
		return responsesproviders.NewOpenAIProviderWithOptions(apiKey, providerCfg.Model, responsesproviders.OpenAIProviderOptions{Endpoint: providerCfg.OpenAIEndpoint()}), nil
	},
	config.ProviderTypeOpenRouter: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey, err := requiredModelListAPIKey(providerCfg.ResolvedAPIKey, "OPENROUTER_API_KEY", "openrouter")
		if err != nil {
			return nil, err
		}
		p := opencompat.NewOpenRouterProvider(apiKey, "", providerCfg.AppURL, providerCfg.AppTitle)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	config.ProviderTypeXAI: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey, err := requiredModelListAPIKey(providerCfg.ResolvedAPIKey, "XAI_API_KEY", "xAI")
		if err != nil {
			return nil, err
		}
		p := opencompat.NewXAIProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	config.ProviderTypeVenice: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey, err := requiredModelListAPIKey(providerCfg.ResolvedAPIKey, "VENICE_API_KEY", "Venice")
		if err != nil {
			return nil, err
		}
		p := opencompat.NewVeniceProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	config.ProviderTypeSambaNova: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey, err := requiredModelListAPIKey(providerCfg.ResolvedAPIKey, "SAMBANOVA_API_KEY", "SambaNova")
		if err != nil {
			return nil, err
		}
		p := opencompat.NewSambaNovaProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	providerspec.TypeObscurify: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey := modelListAPIKey(providerCfg.ResolvedAPIKey, "OBSCURIFY_API_KEY")
		p := opencompat.NewObscurifyProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
	config.ProviderTypeTrustedRouter: func(providerCfg config.ProviderConfig) (ModelLister, error) {
		apiKey := modelListAPIKey(providerCfg.ResolvedAPIKey, "TRUSTEDROUTER_API_KEY")
		p := opencompat.NewTrustedRouterProvider(apiKey, providerCfg.Model)
		p.SetBaseURL(providerCfg.BaseURL)
		return p, nil
	},
}

func newAPIKeyModelLister(providerType config.ProviderType, providerCfg config.ProviderConfig) (ModelLister, error) {
	constructor := apiKeyModelListers[providerType]
	if constructor == nil {
		return nil, nil
	}
	return constructor(providerCfg)
}

func modelListAPIKey(configuredKey, envVar string) string {
	if configuredKey != "" {
		return configuredKey
	}
	return os.Getenv(envVar)
}

func requiredModelListAPIKey(configuredKey, envVar, label string) (string, error) {
	apiKey := modelListAPIKey(configuredKey, envVar)
	if apiKey == "" {
		return "", fmt.Errorf("%s API key not configured. Set %s or configure api_key", label, envVar)
	}
	return apiKey, nil
}

func modelListTimeout(providerType config.ProviderType) time.Duration {
	if spec, ok := providerspec.ByType(providerType); ok && spec.ModelListTimeoutSeconds > 0 {
		return time.Duration(spec.ModelListTimeoutSeconds) * time.Second
	}
	return 10 * time.Second
}

func refreshModelListCaches(providerName string, providerCfg config.ProviderConfig, models []core.ModelInfo) {
	providerType := config.InferProviderType(providerName, providerCfg.Type)
	switch providerType {
	case config.ProviderTypeOpenRouter:
		if providerCfg.BaseURL == "" {
			opencompat.RefreshOpenRouterCacheSync(providerCfg.ResolvedAPIKey, models)
		} else {
			llm.RefreshEndpointCacheSync(providerCfg, models)
		}
	case config.ProviderTypeTrustedRouter:
		if providerCfg.BaseURL == "" {
			opencompat.RefreshTrustedRouterCacheSync(models)
		} else {
			llm.RefreshEndpointCacheSync(providerCfg, models)
		}
	case config.ProviderTypeCursorBin:
		clibin.RefreshCursorBinCacheSync(models)
	case config.ProviderTypeGrokBin:
		clibin.RefreshGrokBinCacheSync(models)
	case config.ProviderTypeAgyBin:
		clibin.RefreshAgyBinCacheSync(models)
	default:
		// Endpoint-defined catalogs (custom OpenAI base URLs, generic
		// OpenAI-compatible servers) are cached per endpoint+credential
		// so shell completion can offer the same list offline.
		if llm.UsesEndpointModelCatalog(providerName, providerCfg) {
			llm.RefreshEndpointCacheSync(providerCfg, models)
		}
	}
}

func providerHasModelPricing(providerType config.ProviderType) bool {
	switch providerType {
	case config.ProviderTypeOpenRouter, config.ProviderTypeZen, config.ProviderTypeNearAI, config.ProviderTypeSambaNova, providerspec.TypeObscurify, config.ProviderTypeTrustedRouter:
		return true
	default:
		return false
	}
}

func printModelList(providerName string, providerType config.ProviderType, models []core.ModelInfo) error {
	// Pretty print
	fmt.Printf("Available models from %s:\n\n", providerName)

	// Only these providers return or have known pricing info
	providerHasPricing := providerHasModelPricing(providerType)

	for _, m := range models {
		printModelRow(providerType, m, providerHasPricing)
	}
	fmt.Printf("\nTo use a model, add to your config:\n")
	fmt.Printf("  providers:\n    %s:\n", providerName)
	fmt.Printf("      model: <model-name>\n")
	if providerType == config.ProviderTypeChatGPT {
		printChatGPTSpeedExamples(providerName, models)
	}
	return nil
}

func printModelRow(providerType config.ProviderType, m core.ModelInfo, providerHasPricing bool) {
	if m.DisplayName != "" {
		fmt.Printf("  %s (%s)", m.ID, m.DisplayName)
	} else {
		fmt.Printf("  %s", m.ID)
	}
	if providerType == config.ProviderTypeChatGPT {
		fmt.Print(" " + chatGPTContextSummary(m))
	} else if ctxStr := llm.FormatTokenCount(m.InputLimit); ctxStr != "" {
		fmt.Printf(" [%s input]", ctxStr)
	}
	if len(m.ReasoningEfforts) > 0 {
		fmt.Printf(" (effort: %s)", strings.Join(m.ReasoningEfforts, ", "))
	}
	if providerType == config.ProviderTypeChatGPT {
		printChatGPTSpeed(m)
		return
	}
	if providerHasPricing {
		switch {
		case m.InputPrice < 0 || m.OutputPrice < 0:
			fmt.Print(" [pricing unknown]")
		case m.InputPrice == 0 && m.OutputPrice == 0:
			fmt.Print(" [FREE]")
		default:
			fmt.Printf(" [$%.2f/$%.2f per 1M tokens]", m.InputPrice, m.OutputPrice)
		}
	}
	fmt.Println()
}

// printStaticModels prints a static list of models for providers without a ListModels API
func printStaticModels(providerName string, models []string, jsonOutput bool) error {
	if jsonOutput {
		type staticModel struct {
			ID         string `json:"id"`
			InputLimit int    `json:"input_limit,omitempty"`
		}
		var jsonModels []staticModel
		for _, m := range models {
			jsonModels = append(jsonModels, staticModel{
				ID:         m,
				InputLimit: llm.InputLimitForProviderModel(providerName, m),
			})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(jsonModels)
	}

	fmt.Printf("Available models for %s:\n\n", providerName)
	for _, m := range models {
		line := "  " + m
		if ctxStr := llm.FormatTokenCount(llm.InputLimitForProviderModel(providerName, m)); ctxStr != "" {
			line += fmt.Sprintf(" [%s input]", ctxStr)
		}
		if variants := llm.EffortVariantsFor(m); len(variants) > 0 {
			line += fmt.Sprintf(" (effort: %s)", strings.Join(variants, ", "))
		}
		fmt.Println(line)
	}
	fmt.Printf("\nTo use a model, add to your config:\n")
	fmt.Printf("  providers:\n    %s:\n", providerName)
	fmt.Printf("      model: <model-name>\n")
	return nil
}

func chatGPTContextSummary(model core.ModelInfo) string {
	count := func(n int) string {
		if s := llm.FormatTokenCount(n); s != "" {
			return s
		}
		return "unknown"
	}
	return fmt.Sprintf("[context: %s selected, %s recommended, %s max]", count(model.ConfiguredContext), count(model.RecommendedContext), count(model.MaxContext))
}

func chatGPTContextReserveSummary(model core.ModelInfo) string {
	if model.InputLimit <= 0 || model.ConfiguredContext <= model.InputLimit {
		return ""
	}
	return fmt.Sprintf("Input budget: %s · Output reserve: %s", llm.FormatTokenCount(model.InputLimit), llm.FormatTokenCount(model.ConfiguredContext-model.InputLimit))
}
