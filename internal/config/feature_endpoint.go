package config

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// ResolveFeatureEndpoint selects a feature override, matching native provider
// root, or fallback. Feature-local headers override inherited headers at the
// same endpoint. Credential lookup stays with the feature. An override never
// evaluates an unused deferred provider root or header.
func (c *Config) ResolveFeatureEndpoint(provider, path, override, fallback string, headers map[string]string) (providerhttp.Endpoint, error) {
	var pc *ProviderConfig
	if c != nil {
		if candidate := c.GetProviderConfig(provider); candidate != nil && string(InferProviderType(provider, candidate.Type)) == provider {
			pc = candidate
		}
	}
	return resolveFeatureEndpoint(pc, providerspec.ManagedHeaders(ProviderType(provider)), "providers."+provider+".base_url", path, override, fallback, headers)
}

func resolveFeatureEndpoint(pc *ProviderConfig, reserved []string, sourcePath, featurePath, override, fallback string, configured map[string]string) (providerhttp.Endpoint, error) {
	base, err := ResolveBaseURL(featurePath, override, "")
	if err != nil {
		return providerhttp.Endpoint{}, err
	}
	var inherited map[string]string
	if pc != nil {
		if base == "" {
			base, err = ResolveBaseURL(sourcePath, pc.BaseURL, fallback)
			if err != nil {
				return providerhttp.Endpoint{}, err
			}
			inherited = pc.Headers
		} else if strings.TrimSpace(override) == strings.TrimSpace(pc.BaseURL) {
			inherited = pc.Headers
		} else if !Cred(pc.BaseURL).IsDeferred() {
			source, sourceErr := ResolveBaseURL(sourcePath, pc.BaseURL, fallback)
			if sourceErr == nil && providerhttp.SameRoot(source, base) {
				inherited = pc.Headers
			}
		}
	}
	if base == "" {
		base, err = ResolveBaseURL(featurePath, "", fallback)
		if err != nil {
			return providerhttp.Endpoint{}, err
		}
	}
	if _, delegated := proxyclient.Lookup(base); delegated {
		return providerhttp.Endpoint{BaseURL: base}, nil
	}
	values, err := mergeEndpointHeaders(inherited, configured, pc != nil && pc.HeadersResolved(), reserved)
	if err != nil {
		return providerhttp.Endpoint{}, fmt.Errorf("%s: %w", strings.TrimSuffix(featurePath, ".base_url"), err)
	}
	return providerhttp.Endpoint{BaseURL: base, Headers: values}, nil
}

func mergeEndpointHeaders(inherited, configured map[string]string, inheritedResolved bool, reserved []string) (map[string]string, error) {
	base, err := providerhttp.NormalizeHeaderOverrides(inherited, reserved...)
	if err != nil {
		return nil, err
	}
	extra, err := providerhttp.NormalizeHeaderOverrides(configured, reserved...)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = make(map[string]string, len(extra))
	}
	if !inheritedResolved {
		for key, value := range extra {
			base[key] = value
		}
		return ResolveHeaderValues(base)
	}
	resolved, err := ResolveHeaderValues(extra)
	if err != nil {
		return nil, err
	}
	for key := range extra {
		delete(base, key)
	}
	for key, value := range resolved {
		base[key] = value
	}
	return providerhttp.NormalizeHeaders(base)
}

// OpenAIEndpointForFeature also supplies the Platform defaults, unless the
// endpoint is delegated (where the proxy owns all upstream extras).
func (c *Config) OpenAIEndpointForFeature(path, raw string, headers map[string]string) (openaiapi.Endpoint, error) {
	fallback := openaiapi.Resolve(openaiapi.Endpoint{}).BaseURL
	e, err := c.ResolveFeatureEndpoint("openai", path, raw, fallback, headers)
	if err != nil {
		return openaiapi.Endpoint{}, err
	}
	return OpenAIPlatformFeatureEndpoint(e, headers), nil
}

// OpenAIPlatformFeatureEndpoint applies Platform defaults to an already
// resolved feature connection without undoing an explicit header suppression.
func OpenAIPlatformFeatureEndpoint(e providerhttp.Endpoint, headers map[string]string) openaiapi.Endpoint {
	platform := openaiapi.Endpoint{BaseURL: e.BaseURL, Headers: e.Headers}
	if _, delegated := proxyclient.Lookup(e.BaseURL); delegated {
		return platform
	}
	platform = openaiapi.Resolve(platform)
	for name := range headers {
		name = http.CanonicalHeaderKey(strings.TrimSpace(name))
		if _, configured := e.Headers[name]; !configured {
			for resolved := range platform.Headers {
				if strings.EqualFold(name, resolved) {
					delete(platform.Headers, resolved)
				}
			}
		}
	}
	return platform
}
