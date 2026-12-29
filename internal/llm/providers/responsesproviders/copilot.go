package responsesproviders

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/signal"
	"golang.org/x/term"
)

var copilotDefaultModel = config.DefaultProviderModel("copilot") // Broadly available Copilot model

// copilotDefaultAPIURL is the fallback when a session names no API host.
// Sessions report a plan-specific host such as api.individual.githubcopilot.com.
const copilotDefaultAPIURL = "https://api.githubcopilot.com"

// copilotTokenURL is the endpoint to exchange GitHub OAuth token for Copilot session token
const copilotTokenURL = "https://api.github.com/copilot_internal/v2/token"

// Copilot API header constants.
// These values are required to access GitHub's internal Copilot APIs, which check
// for specific client identifiers. We use the VS Code Copilot extension's identifiers
// as this is the standard approach used by third-party Copilot clients.
const (
	copilotUserAgent          = oauth.CopilotUserAgent
	copilotEditorVersion      = oauth.CopilotEditorVersion
	copilotPluginVersion      = oauth.CopilotPluginVersion
	copilotIntegrationID      = "vscode-chat"
	copilotAPIVersion         = oauth.CopilotAPIVersion       // Copilot API hosts
	copilotGitHubAPIVersion   = oauth.CopilotGitHubAPIVersion // api.github.com copilot_internal
	copilotOpenAIIntent       = "conversation-panel"
	copilotSessionRefreshSkew = 1 * time.Minute // Refresh shortly before expiry to avoid unnecessary token roundtrips.
)

// copilotHTTPClient is a shared HTTP client with transport-level timeouts.
//
// http.Client.Timeout is intentionally NOT set: it applies to the entire
// request lifetime including reading the streaming response body, and would
// abort legitimate long-running Copilot streams.
var copilotHTTPClient = newStreamingHTTPClient()

// CopilotProvider implements Provider using GitHub Copilot's OpenAI-compatible API.
type CopilotProvider struct {
	configuredHeaders  map[string]string
	privateCatalog     *copilotPrivateCatalog
	creds              *credentials.CopilotCredentials
	model              string
	effort             string // reasoning effort: "low", "medium", "high", "xhigh", or ""
	overrideBaseURL    string
	apiBaseURL         string            // Set from token exchange (business vs individual)
	sessionToken       string            // Copilot session token (different from OAuth token)
	sessionTokenExpiry time.Time         // When the session token expires
	fileUploadPolicy   *FileUploadPolicy // Provider-specific native file forwarding policy
	responsesClient    *ResponsesClient  // Shared client for Responses API (GPT-5+, codex)
}

// NewCopilotProvider creates a new Copilot provider.
// If credentials are not available or expired, it will prompt the user to authenticate, or
// return ErrSignInRequired when noLogin is set.
func NewCopilotProvider(model string, noLogin bool) (*CopilotProvider, error) {
	if model == "" {
		model = copilotDefaultModel
	}
	actualModel, effort := ParseModelEffort(model)

	// Try to load existing credentials
	creds, err := credentials.GetCopilotCredentials()
	if err != nil {
		// No credentials - prompt user to authenticate
		creds, err = login(noLogin, PromptForCopilotAuth)
		if err != nil {
			return nil, err
		}
	}

	// Check if token is expired (rare for GitHub tokens, but check anyway)
	if creds.IsExpired() {
		if !noLogin && !runtimeoutput.Active() {
			fmt.Println("Copilot token expired. Re-authentication required.")
		}
		creds, err = login(noLogin, PromptForCopilotAuth)
		if err != nil {
			return nil, err
		}
	}

	return &CopilotProvider{
		creds:  creds,
		model:  actualModel,
		effort: effort,
	}, nil
}

// NewCopilotProviderWithCreds creates a Copilot provider with pre-loaded credentials.
// This is used by the factory when credentials are already resolved.
func NewCopilotProviderWithCreds(creds *credentials.CopilotCredentials, model string) *CopilotProvider {
	if model == "" {
		model = copilotDefaultModel
	}
	actualModel, effort := ParseModelEffort(model)
	return &CopilotProvider{
		creds:  creds,
		model:  actualModel,
		effort: effort,
	}
}

// PromptForCopilotAuth prompts the user to authenticate with GitHub Copilot.
// Returns an error if running in a non-interactive context (e.g., scripts, CI).
// Exported so `term-llm auth login copilot` can drive the same flow used by
// lazy auth.
func PromptForCopilotAuth() (*credentials.CopilotCredentials, error) {
	if runtimeoutput.Active() {
		return nil, fmt.Errorf("Copilot authentication required; run 'term-llm auth login copilot' outside chat")
	}
	// Check if stdin is a terminal - if not, we can't do interactive auth
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, fmt.Errorf("Copilot authentication required but running in non-interactive mode.\n" +
			"Run 'term-llm auth login copilot' interactively first to authenticate")
	}

	fmt.Println("GitHub Copilot provider requires authentication.")
	fmt.Print("Press Enter to start device code authentication...")

	if err := waitForEnterOrInterrupt(); err != nil {
		return nil, err
	}

	// Wire Ctrl-C through to the OAuth wait so the user can cancel
	// while we're polling for the device-code grant.
	sigCtx, stopSig := signal.NotifyContext()
	defer stopSig()
	ctx, cancel := context.WithTimeout(sigCtx, 5*time.Minute)
	defer cancel()

	oauthCreds, err := oauth.AuthenticateCopilot(ctx)
	if err != nil {
		return nil, fmt.Errorf("authentication failed: %w", err)
	}

	// Convert oauth credentials to stored credentials format
	creds := &credentials.CopilotCredentials{
		AccessToken: oauthCreds.AccessToken,
		ExpiresAt:   oauthCreds.ExpiresAt,
	}

	// Save credentials
	if err := credentials.SaveCopilotCredentials(creds); err != nil {
		return nil, fmt.Errorf("failed to save credentials: %w", err)
	}

	fmt.Println("Authentication successful!")
	return creds, nil
}

func (p *CopilotProvider) Name() string {
	if p.effort != "" {
		return fmt.Sprintf("GitHub Copilot (%s, effort=%s)", p.model, p.effort)
	}
	return fmt.Sprintf("GitHub Copilot (%s)", p.model)
}

func (p *CopilotProvider) Credential() string {
	return "copilot"
}

func (p *CopilotProvider) Capabilities() Capabilities {
	return Capabilities{
		NativeWebSearch: false,
		NativeWebFetch:  false,
		ToolCalls:       true,
	}
}

// useResponsesAPI returns true if the model should use the Responses API.
// GPT-5+ models (including codex variants) require Responses API.
// Older models (gpt-4.1, claude-*, etc.) use Chat Completions.
// Note: gpt-5-mini is excluded as Copilot doesn't support it on Responses API.
func useResponsesAPI(model string) bool {
	model = strings.ToLower(model)
	// GPT-5 and above (gpt-5, gpt-5.2, gpt-5.2-codex, etc.)
	// Exclude gpt-5-mini which isn't supported on Copilot Responses API
	if strings.Contains(model, "gpt-5") && !strings.Contains(model, "gpt-5-mini") {
		return true
	}
	// Codex models explicitly
	if strings.Contains(model, "codex") {
		return true
	}
	// o1, o3, o4 reasoning models
	if strings.HasPrefix(model, "o1") || strings.HasPrefix(model, "o3") || strings.HasPrefix(model, "o4") {
		return true
	}
	return false
}

// ResetConversation clears server state for the Responses API client.
// Called on /clear or new conversation.
func (p *CopilotProvider) ResetConversation() {
	if p.responsesClient != nil {
		p.responsesClient.ResetConversation()
	}
}

func (p *CopilotProvider) isolateHelperConversation() Provider {
	clone := *p
	clone.responsesClient = cloneResponsesClientFreshConversation(p.responsesClient)
	return &clone
}

func (p *CopilotProvider) Stream(ctx context.Context, req Request) (Stream, error) {
	route := p.route(req)
	req.ReasoningEffort = route.effort
	req.MaxOutputTokens = ClampOutputTokens(req.MaxOutputTokens, route.model)
	if limit := p.outputLimit(route.model); limit > 0 && req.MaxOutputTokens > limit {
		req.MaxOutputTokens = limit
	}
	// Check if OAuth token is expired
	if p.creds.IsExpired() {
		return nil, fmt.Errorf("Copilot token expired (re-run with --provider copilot to re-authenticate)")
	}

	// Ensure we have a valid session token (refresh if expired or not initialized)
	if err := p.ensureValidSession(ctx); err != nil {
		return nil, fmt.Errorf("failed to initialize Copilot session: %w", err)
	}
	if err := p.validateInferenceHeaderScope(); err != nil {
		return nil, err
	}

	if route.responses {
		return p.streamResponses(ctx, req, route.model)
	}
	return p.streamChatCompletions(ctx, req, route.model)
}

// streamChatCompletions streams using the Chat Completions API for older models
func (p *CopilotProvider) streamChatCompletions(ctx context.Context, req Request, model string) (Stream, error) {
	// Build messages using OpenAI-compatible format
	messages := buildCompatMessages(req.Messages)
	if len(messages) == 0 {
		return nil, fmt.Errorf("no messages provided")
	}

	tools, err := buildCompatTools(req.Tools)
	if err != nil {
		return nil, err
	}

	chatReq := oaiChatRequest{
		Model:           model, // Use the model passed from Stream()
		Messages:        messages,
		Tools:           tools,
		ReasoningEffort: req.ReasoningEffort,
		Stream:          true,
		StreamOptions: &oaiStreamOptions{
			IncludeUsage: true,
		},
	}

	if req.ToolChoice.Mode != "" {
		chatReq.ToolChoice = buildCompatToolChoice(req.ToolChoice)
	}
	if req.ParallelToolCalls {
		chatReq.ParallelToolCalls = boolPtr(true)
	}
	if req.Temperature > 0 {
		v := float64(req.Temperature)
		chatReq.Temperature = &v
	}
	if req.TopP > 0 {
		v := float64(req.TopP)
		chatReq.TopP = &v
	}
	if req.MaxOutputTokens > 0 {
		v := req.MaxOutputTokens
		chatReq.MaxTokens = &v
	}

	body, err := json.Marshal(chatReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	if req.DebugRaw {
		var prettyBody bytes.Buffer
		json.Indent(&prettyBody, body, "", "  ")
		DebugRawSection(req.DebugRaw, "Copilot Request", prettyBody.String())
	}

	// Capture values needed by the goroutine
	apiURL := p.apiBaseURL + "/chat/completions"
	client := directEndpointClient(copilotHTTPClient, apiURL, true, p.inferenceConfiguredHeaders())
	sessionToken := p.sessionToken
	debugRaw := req.DebugRaw

	// Create async stream - HTTP request is made inside the goroutine to ensure
	// proper ownership of resp.Body (fixes potential resource leak)
	return newEventStream(ctx, func(ctx context.Context, send eventSender) error {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("failed to create request: %w", err)
		}

		// Set required Copilot headers
		setCopilotAPIHeaders(httpReq, sessionToken)
		httpReq.Header.Set("Copilot-Vision-Request", "true")
		httpReq.Header.Set("Accept", "text/event-stream")

		resp, err := proxyclient.Do(client, httpReq)
		if err != nil {
			return fmt.Errorf("Copilot API request failed: %w", err)
		}
		defer resp.Body.Close()

		// Check for error responses
		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(resp.Body)

			debugRawHTTPErrorResponse(debugRaw, "Copilot Error Response", resp, respBody)

			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return fmt.Errorf("Copilot authentication failed (status %d): token may be invalid or expired. Re-run with --provider copilot to re-authenticate", resp.StatusCode)
			}
			return newHTTPStatusError("Copilot", resp, respBody)
		}

		// TODO: Confirm GitHub Copilot's chat/completions stream always
		// terminates with [DONE], then switch RequireDone to true. The previous
		// parser accepted EOF without [DONE], so keep this lenient for now.
		decoder := newSSEDecoder(stream.LimitStalls(resp.Body, "Copilot SSE"), sseDecoderOptions{RequireDone: false, Transport: "Copilot SSE"})

		state := copilotChatStreamState{send: send, tools: newCompatToolState()}
		unmarshalErrors := 0
		for {
			eventType, data, err := decoder.Next()
			if err == io.EOF {
				return state.finish()
			}
			if err != nil {
				return fmt.Errorf("Copilot streaming error: %w", err)
			}

			if debugRaw {
				DebugRawSection(debugRaw, "Copilot SSE Event", string(data))
			}

			var chunk oaiChatResponse
			if err := json.Unmarshal(data, &chunk); err != nil {
				unmarshalErrors++
				if debugRaw {
					DebugRawSection(debugRaw, "Copilot SSE Parse Error", fmt.Sprintf("error: %v, data: %s", err, string(data)))
				}
				// Allow some parse errors (keepalives, partial data) but fail if too many
				if unmarshalErrors > 10 {
					return fmt.Errorf("too many SSE parse errors, last: %w", err)
				}
				continue
			}
			if err := state.consumeChunk(eventType, &chunk); err != nil {
				return err
			}
		}
	}), nil
}

type copilotChatStreamState struct {
	send           eventSender
	tools          *opencompat.CompatToolState
	lastUsage      *Usage
	termination    opencompat.ChatTermination
	sawVisibleText bool
}

func (s *copilotChatStreamState) consumeChunk(eventType string, chunk *oaiChatResponse) error {
	if chunk.Error != nil {
		return fmt.Errorf("Copilot API error: %s", chunk.Error.Message)
	}
	if eventType == "error" {
		return fmt.Errorf("Copilot API error: unknown error")
	}
	if usage := chunk.Usage; usage != nil {
		cached := usage.PromptTokensDetails.CachedTokens
		s.lastUsage = &Usage{
			// OpenAI prompt_tokens includes cached; subtract to get non-cached portion.
			InputTokens:            usage.PromptTokens - cached,
			OutputTokens:           usage.CompletionTokens,
			CachedInputTokens:      cached,
			ProviderRawInputTokens: usage.PromptTokens,
			ProviderTotalTokens:    usage.TotalTokens,
			ReasoningTokens:        usage.ReasoningTokenCount(),
		}
	}
	for _, choice := range chunk.Choices {
		s.termination.ObserveFinish(choice.FinishReason)
		delta := choice.Delta
		if delta == nil {
			continue
		}
		content, reasoning := s.termination.ObserveMessage(delta)
		if content != "" && !isLeadingReasoningWhitespaceArtifact(content, reasoning, s.sawVisibleText) {
			s.sawVisibleText = s.sawVisibleText || hasVisibleTextDelta(content)
			if err := s.send.Send(Event{Type: EventTextDelta, Text: content}); err != nil {
				return err
			}
		}
		if reasoning != "" {
			if err := s.send.Send(Event{Type: EventReasoningDelta, Text: reasoning, ReasoningKind: ReasoningKindRaw}); err != nil {
				return err
			}
		}
		if len(delta.ToolCalls) > 0 {
			s.tools.Add(delta.ToolCalls)
		}
	}
	return nil
}

func (s *copilotChatStreamState) finish() error {
	toolErr := s.tools.Validate()
	if toolErr == nil {
		for _, call := range s.tools.Calls() {
			if err := s.send.Send(Event{Type: EventToolCall, Tool: &call}); err != nil {
				return err
			}
		}
	}
	// Report usage even if tool validation failed, but don't send Done in that case.
	if s.lastUsage != nil {
		if err := s.send.Send(Event{Type: EventUsage, Use: s.lastUsage}); err != nil {
			return err
		}
	}
	if toolErr != nil {
		return toolErr
	}
	return s.send.Send(Event{Type: EventDone, TerminationReason: s.termination.Reason()})
}

// streamResponses streams using the Responses API for GPT-5+, codex, and reasoning models
func (p *CopilotProvider) streamResponses(ctx context.Context, req Request, model string) (Stream, error) {
	// Reuse client across requests (but server state is disabled for Copilot)
	endpoint := p.apiBaseURL + "/responses"
	if p.responsesClient == nil || p.responsesClient.BaseURL != endpoint {
		p.responsesClient = &ResponsesClient{
			BaseURL:       endpoint,
			GetAuthHeader: func() string { return "Bearer " + p.sessionToken },
			ExtraHeaders: map[string]string{
				"User-Agent":             copilotUserAgent,
				"Copilot-Integration-Id": copilotIntegrationID,
				"Editor-Version":         copilotEditorVersion,
				"Editor-Plugin-Version":  copilotPluginVersion,
				"Openai-Intent":          copilotOpenAIIntent,
				"X-Github-Api-Version":   copilotAPIVersion,
				"Copilot-Vision-Request": "true",
			},
			HTTPClient:         copilotHTTPClient,
			DisableServerState: true, // Copilot doesn't support previous_response_id

		}
		if err := p.responsesClient.SetConfiguredHeaders(p.inferenceConfiguredHeaders()); err != nil {
			p.responsesClient = nil
			return nil, err
		}
	}

	// Rebind closures to the current provider (including helper clones).
	p.responsesClient.GetAuthHeader = func() string { return "Bearer " + p.sessionToken }
	p.responsesClient.OnAuthRetry = func(retryCtx context.Context) error {
		return p.refreshResponsesSession(retryCtx, endpoint)
	}

	responsesReq := ResponsesRequest{
		Model:            model,
		Input:            BuildResponsesInputWithFilePolicy(req.Messages, p.effectiveFileUploadPolicy()),
		FileUploadPolicy: p.effectiveFileUploadPolicy(),
		Tools:            BuildResponsesTools(req.Tools),
		Include:          []string{"reasoning.encrypted_content"},
		PromptCacheKey:   req.SessionID,
		Stream:           true,
		SessionID:        req.SessionID,
	}

	if req.ToolChoice.Mode != "" {
		responsesReq.ToolChoice = BuildResponsesToolChoice(req.ToolChoice)
	}
	if req.ParallelToolCalls {
		responsesReq.ParallelToolCalls = boolPtr(true)
	}
	if req.Temperature > 0 {
		v := float64(req.Temperature)
		responsesReq.Temperature = &v
	}
	if req.TopP > 0 {
		v := float64(req.TopP)
		responsesReq.TopP = &v
	}
	if req.MaxOutputTokens > 0 {
		responsesReq.MaxOutputTokens = req.MaxOutputTokens
	}
	// Stream resolved the effort from the request, model suffix and catalog.
	responsesReq.Reasoning = &ResponsesReasoning{Summary: "auto"}
	if req.ReasoningEffort != "" {
		responsesReq.Reasoning.Effort = req.ReasoningEffort
	}

	return p.responsesClient.Stream(ctx, responsesReq, req.DebugRaw)
}

// copilotSessionTokenResponse represents the response from the Copilot token exchange endpoint
type copilotSessionTokenResponse struct {
	Token     string `json:"token"`
	ExpiresAt int    `json:"expires_at"`
	RefreshIn int    `json:"refresh_in"`
	Endpoints struct {
		API string `json:"api"`
	} `json:"endpoints"`
}

// copilotAPIError represents an error response from the Copilot API with status code.
type copilotAPIError struct {
	*HTTPStatusError
}

func newCopilotAPIError(resp *http.Response, body []byte) *copilotAPIError {
	return &copilotAPIError{HTTPStatusError: newHTTPStatusError("Copilot", resp, body)}
}

// ensureValidSession ensures we have a valid session token, refreshing if needed.
// Session tokens typically expire after ~25 minutes.
func (p *CopilotProvider) ensureValidSession(ctx context.Context) error {
	if p.creds.Delegated() {
		return p.refreshSession(ctx)
	}
	// Check if we need to refresh (no token, missing expiry, or close to expiry).
	if p.sessionToken == "" || p.sessionTokenExpiry.IsZero() || time.Until(p.sessionTokenExpiry) <= copilotSessionRefreshSkew {
		return p.refreshSession(ctx)
	}
	return nil
}

// refreshSession fetches a new session token from the Copilot API.
func (p *CopilotProvider) refreshSession(ctx context.Context) error {
	if p.creds.Delegated() {
		p.sessionToken = p.creds.AccessToken
		p.sessionTokenExpiry = time.Unix(p.creds.ExpiresAt, 0)
		return nil
	}
	tokenResp, err := p.fetchCopilotTokenInfo(ctx)
	if err != nil {
		return err
	}
	if p.overrideBaseURL != "" {
		p.apiBaseURL = p.overrideBaseURL
	} else if tokenResp.Endpoints.API != "" {
		p.apiBaseURL = tokenResp.Endpoints.API
	} else {
		p.apiBaseURL = copilotDefaultAPIURL
	}
	p.sessionToken = tokenResp.Token
	// ExpiresAt is a Unix timestamp
	p.sessionTokenExpiry = time.Unix(int64(tokenResp.ExpiresAt), 0)
	return nil
}

func (p *CopilotProvider) validateInferenceHeaderScope() error {
	if len(p.configuredHeaders) != 0 && !p.trustedInferenceRoot() {
		return fmt.Errorf("Copilot selected an API root that is not trusted for configured headers; set providers.<name>.base_url explicitly to the intended inference API root")
	}
	return nil
}

// refreshResponsesSession cannot replay a request when a refreshed token is
// for a different API root. The next Stream will construct a scoped client for it.
func (p *CopilotProvider) refreshResponsesSession(ctx context.Context, endpoint string) error {
	if err := p.refreshSession(ctx); err == nil {
		if err := p.validateInferenceHeaderScope(); err != nil {
			return err
		}
		if p.apiBaseURL+"/responses" != endpoint {
			return fmt.Errorf("Copilot API endpoint changed during session refresh; retry the request")
		}
		return nil
	}
	if clearErr := credentials.ClearCopilotCredentials(); clearErr != nil {
		return fmt.Errorf("Copilot session expired and failed to clear credentials: %w", clearErr)
	}
	return fmt.Errorf("Copilot session expired — please re-run your command to re-authenticate")
}

// setCopilotAPIHeaders sets the standard headers required for Copilot API requests.
func setCopilotAPIHeaders(req *http.Request, token string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", copilotUserAgent)
	req.Header.Set("Copilot-Integration-Id", copilotIntegrationID)
	req.Header.Set("Editor-Version", copilotEditorVersion)
	req.Header.Set("Editor-Plugin-Version", copilotPluginVersion)
	req.Header.Set("Openai-Intent", copilotOpenAIIntent)
	req.Header.Set("X-Github-Api-Version", copilotAPIVersion)
}

// setGitHubAPIHeaders sets the standard headers required for GitHub API requests.
func (p *CopilotProvider) setGitHubAPIHeaders(req *http.Request) {
	req.Header.Set("Authorization", "token "+p.creds.AccessToken)
	req.Header.Set("User-Agent", copilotUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Github-Api-Version", copilotGitHubAPIVersion)
	req.Header.Set("Editor-Version", copilotEditorVersion)
	req.Header.Set("Editor-Plugin-Version", copilotPluginVersion)
}

// fetchCopilotTokenInfo gets the token exchange response (used for endpoint info and session token)
func (p *CopilotProvider) fetchCopilotTokenInfo(ctx context.Context) (*copilotSessionTokenResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "GET", copilotTokenURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set required GitHub API headers (using OAuth token)
	p.setGitHubAPIHeaders(httpReq)

	resp, err := proxyclient.Do(copilotHTTPClient, httpReq)
	if err != nil {
		return nil, fmt.Errorf("Copilot token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, newCopilotAPIError(resp, body)
	}

	var tokenResp copilotSessionTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to decode token response: %w", err)
	}

	return &tokenResp, nil
}

// SetBaseURL overrides the inference API, not the GitHub token exchange.
func (p *CopilotProvider) SetBaseURL(baseURL string) {
	override := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if override == "" && p.overrideBaseURL != "" {
		// Re-resolve the native API root before reusing the session. Otherwise
		// a cleared override could still populate the native catalog.
		p.sessionTokenExpiry = time.Time{}
	}
	p.overrideBaseURL = override
	if override != "" {
		p.apiBaseURL = override
	}
}
