package responsesproviders

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// ChatGPTCatalogModelServiceTier peels off a speed suffix only when the supplied
// catalog advertises that tier. A literal catalog ID always takes precedence.
func ChatGPTCatalogModelServiceTier(catalog []ModelInfo, model string) (string, string) {
	model = strings.TrimSpace(model)
	candidate, tier := splitChatGPTTierSuffix(model)
	if tier == "" || slices.ContainsFunc(catalog, func(info ModelInfo) bool { return info.ID == model }) {
		return model, ""
	}
	base, _, _, _ := SplitCatalogModelEffort(catalog, candidate)
	if slices.ContainsFunc(catalog, func(info ModelInfo) bool {
		return info.ID == base && core.ModelSupportsSpeedTier(info, tier)
	}) {
		return candidate, tier
	}
	return model, ""
}

// HasChatGPTSpeedSuffix reports whether a model ends in a recognized speed
// spelling. It does not distinguish literal catalog IDs from speed aliases.
func HasChatGPTSpeedSuffix(model string) bool {
	_, tier := splitChatGPTTierSuffix(strings.TrimSpace(model))
	return tier != ""
}

func splitChatGPTTierSuffix(model string) (string, string) {
	for _, suffix := range []string{ServiceTierFastAlias, ServiceTierUltrafast} {
		if candidate, ok := strings.CutSuffix(model, "-"+suffix); ok {
			return candidate, NormalizeServiceTier(suffix)
		}
	}
	return model, ""
}

func resolveChatGPTRequestTier(catalog func() []ModelInfo, model, tier string, req Request) string {
	if req.ServiceTierSet || strings.TrimSpace(req.ServiceTier) != "" {
		tier = NormalizeServiceTier(req.ServiceTier)
	}
	if tier == ServiceTierFast || tier == ServiceTierUltrafast {
		for _, info := range catalog() {
			if info.ID == model {
				return core.ResolveModelServiceTier(info, tier)
			}
		}
	}
	return tier
}

// requestModelSelection resolves the request and the configured default using
// the same snapshot. Delegation never uses the direct account's catalog.
func (p *ChatGPTProvider) requestModelSelection(ctx context.Context, req Request) (string, string, string, error) {
	model := chooseModel(req.Model, p.model)
	explicitEffort := strings.TrimSpace(req.ReasoningEffort)
	loadCatalog := sync.OnceValues(func() ([]ModelInfo, bool) { return p.requestModelCatalog(ctx, model, req) })
	catalog := func() []ModelInfo { models, _ := loadCatalog(); return models }
	parse := directChatGPTSelection
	if p.delegated() {
		parse = delegatedChatGPTSelection
	}
	base, effort, tier := parse(catalog, model)
	if model != p.model && (tier == "" || (effort == "" && explicitEffort == "")) {
		_, defaultEffort, defaultTier := parse(catalog, p.model)
		effort = firstNonEmpty(effort, defaultEffort)
		tier = firstNonEmpty(tier, defaultTier)
	}
	effectiveEffort := firstNonEmpty(explicitEffort, effort)
	if p.speedModelAdmission != nil && HasChatGPTSpeedSuffix(model) {
		models, fresh := loadCatalog()
		if err := p.speedModelAdmission(model, base, effectiveEffort, models, fresh); err != nil {
			return "", "", "", err
		}
	}
	return base, effectiveEffort, resolveChatGPTRequestTier(catalog, base, firstNonEmpty(tier, p.serviceTier), req), nil
}

func (p *ChatGPTProvider) delegated() bool { return p.baseURL != "" && p.creds.Delegated() }

func (p *ChatGPTProvider) requestModelCatalog(ctx context.Context, model string, req Request) ([]ModelInfo, bool) {
	if p.delegated() {
		models, err := p.proxyChatGPTModelFacts(ctx, false)
		if err == nil {
			return models, true
		}
		return p.cachedDelegatedModelFacts(), false
	}
	cache, _ := p.loadDirectCatalog()
	if len(cache.Models) != 0 && time.Since(cache.FetchedAt) <= chatGPTModelsCacheTTL {
		return cache.Models, true
	}
	_, tier := splitChatGPTTierSuffix(model)
	_, configuredSuffix := splitChatGPTTierSuffix(p.model)
	// Only fetch for speed selection. A stale catalog is a fallback, not
	// evidence that an account still has the same speed entitlements.
	requested := req.ServiceTier
	if !req.ServiceTierSet && strings.TrimSpace(requested) == "" {
		requested = p.serviceTier
	}
	if tier != "" || configuredSuffix != "" || isChatGPTSpeedTier(requested) {
		if models, err := p.refreshChatGPTModelFacts(ctx); err == nil {
			return models, true
		}
	}
	return cache.Models, false
}

func isChatGPTSpeedTier(tier string) bool {
	switch NormalizeServiceTier(tier) {
	case ServiceTierFast, ServiceTierUltrafast:
		return true
	default:
		return false
	}
}

func directChatGPTSelection(catalog func() []ModelInfo, model string) (base, effort, tier string) {
	model = strings.TrimSpace(model)
	if _, tier := splitChatGPTTierSuffix(model); tier != "" {
		return delegatedChatGPTSelection(catalog, model)
	}
	if _, suffix := trimKnownEffortSuffix(model); suffix {
		if base, effort, _, found := SplitCatalogModelEffort(catalog(), model); found {
			return base, effort, ""
		}
	}
	base, effort = parseModelEffortForProvider("chatgpt", model)
	return base, effort, ""
}

func delegatedChatGPTSelection(catalog func() []ModelInfo, model string) (base, effort, tier string) {
	model = strings.TrimSpace(model)
	if _, tier := splitChatGPTTierSuffix(model); tier != "" {
		models := catalog()
		candidate, tier := ChatGPTCatalogModelServiceTier(models, model)
		if tier == "" {
			return model, "", ""
		}
		base, effort, _, _ := SplitCatalogModelEffort(models, candidate)
		return base, effort, tier
	}
	candidate, hasSuffix := trimKnownEffortSuffix(model)
	if !hasSuffix {
		return model, "", ""
	}
	base, effort, _, found := SplitCatalogModelEffort(catalog(), model)
	if !found {
		// Known bundled models still work when not listed by the proxy. Do
		// not let unscoped metadata override a literal ID or advertised efforts.
		if info, ok := staticChatGPTModelInfo(candidate); ok && slices.Contains(info.ReasoningEfforts, model[len(candidate)+1:]) {
			return candidate, model[len(candidate)+1:], ""
		}
	}
	return base, effort, ""
}

func (p *ChatGPTProvider) cachedDirectModelFacts() []ModelInfo {
	cache, _ := p.loadDirectCatalog()
	return cache.Models
}

func (p *ChatGPTProvider) cachedDelegatedModelFacts() []ModelInfo {
	scope, err := p.delegatedCatalogScope()
	if err != nil {
		return nil
	}
	if models := freshProxyChatGPTCatalog(scope.id); models != nil {
		return models
	}
	entry, _ := scope.load()
	return entry.Models
}
