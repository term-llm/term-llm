package responsesproviders

import (
	"net/http"

	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// directEndpointClient deliberately leaves delegated requests to the proxy.
// The proxy owns its upstream endpoint configuration and identity.
func directEndpointClient(client *http.Client, root string, exact bool, extras map[string]string) *http.Client {
	if len(extras) > 0 {
		if _, bound := proxyclient.Lookup(root); !bound {
			return providerhttp.WithHeaders(client, root, exact, extras)
		}
	}
	return client
}

// SetConfiguredHeaders sets extras for the ChatGPT inference and model APIs,
// not for the OAuth endpoints or separate account services.
func (p *ChatGPTProvider) SetConfiguredHeaders(headers map[string]string) error {
	if err := configureHeaders(&p.configuredHeaders, headers, providerspec.TypeChatGPT); err != nil {
		return err
	}
	p.updateDisplayName()
	return nil
}

// SetConfiguredHeaders sets extras for Grok's inference and model APIs.
func (p *GrokProvider) SetConfiguredHeaders(headers map[string]string) error {
	return configureHeaders(&p.configuredHeaders, headers, providerspec.TypeGrok)
}

// SetConfiguredHeaders sets extras for Copilot's session-selected inference
// API. These never apply to GitHub, including the session token exchange.
func (p *CopilotProvider) SetConfiguredHeaders(headers map[string]string) error {
	return configureHeaders(&p.configuredHeaders, headers, providerspec.TypeCopilot)
}

func configureHeaders(dst *map[string]string, headers map[string]string, kind providerspec.Type) error {
	reserved := append(providerspec.ManagedHeaders(kind), "Origin", "session_id", "User-Agent")
	normalized, err := providerhttp.NormalizeHeaders(headers, reserved...)
	if err == nil {
		*dst = normalized
	}
	return err
}

// SetConfiguredHeaders installs extras on the four explicitly bound OpenCode
// Go protocols and the live /models API, but not the external model catalog.
func (p *OpenCodeGoProvider) SetConfiguredHeaders(headers map[string]string) error {
	var extras map[string]string
	if err := configureHeaders(&extras, headers, providerspec.TypeOpenCodeGo); err != nil {
		return err
	}
	messagesBase, _, err := openCodeGoProtocolRoots(p.baseURL)
	if err != nil {
		return err
	}
	if _, bound := proxyclient.Lookup(p.baseURL); bound {
		extras = nil
	}
	if err := p.chat.SetConfiguredHeaders(extras); err != nil {
		return err
	}
	if err := p.responses.SetConfiguredHeaders(extras); err != nil {
		return err
	}
	if err := p.gemini.SetConfiguredHeaders(extras); err != nil {
		return err
	}
	messagesClient := directEndpointClient(p.httpClient, messagesBase, false, extras)
	p.messages = newOpenCodeGoAnthropicProvider(p.apiKey, messagesBase, p.model, messagesClient)
	p.catalog = sharedOpenCodeGoCatalogWithHeaders(p.apiKey, p.baseURL, extras)
	return nil
}

func (p *CopilotProvider) inferenceConfiguredHeaders() map[string]string {
	if p.trustedInferenceRoot() {
		return p.configuredHeaders
	}
	return nil
}

func (p *CopilotProvider) trustedInferenceRoot() bool {
	if p.overrideBaseURL != "" && providerhttp.SameRoot(p.overrideBaseURL, p.apiBaseURL) {
		return true
	}
	// The token service can select the native inference tier. Only the known
	// API roots are trusted to receive extras without an explicit override.
	for _, root := range []string{copilotDefaultAPIURL, "https://api.business.githubcopilot.com", "https://api.enterprise.githubcopilot.com"} {
		if providerhttp.SameRoot(root, p.apiBaseURL) {
			return true
		}
	}
	return false
}
