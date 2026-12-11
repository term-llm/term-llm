package proxyprofile

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"golang.org/x/net/http/httpguts"
	"gopkg.in/yaml.v3"
)

const maxClientProviderHeaders = 32

// ForbiddenUpstreamHeader reports transport, forwarding and proxy-private
// headers that no route or provider may set upstream.
func ForbiddenUpstreamHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "connection", "proxy-connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade", "content-length", "forwarded", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip", "x-original-url", "x-rewrite-url", "cookie":
		return true
	}
	return strings.HasPrefix(strings.ToLower(name), "x-term-llm-proxy-")
}

// Credentials belong in a route's stored-secret substitution, never in a
// provider literal.
var credentialClientHeaders = map[string]bool{
	"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true,
}

// clientHeaderProblem explains why a provider header cannot be a static
// literal injected by the proxy, or returns "".
func clientHeaderProblem(name, value string) string {
	switch {
	case !httpguts.ValidHeaderFieldName(name):
		return fmt.Sprintf("header %q is not a valid header name", name)
	case credentialClientHeaders[strings.ToLower(name)] || ForbiddenUpstreamHeader(name):
		return fmt.Sprintf("header %q is managed by the proxy route; store credentials as a secret on the route's Connection settings", name)
	case strings.Contains(value, "$(") || strings.Contains(value, "${"):
		return fmt.Sprintf("header %q looks like a shell or env expansion; the proxy sends literal values only", name)
	case !httpguts.ValidHeaderFieldValue(value) || len(value) > 16<<10:
		return fmt.Sprintf("header %q has an invalid value", name)
	}
	return ""
}

// cleanImportedHeaders drops header entries a pasted local config may carry
// but the proxy cannot inject as literals (credentials, expansions). It
// returns nil when nothing remains, plus the dropped "headers.<name>" keys.
func cleanImportedHeaders(mapping *yaml.Node) (*yaml.Node, []string) {
	kept := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	var dropped []string
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		kNode, vNode := mapping.Content[i], mapping.Content[i+1]
		if vNode.Kind == yaml.ScalarNode && clientHeaderProblem(kNode.Value, vNode.Value) != "" {
			dropped = append(dropped, "headers."+kNode.Value)
			continue
		}
		kept.Content = append(kept.Content, kNode, vNode)
	}
	if len(kept.Content) == 0 {
		return nil, dropped
	}
	return kept, dropped
}

func (c ClientProviderConfig) validateHeaders() error {
	if len(c.Headers) > maxClientProviderHeaders {
		return fmt.Errorf("at most %d headers", maxClientProviderHeaders)
	}
	seen := make(map[string]bool, len(c.Headers))
	names := make([]string, 0, len(c.Headers))
	for name := range c.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if problem := clientHeaderProblem(name, c.Headers[name]); problem != "" {
			return errors.New(problem)
		}
		lower := strings.ToLower(name)
		if seen[lower] {
			return fmt.Errorf("header %q is listed more than once", name)
		}
		seen[lower] = true
	}
	return nil
}

// Advertised returns the config clients may see. Headers are injected by the
// proxy itself, so they are omitted; a headers-only config becomes nil.
func (c *ClientProviderConfig) Advertised() *ClientProviderConfig {
	if c == nil || len(c.Headers) == 0 {
		return c
	}
	out := *c
	out.Headers = nil
	if out.IsZero() {
		return nil
	}
	return &out
}

// MergeUpstreamHeaders returns route headers plus this provider's static
// headers for names the route does not already set. The input is not mutated.
func (c *ClientProviderConfig) MergeUpstreamHeaders(route http.Header) http.Header {
	if c == nil || len(c.Headers) == 0 {
		return route
	}
	merged := route.Clone()
	if merged == nil {
		merged = make(http.Header, len(c.Headers))
	}
	for name, value := range c.Headers {
		if merged.Values(name) == nil {
			merged.Set(name, value)
		}
	}
	return merged
}
