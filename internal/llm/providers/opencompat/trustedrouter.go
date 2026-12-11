package opencompat

import (
	"github.com/term-llm/term-llm/internal/config"
)

const trustedRouterBaseURL = "https://api.trustedrouter.com/v1"

// TrustedRouterProvider talks to TrustedRouter's OpenAI-compatible API. Its
// public /models listing carries context_length, which the shared
// OpenAI-compatible ListModels already parses.
type TrustedRouterProvider struct {
	*OpenAICompatProvider
}

func NewTrustedRouterProvider(apiKey, model string) *TrustedRouterProvider {
	apiKey = config.NormalizeVeniceAPIKey(apiKey)
	if model == "" {
		model = config.DefaultProviderModel("trustedrouter")
	}
	return &TrustedRouterProvider{OpenAICompatProvider: NewOpenAICompatProvider(trustedRouterBaseURL, apiKey, model, "TrustedRouter")}
}

func (p *TrustedRouterProvider) Capabilities() Capabilities {
	return Capabilities{
		NativeWebSearch:    false,
		NativeWebFetch:     false,
		ToolCalls:          true,
		SupportsToolChoice: true,
	}
}
