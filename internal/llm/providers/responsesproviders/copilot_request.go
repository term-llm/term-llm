package responsesproviders

import (
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
)

// copilotRoute is how one request is sent: the catalog model ID, the effort
// to request, and whether the model is served on /responses.
type copilotRoute struct {
	model     string
	effort    string
	responses bool
}

// cachedCatalog reads the catalog last fetched for this provider's route: the
// proxy binding's own catalog when delegated, otherwise the native catalog.
func (p *CopilotProvider) cachedCatalog() *cache.ModelCache {
	key := copilotModelCacheKey
	if p.creds.Delegated() || p.overrideBaseURL != "" {
		binding, err := copilotCatalogBinding(p.overrideBaseURL)
		if err != nil {
			return nil
		}
		key = copilotDelegatedCatalogKey(binding)
	}
	cached, err := cache.ReadModelCache(key)
	if err != nil {
		return nil
	}
	return cached
}

// route resolves a request against the catalog. Model selections may carry an
// effort suffix ("gemini-4-neon-xhigh"); Copilot only accepts the bare ID, with
// the effort sent separately. The advertised endpoints choose the protocol, so
// models served only on /responses (such as Grok) are not sent to chat.
func (p *CopilotProvider) route(req Request) copilotRoute {
	raw := chooseModel(req.Model, p.model)
	entry, found := copilotCachedEntry(p.cachedCatalog(), raw)
	r := copilotRoute{model: raw}
	var suffix string
	if found {
		r.model = entry.ID
		if !strings.EqualFold(raw, entry.ID) {
			suffix = strings.ToLower(raw[len(entry.ID)+1:])
		}
	} else {
		r.model, suffix = splitCopilotEffort(raw)
	}
	switch {
	case req.ReasoningEffort != "":
		r.effort = req.ReasoningEffort
	case suffix != "":
		r.effort = suffix
	case r.model == p.model:
		r.effort = p.effort
	}
	// A model that advertises no efforts rejects reasoning_effort. Catalogs
	// cached before efforts were recorded also lack a protocol; trust neither.
	if found && entry.Protocol != "" && len(entry.ReasoningEfforts) == 0 {
		r.effort = ""
	}
	if found && entry.Protocol != "" {
		r.responses = entry.Protocol == copilotProtocolResponses
	} else {
		r.responses = useResponsesAPI(r.model)
	}
	return r
}

// outputLimit is the catalog's output ceiling for a model, or 0 when unknown.
func (p *CopilotProvider) outputLimit(model string) int {
	entry, _ := copilotCachedEntry(p.cachedCatalog(), model)
	return entry.OutputLimit
}

// splitCopilotEffort removes a known effort suffix when no catalog is cached.
func splitCopilotEffort(model string) (string, string) {
	lower := strings.ToLower(model)
	for _, effort := range knownEffortSuffixes {
		if strings.HasSuffix(lower, "-"+effort) && len(model) > len(effort)+1 {
			return model[:len(model)-len(effort)-1], effort
		}
	}
	return model, ""
}
