package audio

import (
	"strings"

	"github.com/term-llm/term-llm/internal/config"
)

// NewConfiguredVeniceProvider configures the Venice speech API root.
func NewConfiguredVeniceProvider(cfg *config.Config, apiKey string) (*VeniceProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("venice", "audio.venice.base_url", cfg.Audio.Venice.BaseURL, veniceBaseURL, cfg.Audio.Venice.Headers)
	if err != nil {
		return nil, err
	}
	p := NewVeniceProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL
	return p, nil
}

// NewConfiguredGeminiProvider configures the Gemini speech API root.
func NewConfiguredGeminiProvider(cfg *config.Config, apiKey string) (*GeminiProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("gemini", "audio.gemini.base_url", cfg.Audio.Gemini.BaseURL, strings.TrimSuffix(geminiBaseURL, "/models"), cfg.Audio.Gemini.Headers)
	if err != nil {
		return nil, err
	}
	p := NewGeminiProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL + "/models"
	return p, nil
}

// NewConfiguredElevenLabsProvider configures the ElevenLabs speech API root.
func NewConfiguredElevenLabsProvider(cfg *config.Config, apiKey string) (*ElevenLabsProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("elevenlabs", "audio.elevenlabs.base_url", cfg.Audio.ElevenLabs.BaseURL, elevenLabsBaseURL, cfg.Audio.ElevenLabs.Headers)
	if err != nil {
		return nil, err
	}
	p := NewElevenLabsProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL
	return p, nil
}
