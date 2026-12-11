package config

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// OpenAIEndpoint returns this provider entry's OpenAI Platform endpoint:
// base_url (falling back to OPENAI_BASE_URL, then the public API root) and
// headers (with OpenAI-Organization/OpenAI-Project falling back to
// OPENAI_ORG_ID/OPENAI_PROJECT_ID). Lazy values must already be resolved with
// ResolveForInference.
func (cfg *ProviderConfig) OpenAIEndpoint() openaiapi.Endpoint {
	if cfg == nil {
		return openaiapi.Resolve(openaiapi.Endpoint{})
	}
	if _, bound := proxyclient.Lookup(cfg.BaseURL); bound || cfg.ProxyBinding != "" {
		return openaiapi.Endpoint{BaseURL: cfg.BaseURL}
	}
	return openaiapi.Resolve(openaiapi.Endpoint{BaseURL: cfg.BaseURL, Headers: cfg.Headers})
}

// OpenAIEndpoint returns the OpenAI Platform endpoint for API-key features
// without their own provider entry (embeddings, images, transcription). It
// reuses providers.openai base_url and headers when that entry is the native
// OpenAI provider, so one setting scopes every OpenAI API-key request. Only
// those fields are resolved; the entry's api_key is left untouched.
func (c *Config) OpenAIEndpoint() (openaiapi.Endpoint, error) {
	return c.OpenAIEndpointForFeature("providers.openai.base_url", "", nil)
}

// ResolveHeaderValues resolves each configured header value (${ENV}, $(),
// op://, file://, srv://). Headers whose value resolves to blank are dropped.
// Errors name the failing header as "headers.<name>: ..." without its value.
func ResolveHeaderValues(headers map[string]string, reserved ...string) (map[string]string, error) {
	raw, err := providerhttp.NormalizeHeaderOverrides(headers, reserved...)
	if err != nil {
		return nil, err
	}
	resolved := make(map[string]string, len(raw))
	for key, ref := range raw {
		value, err := Cred(ref).Resolve()
		if err != nil {
			return nil, fmt.Errorf("headers.%s: could not resolve value from %s", key, headerValueSource(ref))
		}
		if value != "" {
			resolved[key] = value
		}
	}
	return providerhttp.NormalizeHeaders(resolved)
}

// Do not wrap resolver errors: they may include secret reference paths,
// command lines, or subprocess output. Report only the source category.
func headerValueSource(ref string) string {
	switch {
	case strings.HasPrefix(ref, "file://"):
		return "a file reference"
	case strings.HasPrefix(ref, "op://"):
		return "a vault reference"
	case strings.HasPrefix(ref, "srv://"):
		return "a service reference"
	case strings.HasPrefix(ref, "$("):
		return "a command"
	default:
		return "configuration"
	}
}

// ResolveOpenAIHeaders resolves configured header values and adds
// OpenAI-Organization/OpenAI-Project from OPENAI_ORG_ID/OPENAI_PROJECT_ID when
// they are not configured. It is for OpenAI API-key clients that keep their
// own base URL setting (live voice, classify).
func ResolveOpenAIHeaders(headers map[string]string) (map[string]string, error) {
	resolved, err := ResolveHeaderValues(headers)
	if err != nil {
		return nil, err
	}
	return openaiapi.Resolve(openaiapi.Endpoint{Headers: resolved}).Headers, nil
}
