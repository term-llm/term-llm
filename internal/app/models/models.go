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
	"github.com/term-llm/term-llm/internal/llm/factory"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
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
type ModelLister = llm.ModelLister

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
	if llm.CatalogRequiresBaseURL(providerName, providerCfg) {
		return fmt.Errorf("provider %q requires base_url to list models", providerName)
	}
	if configured && !o.Stale {
		if err := providerCfg.ResolveCredentials(providerName); err != nil {
			return fmt.Errorf("provider %q: %w", providerName, err)
		}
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
		refreshModelListCaches(providerType, models)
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

	if o.JSON {
		if models == nil {
			models = []core.ModelInfo{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(models)
	}

	if len(models) == 0 {
		fmt.Println("No models found.")
		return nil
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
	providerspec.ModelListingAnthropic: endpointModelLister,
	providerspec.ModelListingAPIKey: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, _ bool) (ModelLister, error) {
		if providerType == config.ProviderTypeGemini {
			return newGeminiModelLister(providerCfg)
		}
		return llm.NewEndpointModelLister(providerName, providerCfg)
	},
	providerspec.ModelListingChatGPT: endpointModelLister,
	providerspec.ModelListingCopilot: endpointModelLister,
	providerspec.ModelListingCursorBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return clibin.NewCursorBinProvider(providerCfg.Model, providerCfg.Env), nil
	},
	providerspec.ModelListingGrokBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return clibin.NewGrokBinProvider(providerCfg.Model, providerCfg.Env), nil
	},
	providerspec.ModelListingAgyBin: func(providerName string, providerType config.ProviderType, providerCfg config.ProviderConfig, configured bool) (ModelLister, error) {
		return factory.NewAgyProviderFor(providerName, &providerCfg)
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
	providerspec.ModelListingCompatible: endpointModelLister,
	providerspec.ModelListingOllama:     endpointModelLister,
	providerspec.ModelListingZen:        endpointModelLister,
	providerspec.ModelListingOpenCodeGo: endpointModelLister,
	providerspec.ModelListingGrok:       endpointModelLister,
	providerspec.ModelListingNearAI:     endpointModelLister,
}

func endpointModelLister(providerName string, _ config.ProviderType, pc config.ProviderConfig, _ bool) (ModelLister, error) {
	return llm.NewEndpointModelLister(providerName, pc)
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
	providerCfg.Type = providerType
	return constructor(providerName, providerType, providerCfg, configured)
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

func modelListTimeout(providerType config.ProviderType) time.Duration {
	if spec, ok := providerspec.ByType(providerType); ok && spec.ModelListTimeoutSeconds > 0 {
		return time.Duration(spec.ModelListTimeoutSeconds) * time.Second
	}
	return 10 * time.Second
}

func refreshModelListCaches(providerType config.ProviderType, models []core.ModelInfo) {
	switch providerType {
	case config.ProviderTypeCursorBin:
		clibin.RefreshCursorBinCacheSync(models)
	case config.ProviderTypeGrokBin:
		clibin.RefreshGrokBinCacheSync(models)
	}
}

func printModelList(providerName string, providerType config.ProviderType, models []core.ModelInfo) error {
	// Pretty print
	fmt.Printf("Available models from %s:\n\n", providerName)

	// Only these providers return or have known pricing info
	providerHasPricing := providerType == config.ProviderTypeOpenRouter || providerType == config.ProviderTypeCopilot || providerType == config.ProviderTypeZen || providerType == config.ProviderTypeNearAI || providerType == config.ProviderTypeSambaNova || providerType == providerspec.TypeObscurify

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
	if m.UnavailableReason != "" {
		fmt.Printf(" [unavailable: %s]", m.UnavailableReason)
	}
	if providerType == config.ProviderTypeChatGPT {
		fmt.Print(" " + chatGPTContextSummary(m))
	} else if ctxStr := llm.FormatTokenCount(m.InputLimit); ctxStr != "" {
		if out := llm.FormatTokenCount(m.OutputLimit); out != "" {
			fmt.Printf(" [%s input, %s output]", ctxStr, out)
		} else {
			fmt.Printf(" [%s input]", ctxStr)
		}
	}
	if len(m.ReasoningEfforts) > 0 {
		fmt.Printf(" (effort: %s)", strings.Join(m.ReasoningEfforts, ", "))
	}
	if len(m.ReasoningModes) > 0 {
		fmt.Printf(" (mode: %s)", strings.Join(m.ReasoningModes, ", "))
	}
	if len(m.InputModalities) > 0 {
		fmt.Printf(" (input: %s)", strings.Join(m.InputModalities, ", "))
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
