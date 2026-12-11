package responses

import (
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// SetConfiguredHeaders installs endpoint extras before the client starts serving requests.
// Provider identity and per-request protocol headers remain separate from the extras.
func (c *ResponsesClient) SetConfiguredHeaders(headers map[string]string) error {
	owned := []string{"OpenAI-Beta", "Origin", "session_id"}
	for key := range c.ExtraHeaders {
		owned = append(owned, key)
	}
	normalized, err := providerhttp.NormalizeHeaders(headers, owned...)
	if err == nil {
		c.configuredHeaders = normalized
	}
	return err
}

// SetPlatformHeaders installs OpenAI Platform endpoint headers, including
// the explicit beta extension used alongside request-specific feature betas.
func (c *ResponsesClient) SetPlatformHeaders(headers map[string]string) error {
	normalized, err := providerhttp.NormalizeHeaders(headers, "Origin", "session_id")
	if err == nil {
		c.configuredHeaders = normalized
	}
	return err
}

func (c *ResponsesClient) directConfiguredHeaders() map[string]string {
	if len(c.configuredHeaders) == 0 {
		return nil
	}
	if _, bound := proxyclient.Lookup(c.BaseURL); bound || !providerhttp.SameRoot(c.BaseURL, c.BaseURL) {
		return nil
	}
	return c.configuredHeaders
}

func (c *ResponsesClient) configuredHTTPClient() *http.Client {
	client := c.HTTPClient
	if client == nil {
		client = defaultHTTPClient()
	}
	return providerhttp.WithHeaders(client, c.BaseURL, true, c.directConfiguredHeaders())
}

func (c *ResponsesClient) applyHTTPHeaders(header http.Header, request map[string]string) {
	applyResponsesHeaders(header, c.ExtraHeaders, request)
	if beta := headerValueFold(c.directConfiguredHeaders(), "OpenAI-Beta"); beta != "" {
		header.Set("OpenAI-Beta", composeBetaHeader(beta, header.Get("OpenAI-Beta")))
	}
}

func (c *ResponsesClient) doConfiguredRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := proxyclient.Do(client, req)
	// Platform beta is merged with protocol betas before the request reaches
	// the transport; its configured part was not added by WithHeaders.
	if beta := headerValueFold(c.directConfiguredHeaders(), "OpenAI-Beta"); beta != "" {
		resp = providerhttp.WithErrorDiagnostics(resp, map[string]string{"OpenAI-Beta": beta})
	}
	return resp, err
}

func (c *ResponsesClient) configuredWebSocketHeaders() map[string]string {
	headers := c.directConfiguredHeaders()
	if len(headers) == 0 {
		return nil
	}
	expected, err := responsesWebSocketURL(c.BaseURL)
	if err != nil {
		return nil
	}
	endpoint := c.WebSocketURL
	if endpoint == "" {
		endpoint = expected
	}
	if _, bound := proxyclient.Lookup(endpoint); bound || !providerhttp.SameRoot(expected, endpoint) {
		return nil
	}
	return headers
}

// headerValueFold returns the value of name in headers, matching the key
// case-insensitively.
func headerValueFold(headers map[string]string, name string) string {
	if value, ok := headers[name]; ok {
		return value
	}
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}
