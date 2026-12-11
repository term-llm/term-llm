package video

import (
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/venice"
)

// NewConfiguredVeniceProvider configures the Venice video API root.
func NewConfiguredVeniceProvider(cfg *config.Config, apiKey string) (*VeniceProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("venice", "image.venice.base_url", cfg.Image.Venice.BaseURL, veniceBaseURL, cfg.Image.Venice.Headers)
	if err != nil {
		return nil, err
	}
	p := NewVeniceProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL
	p.catalogScope = venice.CatalogScope(endpoint, apiKey)
	return p, nil
}
