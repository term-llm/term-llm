package responsesproviders

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// OpenCode expects every request to carry a client identifier plus a stable
// per-conversation session ID so it can route and optimize traffic; requests
// missing the session header are rejected.
const (
	openCodeGoClientHeader  = "x-opencode-client"
	openCodeGoSessionHeader = "x-opencode-session"
	openCodeGoClientID      = "term-llm"
)

// OpenCodeGoProvider routes OpenCode Go models to the wire protocol advertised
// by the live OpenCode model catalog.
type OpenCodeGoProvider struct {
	proxyError error
	apiKey     string
	model      string
	baseURL    string
	catalogURL string
	httpClient *http.Client
	catalog    *opencodeGoModelCatalog
	chat       *OpenAICompatProvider
	messages   *anthropic.AnthropicProvider
	responses  *ResponsesClient
	gemini     *gemini.Provider
}

var (
	openCodeGoFallbackSessionOnce sync.Once
	openCodeGoFallbackSession     string

	openCodeGoCatalogs = struct {
		sync.RWMutex
		byScope map[string]*opencodeGoModelCatalog
		latest  *opencodeGoModelCatalog
	}{byScope: make(map[string]*opencodeGoModelCatalog)}
)

func openCodeGoCatalogScope(apiKey, baseURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(baseURL, "/") + "\x00" + strings.TrimSpace(apiKey)))
	return fmt.Sprintf("%s-%x", opencodeGoModelCacheKey, sum[:8])
}

func sharedOpenCodeGoCatalog(apiKey, baseURL string) *opencodeGoModelCatalog {
	return sharedOpenCodeGoCatalogWithHeaders(apiKey, baseURL, nil)
}

func openCodeGoCatalogKey(apiKey, baseURL string, headers map[string]string) string {
	if len(headers) != 0 {
		return opencodeGoModelCacheKey + "-" + providerhttp.ScopeFingerprint([]string{"opencode-go-v1", baseURL, apiKey}, headers)
	}
	return openCodeGoCatalogScope(apiKey, baseURL)
}

func sharedOpenCodeGoCatalogWithHeaders(apiKey, baseURL string, headers map[string]string) *opencodeGoModelCatalog {
	scope := openCodeGoCatalogKey(apiKey, baseURL, headers)
	openCodeGoCatalogs.Lock()
	defer openCodeGoCatalogs.Unlock()
	catalog := openCodeGoCatalogs.byScope[scope]
	if catalog == nil {
		catalog = &opencodeGoModelCatalog{cacheKey: scope, configuredHeaders: headers}
		openCodeGoCatalogs.byScope[scope] = catalog
	}
	return catalog
}

func (c *opencodeGoModelCatalog) publishPublic(baseURL string) {
	if _, bound := proxyclient.Lookup(baseURL); bound || len(c.configuredHeaders) != 0 || !providerhttp.SameRoot(baseURL, opencodeGoBaseURL) {
		return
	}
	openCodeGoCatalogs.Lock()
	openCodeGoCatalogs.latest = c
	openCodeGoCatalogs.Unlock()
}

func latestOpenCodeGoCatalog() *opencodeGoModelCatalog {
	openCodeGoCatalogs.RLock()
	defer openCodeGoCatalogs.RUnlock()
	return openCodeGoCatalogs.latest
}

func NewOpenCodeGoProvider(apiKey, model string) *OpenCodeGoProvider {
	return NewOpenCodeGoProviderWithBaseURL(apiKey, model, "")
}

// NewOpenCodeGoProviderWithBaseURL creates an OpenCode Go provider using an
// optional compatible proxy base URL.
func NewOpenCodeGoProviderWithBaseURL(apiKey, model, baseURL string) *OpenCodeGoProvider {
	catalogURL := ""
	if strings.TrimSpace(baseURL) == "" {
		baseURL = opencodeGoBaseURL
		catalogURL = opencodeGoCatalogURL
	} else if binding, ok := proxyclient.Lookup(baseURL); ok && proxyclient.SameRoot(baseURL, binding.Root) {
		// The scope still controls availability and all inference endpoints.
		catalogURL = opencodeGoCatalogURL
	}
	return newOpenCodeGoProvider(apiKey, model, baseURL, catalogURL, defaultHTTPClient)
}

func newOpenCodeGoProvider(apiKey, model, baseURL, catalogURL string, client *http.Client) *OpenCodeGoProvider {
	apiKey = strings.TrimSpace(apiKey)
	baseURL = strings.TrimRight(baseURL, "/")
	if client == nil {
		client = defaultHTTPClient
	}
	p := &OpenCodeGoProvider{
		apiKey:     apiKey,
		model:      model,
		baseURL:    baseURL,
		catalogURL: catalogURL,
		httpClient: client,
		catalog:    sharedOpenCodeGoCatalog(apiKey, baseURL),
	}
	p.chat = NewOpenAICompatProvider(baseURL, apiKey, model, opencodeGoDisplayName)
	if model = strings.TrimSpace(model); model != "" {
		// Preserve the configured ID exactly when catalog metadata is unavailable.
		// Generic OpenAI-compatible parsing would otherwise turn a natural model
		// such as qwen3.8-max into qwen3.8 plus effort=max.
		p.chat.SetModelConfigs([]config.ProviderModelConfig{{ID: model}})
	}
	// Chat Completions headers are built per request so each call carries the
	// session ID resolved by Stream.
	p.chat.SetRequestHeaders(func(ctx context.Context) map[string]string {
		return p.requestHeaders(openCodeGoSessionFromContext(ctx))
	})
	messagesBase, geminiBase, proxyErr := openCodeGoProtocolRoots(baseURL)
	p.proxyError = proxyErr
	p.messages = newOpenCodeGoAnthropicProvider(apiKey, messagesBase, model, client)
	p.gemini = newOpenCodeGoGeminiProvider(apiKey, geminiBase, model, client)
	p.responses = &ResponsesClient{
		BaseURL:            baseURL + "/responses",
		GetAuthHeader:      func() string { return "Bearer " + apiKey },
		HTTPClient:         client,
		DisableServerState: true,
	}
	return p
}

// opencodeGoSessionKey carries the resolved OpenCode session ID down to the
// Chat Completions transport, whose headers are applied per request. It is
// deliberately separate from the engine's session context value so a generated
// fallback ID never masquerades as a real session elsewhere.
type opencodeGoSessionKey struct{}

func withOpenCodeGoSession(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, opencodeGoSessionKey{}, sessionID)
}

func openCodeGoSessionFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(opencodeGoSessionKey{}).(string); ok {
		return id
	}
	return ""
}

// sessionID returns the session ID to advertise for a request, falling back to
// the process-wide ID when the caller supplied none or supplied one that cannot
// be sent as an HTTP header value.
func (p *OpenCodeGoProvider) sessionID(requested string) string {
	if validOpenCodeGoSessionID(requested) {
		return requested
	}
	return openCodeGoFallbackSessionID()
}

// requestHeaders returns OpenCode's client and session attribution headers.
func (p *OpenCodeGoProvider) requestHeaders(sessionID string) map[string]string {
	return openCodeGoAttributionHeaders(p.sessionID(sessionID))
}

// openCodeGoFallbackSessionID is a stable ID for OpenCode API calls that are
// not tied to a conversation: title generation, catalog fetches, and usage.
func openCodeGoFallbackSessionID() string {
	openCodeGoFallbackSessionOnce.Do(func() {
		openCodeGoFallbackSession = newOpenCodeGoSessionID()
	})
	return openCodeGoFallbackSession
}

func openCodeGoAttributionHeaders(sessionID string) map[string]string {
	if !validOpenCodeGoSessionID(sessionID) {
		sessionID = openCodeGoFallbackSessionID()
	}
	return map[string]string{
		openCodeGoClientHeader:  openCodeGoClientID,
		openCodeGoSessionHeader: sessionID,
	}
}

func applyOpenCodeGoAttributionHeaders(header http.Header, sessionID string) {
	setNonEmptyHeaders(header, openCodeGoAttributionHeaders(sessionID))
}

// validOpenCodeGoSessionID reports whether an ID is safe to send verbatim as a
// header value: non-empty, bounded, and free of control or non-ASCII bytes.
func validOpenCodeGoSessionID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

func newOpenCodeGoSessionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%d", openCodeGoClientID, time.Now().UnixNano())
	}
	return openCodeGoClientID + "-" + hex.EncodeToString(raw[:])
}

func (p *OpenCodeGoProvider) Name() string {
	if strings.TrimSpace(p.model) == "" {
		return opencodeGoDisplayName
	}
	return fmt.Sprintf("%s (%s)", opencodeGoDisplayName, p.model)
}

func (p *OpenCodeGoProvider) Credential() string { return "api_key" }

func (p *OpenCodeGoProvider) Capabilities() Capabilities {
	return Capabilities{ToolCalls: true, SupportsToolChoice: true}
}

func (p *OpenCodeGoProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	models, _, err := p.ListModelsWithFreshness(ctx)
	return models, err
}

func (p *OpenCodeGoProvider) ListModelsWithFreshness(ctx context.Context) ([]ModelInfo, bool, error) {
	loaded, err := p.catalog.loadWithFreshness(ctx, p.httpClient, p.apiKey, p.baseURL, p.catalogURL)
	if err != nil {
		return nil, false, err
	}
	out := make([]ModelInfo, 0, len(loaded.models))
	for _, model := range loaded.models {
		if model.Deprecated {
			continue
		}
		info := model.ModelInfo
		info.ReasoningEfforts = append([]string(nil), info.ReasoningEfforts...)
		out = append(out, info)
	}
	return out, loaded.fresh, nil
}

// EffectiveInputLimit uses the active provider's catalog rather than the global native fallback.
func (p *OpenCodeGoProvider) EffectiveInputLimit(ctx context.Context, model string) (int, error) {
	metadata, err := p.catalog.model(ctx, p.httpClient, p.apiKey, p.baseURL, p.catalogURL, model)
	return metadata.InputLimit, err
}

func (p *OpenCodeGoProvider) RefreshModelMetadata(ctx context.Context) error {
	_, err := p.catalog.load(ctx, p.httpClient, p.apiKey, p.baseURL, p.catalogURL)
	return err
}

func (p *OpenCodeGoProvider) Stream(ctx context.Context, req Request) (Stream, error) {
	if p.proxyError != nil {
		return nil, p.proxyError
	}
	selected := chooseModel(req.Model, p.model)
	if strings.TrimSpace(selected) == "" {
		return nil, fmt.Errorf("OpenCode Go model is required")
	}
	metadata, err := p.catalog.model(ctx, p.httpClient, p.apiKey, p.baseURL, p.catalogURL, selected)
	if err != nil {
		runtimeoutput.Debug("OpenCode Go catalog unavailable; defaulting to Chat Completions", "model", selected, "error", err)
		metadata = unknownOpenCodeGoModel(selected)
	}
	model, effort := splitOpenCodeGoModelEffort(selected, metadata)
	req.Model = model
	sessionID := p.sessionID(req.SessionID)
	if strings.TrimSpace(req.ReasoningEffort) == "" {
		req.ReasoningEffort = effort
	}
	if metadata.OutputLimit > 0 && req.MaxOutputTokens > metadata.OutputLimit {
		req.MaxOutputTokens = metadata.OutputLimit
	}

	switch metadata.Protocol {
	case opencodeGoProtocolMessages:
		return p.streamMessages(ctx, req, metadata, sessionID)
	case opencodeGoProtocolResponses:
		return p.streamResponses(ctx, req, sessionID)
	case opencodeGoProtocolGemini:
		// Google-family models are only served on the gateway's Gemini
		// generateContent route. Keep search on term-llm's portable tool
		// loop rather than Gemini's native grounding tool.
		req.Search = false
		budget := metadata.ReasoningBudgets[strings.ToLower(strings.TrimSpace(req.ReasoningEffort))]
		if req.DebugRaw {
			DebugRawSection(true, "OpenCode Go Routed Request", fmt.Sprintf("protocol: gemini\nmodel: %s\nreasoning_effort: %s\nthinking_budget: %d\nmax_output_tokens: %d", req.Model, req.ReasoningEffort, budget, req.MaxOutputTokens))
		}
		return p.streamGemini(ctx, req, sessionID, budget)
	default:
		return p.chat.Stream(withOpenCodeGoSession(ctx, sessionID), req)
	}
}

func (p *OpenCodeGoProvider) streamMessages(ctx context.Context, req Request, model opencodeGoModel, sessionID string) (Stream, error) {
	// Use portable search and fetch tools on the Go gateway.
	req.Search = false
	effort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort))
	budget := model.ReasoningBudgets[effort]
	isHaiku55 := model.ID == opencodeGoHaiku55 && model.Available
	if budget > 0 {
		effort = ""
	}
	if req.MaxOutputTokens <= 0 {
		req.MaxOutputTokens = model.OutputLimit
		if req.MaxOutputTokens <= 0 || (!isHaiku55 && req.MaxOutputTokens > opencodeGoOutputTokenMax) {
			req.MaxOutputTokens = opencodeGoOutputTokenMax
		}
	}
	if req.DebugRaw {
		DebugRawSection(true, "OpenCode Go Routed Request", fmt.Sprintf("protocol: messages\nmodel: %s\nreasoning_effort: %s\nthinking_budget: %d\nmax_output_tokens: %d", req.Model, effort, budget, req.MaxOutputTokens))
	}
	// Haiku uses adaptive thinking. Keep budget-based gateway models on their
	// existing wire format; they don't accept Claude's effort configuration.
	return p.messages.StreamWithSpec(ctx, req, anthropic.ModelSpec{Model: req.Model, Effort: effort, ThinkingBudget: budget, Adaptive: isHaiku55}, false,
		http.Header{openCodeGoClientHeader: {openCodeGoClientID}, openCodeGoSessionHeader: {sessionID}})
}

func splitOpenCodeGoModelEffort(model string, metadata opencodeGoModel) (string, string) {
	model = strings.TrimSpace(model)
	baseModel := strings.TrimSpace(metadata.ID)
	if strings.EqualFold(model, baseModel) && metadata.Available {
		return model, ""
	}
	for _, effort := range metadata.ReasoningEfforts {
		effort = strings.TrimSpace(effort)
		if effort != "" && strings.EqualFold(model, baseModel+"-"+effort) {
			return baseModel, effort
		}
	}
	if !metadata.Available {
		lower := strings.ToLower(model)
		if base, hasSuffix := trimKnownEffortSuffix(lower); hasSuffix {
			return model[:len(base)], model[len(base)+1:]
		}
	}
	return model, ""
}

func (p *OpenCodeGoProvider) streamGemini(ctx context.Context, req Request, sessionID string, thinkingBudget int64) (Stream, error) {
	// Clone the shared Gemini transport so per-request model, thinking
	// level, and session headers never race across concurrent streams.
	level := gemini.ThinkingLevelForEffort(req.ReasoningEffort)
	var budget *int32
	if thinkingBudget > 0 {
		selected := int32(thinkingBudget)
		budget = &selected
		level = ""
	}
	transport := p.gemini.WithRequestConfig(req.Model, level, budget, func(context.Context) map[string]string {
		headers := p.requestHeaders(sessionID)
		if p.apiKey != "" {
			headers["Authorization"] = "Bearer " + p.apiKey
		}
		return headers
	})
	return transport.Stream(ctx, req)
}

func (p *OpenCodeGoProvider) streamResponses(ctx context.Context, req Request, sessionID string) (Stream, error) {
	tools := BuildResponsesTools(req.Tools)
	request := ResponsesRequest{
		ExtraHeaders:                   openCodeGoAttributionHeaders(sessionID),
		Model:                          req.Model,
		Messages:                       req.Messages,
		IncludeDeveloperInContinuation: req.IncludeDeveloperInContinuation,
		Tools:                          tools,
		Include:                        []string{"reasoning.encrypted_content"},
		Store:                          boolPtr(false),
		Stream:                         true,
		SessionID:                      sessionID,
		ForceHTTP:                      true,
	}
	if req.ToolChoice.Mode != "" {
		request.ToolChoice = BuildResponsesToolChoice(req.ToolChoice)
	}
	if len(tools) > 0 {
		request.ParallelToolCalls = boolPtr(req.ParallelToolCalls)
	}
	if req.MaxOutputTokens > 0 {
		request.MaxOutputTokens = req.MaxOutputTokens
	}
	if req.TemperatureSet || req.Temperature != 0 {
		value := float64(req.Temperature)
		request.Temperature = &value
	}
	if req.TopPSet || req.TopP != 0 {
		value := float64(req.TopP)
		request.TopP = &value
	}
	if effort := strings.TrimSpace(req.ReasoningEffort); effort != "" {
		request.Reasoning = &ResponsesReasoning{Effort: effort, Summary: "auto"}
	}
	return p.responses.Stream(ctx, request, req.DebugRaw)
}
