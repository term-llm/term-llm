package responsesproviders

import (
	"strings"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// NewCopilotProviderWithBaseURL selects delegated auth before the native
// constructor can read or prompt for a local GitHub login.
func NewCopilotProviderWithBaseURL(model, baseURL string, noLogin bool) (*CopilotProvider, error) {
	baseURL = strings.TrimSpace(baseURL)
	if binding, ok := proxyclient.Lookup(baseURL); ok && binding.Kind == "copilot" {
		creds, err := credentials.GetCopilotCredentialsForEndpoint(baseURL)
		if err != nil {
			return nil, err
		}
		provider := NewCopilotProviderWithCreds(creds, model)
		provider.SetBaseURL(baseURL)
		return provider, nil
	}
	provider, err := NewCopilotProvider(model, noLogin)
	if err != nil {
		return nil, err
	}
	provider.SetBaseURL(baseURL)
	return provider, nil
}
