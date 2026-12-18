package opencompat

import (
	"github.com/term-llm/term-llm/internal/config"
)

const hopscotchBaseURL = "https://api.hopscotchlabs.ai/v1"

// HopscotchProvider talks to Hopscotch's OpenAI-compatible router. Model ids
// are pinned provider/model strings (for example z-ai/glm-5.3), and /models
// needs the API key.
type HopscotchProvider struct {
	*OpenAICompatProvider
}

func NewHopscotchProvider(apiKey, model string) *HopscotchProvider {
	apiKey = config.NormalizeVeniceAPIKey(apiKey)
	if model == "" {
		model = config.DefaultProviderModel("hopscotch")
	}
	return &HopscotchProvider{OpenAICompatProvider: NewOpenAICompatProvider(hopscotchBaseURL, apiKey, model, "Hopscotch")}
}

func (p *HopscotchProvider) Capabilities() Capabilities {
	return Capabilities{
		NativeWebSearch:    false,
		NativeWebFetch:     false,
		ToolCalls:          true,
		SupportsToolChoice: true,
	}
}
