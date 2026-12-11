package responsesproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// copilotModelsResponse represents the response from the Copilot models API
type copilotModelsResponse struct {
	Data []copilotModel `json:"data"`
}

type copilotModel struct {
	ID                  string              `json:"id"`
	Name                string              `json:"name"`
	Version             string              `json:"version"`
	Vendor              string              `json:"vendor"`
	Preview             bool                `json:"preview"`
	ModelPickerCategory string              `json:"model_picker_category"` // "lightweight", "versatile", etc.
	PickerEnabled       *bool               `json:"model_picker_enabled"`
	SupportedEndpoints  []string            `json:"supported_endpoints"`
	Policy              *copilotModelPolicy `json:"policy"`
	Billing             *copilotBilling     `json:"billing"`
	Capabilities        copilotCapabilities `json:"capabilities"`
	// Limit fields are intentionally accepted in several shapes. Current Copilot
	// responses use capabilities.limits, but accepting flat/top-level variants
	// keeps the parser resilient if GitHub moves fields again.
	Limits           copilotModelLimits `json:"limits"`
	MaxPromptTokens  int                `json:"max_prompt_tokens"`
	MaxInputTokens   int                `json:"max_input_tokens"`
	InputTokenLimit  int                `json:"input_token_limit"`
	ContextWindow    int                `json:"context_window"`
	MaxContextWindow int                `json:"max_context_window_tokens"`
	MaxOutputTokens  int                `json:"max_output_tokens"`
}

type copilotCapabilities struct {
	Type     string             `json:"type"` // chat, embeddings, image, decisions, completion
	Limits   copilotModelLimits `json:"limits"`
	Supports struct {
		ReasoningEffort []string `json:"reasoning_effort"`
	} `json:"supports"`
}

type copilotModelPolicy struct {
	State string `json:"state"`
}

// copilotBilling prices are in AI credits (1 AIC = US$0.01) per batch_size tokens.
type copilotBilling struct {
	TokenPrices *struct {
		BatchSize float64 `json:"batch_size"`
		Default   struct {
			InputPrice  *float64 `json:"input_price"`
			OutputPrice *float64 `json:"output_price"`
		} `json:"default"`
	} `json:"token_prices"`
}

// Copilot inference protocols recorded in the model cache.
const (
	copilotProtocolChat      = "chat_completions"
	copilotProtocolResponses = "responses"
)

// listed reports whether a model belongs in a chat model listing: it must be a
// chat model offered in Copilot's picker and not disabled by policy. Older
// catalogs without these fields keep every model.
func (m copilotModel) listed() bool {
	if t := m.Capabilities.Type; t != "" && t != "chat" {
		return false
	}
	if m.PickerEnabled != nil && !*m.PickerEnabled {
		return false
	}
	return m.Policy == nil || m.Policy.State != "disabled"
}

// protocol picks the inference API from the advertised endpoints. Models such
// as Grok are served only on /responses; an empty result defers to the
// name-based fallback in useResponsesAPI.
func (m copilotModel) protocol() string {
	chat := slices.Contains(m.SupportedEndpoints, "/chat/completions")
	responses := slices.Contains(m.SupportedEndpoints, "/responses")
	switch {
	case responses && !chat:
		return copilotProtocolResponses
	case chat && !responses:
		return copilotProtocolChat
	case chat && responses:
		if useResponsesAPI(m.ID) {
			return copilotProtocolResponses
		}
		return copilotProtocolChat
	}
	return ""
}

// prices converts Copilot's AI-credit token prices to US dollars per million
// tokens; -1 means unknown.
func (m copilotModel) prices() (input, output float64) {
	if m.Billing == nil || m.Billing.TokenPrices == nil || m.Billing.TokenPrices.BatchSize <= 0 {
		return -1, -1
	}
	p := m.Billing.TokenPrices
	if p.Default.InputPrice == nil || p.Default.OutputPrice == nil {
		return -1, -1
	}
	perMillion := 10_000 / p.BatchSize // AIC per batch -> USD per 1M tokens
	return *p.Default.InputPrice * perMillion, *p.Default.OutputPrice * perMillion
}

func (m copilotModel) info() ModelInfo {
	displayName := m.Name
	if m.Preview {
		displayName += " (preview)"
	}
	input, output := m.prices()
	return ModelInfo{
		ID:               m.ID,
		DisplayName:      displayName,
		OwnedBy:          m.Vendor,
		InputLimit:       m.inputLimit(),
		OutputLimit:      firstNonZero(m.MaxOutputTokens, m.Limits.MaxOutputTokens, m.Capabilities.Limits.MaxOutputTokens),
		InputPrice:       input,
		OutputPrice:      output,
		ReasoningEfforts: normalizeReasoningEfforts(m.Capabilities.Supports.ReasoningEffort),
	}
}

// copilotCatalogModel is a listed model and its inference protocol.
type copilotCatalogModel struct {
	ModelInfo
	Protocol string
}

func copilotCatalogInfos(catalog []copilotCatalogModel) []ModelInfo {
	models := make([]ModelInfo, 0, len(catalog))
	for _, m := range catalog {
		models = append(models, m.ModelInfo)
	}
	return models
}

func copilotCatalogToCache(catalog []copilotCatalogModel) []cache.CachedModel {
	cached := modelInfosToCache(copilotCatalogInfos(catalog))
	for i := range cached {
		cached[i].Protocol = catalog[i].Protocol
	}
	return cached
}

// copilotCachedEntry finds a model in a cached catalog by exact ID, then by ID
// plus one of its advertised effort suffixes.
func copilotCachedEntry(cached *cache.ModelCache, model string) (cache.CachedModel, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	if cached == nil || model == "" {
		return cache.CachedModel{}, false
	}
	for _, m := range cached.ModelInfos {
		if strings.ToLower(m.ID) == model {
			return m, true
		}
	}
	for _, m := range cached.ModelInfos {
		for _, effort := range m.ReasoningEfforts {
			if model == strings.ToLower(m.ID)+"-"+strings.ToLower(effort) {
				return m, true
			}
		}
	}
	return cache.CachedModel{}, false
}

// CopilotCachedReasoningEfforts returns the efforts the native catalog
// advertises for a base or effort-suffixed model ID. found is false when the
// model is not in the catalog, so callers can fall back to name rules.
func CopilotCachedReasoningEfforts(model string) (efforts []string, found bool) {
	cached, err := cache.ReadModelCache(copilotModelCacheKey)
	if err != nil {
		return nil, false
	}
	entry, found := copilotCachedEntry(cached, model)
	return cloneEfforts(entry.ReasoningEfforts), found
}

type copilotModelLimits struct {
	MaxPromptTokens  int `json:"max_prompt_tokens"`
	MaxInputTokens   int `json:"max_input_tokens"`
	InputTokenLimit  int `json:"input_token_limit"`
	ContextWindow    int `json:"context_window"`
	MaxContextWindow int `json:"max_context_window_tokens"`
	MaxOutputTokens  int `json:"max_output_tokens"`
}

const copilotPracticalOutputReserve = 20_000

func (m copilotModel) inputLimit() int {
	// Prefer an explicit prompt/input budget from Copilot. That is the source of
	// truth and avoids reverse-engineering context math.
	if input := firstNonZero(
		m.MaxPromptTokens,
		m.MaxInputTokens,
		m.InputTokenLimit,
		m.Limits.MaxPromptTokens,
		m.Limits.MaxInputTokens,
		m.Limits.InputTokenLimit,
		m.Capabilities.Limits.MaxPromptTokens,
		m.Capabilities.Limits.MaxInputTokens,
		m.Capabilities.Limits.InputTokenLimit,
	); input > 0 {
		return input
	}

	// Some Copilot responses expose only context-window and output metadata.
	// term-llm almost never requests giant outputs from Copilot, so reserve at
	// most 20K tokens instead of subtracting a huge theoretical max output.
	contextWindow := firstNonZero(
		m.MaxContextWindow,
		m.ContextWindow,
		m.Limits.MaxContextWindow,
		m.Limits.ContextWindow,
		m.Capabilities.Limits.MaxContextWindow,
		m.Capabilities.Limits.ContextWindow,
	)
	if contextWindow <= 0 {
		return 0
	}
	maxOutput := firstNonZero(
		m.MaxOutputTokens,
		m.Limits.MaxOutputTokens,
		m.Capabilities.Limits.MaxOutputTokens,
	)
	return copilotInputLimit(contextWindow, maxOutput)
}

func copilotInputLimit(contextWindow, maxOutput int) int {
	if contextWindow <= 0 {
		return 0
	}
	reserve := maxOutput
	if reserve <= 0 || reserve > copilotPracticalOutputReserve {
		reserve = copilotPracticalOutputReserve
	}
	if reserve <= 0 {
		return contextWindow
	}
	if reserve >= contextWindow {
		return 0
	}
	return contextWindow - reserve
}

// ListModels fetches the live catalog. Only native and exactly registered
// Copilot routes update an offline catalog.
func (p *CopilotProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if _, bound := proxyclient.Lookup(p.overrideBaseURL); bound || p.creds.Delegated() {
		return listDelegatedCopilotModels(ctx, p.overrideBaseURL)
	}

	if err := p.ensureValidSession(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialize Copilot: %w", err)
	}
	endpoint := p.apiBaseURL + "/models"
	if _, bound := proxyclient.Lookup(endpoint); bound {
		return nil, errCopilotCatalogBinding
	}
	if err := p.validateInferenceHeaderScope(); err != nil {
		return nil, err
	}
	return p.rememberCatalog(fetchCopilotCatalog(ctx, endpoint, p.sessionToken, p.inferenceConfiguredHeaders()))
}

func fetchCopilotCatalog(ctx context.Context, endpoint, token string, extras map[string]string) ([]copilotCatalogModel, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set required Copilot headers
	setCopilotAPIHeaders(httpReq, token)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := proxyclient.Do(directEndpointClient(copilotHTTPClient, endpoint, true, extras), httpReq)
	if err != nil {
		return nil, fmt.Errorf("Copilot models request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("Copilot authentication failed: token may be invalid or expired")
		}
		return nil, newHTTPStatusError("Copilot", resp, body)
	}

	var modelsResp copilotModelsResponse
	if err := json.Unmarshal(body, &modelsResp); err != nil {
		return nil, fmt.Errorf("failed to decode models response: %w", err)
	}

	catalog := make([]copilotCatalogModel, 0, len(modelsResp.Data))
	for _, m := range modelsResp.Data {
		if m.ID == "" || !m.listed() {
			continue
		}
		catalog = append(catalog, copilotCatalogModel{ModelInfo: m.info(), Protocol: m.protocol()})
	}
	return catalog, nil
}
