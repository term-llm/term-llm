package llm

import (
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

func filterModelCompletions(cfg *config.Config, provider, modelPrefix string, isImage bool, models []string, providerCfg config.ProviderConfig) []string {
	splitEffort := discoveryEffortSplitter(cfg, provider)
	catalog := completionSpeedCatalog(cfg, provider, isImage, providerCfg)
	check := providerModelCheck(cfg, provider)
	// Ollama has always offered its native thinking levels alongside model IDs.
	showEfforts := config.InferProviderType(provider, providerCfg.Type) == config.ProviderTypeOllama
	// Otherwise reveal suffixes only after their parent model name is typed.
	var completions []string
	for _, model := range models {
		if !isImage && !showEfforts {
			base, effort := splitEffort(model)
			if effort != "" && !strings.HasPrefix(modelPrefix, base) {
				continue
			}
		}
		if strings.HasPrefix(model, modelPrefix) {
			completions = append(completions, provider+":"+model)
		}
		if len(catalog) == 0 || !strings.HasPrefix(modelPrefix, model) {
			continue
		}
		for _, suffix := range []string{ServiceTierFastAlias, ServiceTierUltrafast} {
			variant := model + "-" + suffix
			if !strings.HasPrefix(variant, modelPrefix) || slices.Contains(models, variant) {
				continue
			}
			if _, tier := rp.ChatGPTCatalogModelServiceTier(catalog, variant); tier != "" && check(variant) == nil {
				completions = append(completions, provider+":"+variant)
			}
		}
	}
	return completions
}

func completionSpeedCatalog(cfg *config.Config, provider string, isImage bool, pc config.ProviderConfig) []core.ModelInfo {
	if isImage || config.InferProviderType(provider, pc.Type) != config.ProviderTypeChatGPT {
		return nil
	}
	if catalog, _, delegated := DelegatedModelCatalog(cfg, provider); delegated {
		return catalog
	}
	if hasPrivateOAuthCatalog(provider, pc) {
		return nil
	}
	catalog, _, _ := rp.CachedChatGPTModels()
	return catalog
}
