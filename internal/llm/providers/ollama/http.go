package ollama

import (
	"fmt"
	"net/http"

	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func requestHeaders(opts Options) map[string]string {
	// Config callers validate up front; direct callers get only the safe subset.
	headers, _ := providerhttp.NormalizeHeaders(opts.Headers)
	if opts.APIKey != "" {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["Authorization"] = "Bearer " + opts.APIKey
	}
	return headers
}

func (p *Provider) do(req *http.Request) (*http.Response, error) {
	client := currentHTTPClient()
	binding, bound := proxyclient.Lookup(req.URL.String())
	if binding.Root != p.proxyRoot {
		// A newly registered or more-specific delegation must not populate
		// this instance's cache or capability map under the previous identity.
		return nil, fmt.Errorf("Ollama API request does not match the provider's proxy binding")
	}
	if bound {
		// Delegated connections use only the proxy's caller identity. The proxy
		// owns the upstream headers and credential and disallows redirects.
		return proxyclient.Do(client, req)
	}
	return providerhttp.WithHeaders(client, p.baseURL, false, p.headers).Do(req)
}
