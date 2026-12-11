package proxy

import (
	"fmt"
	"maps"
	"net/url"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
)

const relayFamily = "relay"

func validateRelay(p Provider, routes []Route) error {
	if len(routes) != 1 || p.Client != nil {
		return fmt.Errorf("relay providers must own exactly one route and have no client configuration")
	}
	r := routes[0]
	switch {
	case r.Profile != "" || len(r.Rules) != 0 || r.Account != "" || r.WebSocket:
		return fmt.Errorf("relay routes cannot have a profile, subpath rules, an account or WebSocket")
	case r.Usage != "" && r.Usage != "off", r.Billing != "" && r.Billing != "unspecified":
		return fmt.Errorf("relay routes require usage off and unspecified billing")
	case r.AllowHTTP || !strings.HasPrefix(r.Upstream, "https://") || strings.ContainsAny(r.Upstream, "?#"):
		return fmt.Errorf("relay routes require one HTTPS upstream without a query or fragment; allow_insecure_http is not permitted")
	case len(r.Allow) == 0:
		return fmt.Errorf("relay routes require at least one allow entry")
	case r.Redirects != "" && r.Redirects != "refuse":
		return fmt.Errorf("relay routes must refuse redirects")
	case r.RateLimitPerMinute != nil && (*r.RateLimitPerMinute < 1 || *r.RateLimitPerMinute > 100000):
		return fmt.Errorf("rate_limit_per_minute must be between 1 and 100000")
	}
	for _, entry := range r.Allow {
		if strings.HasPrefix(entry, "TRACE ") {
			return fmt.Errorf("TRACE is not allowed on relay routes")
		}
	}
	return grantscope.ValidateSlots(r.ClientValues, r.CallerAuth.Header, maps.Keys(r.SetHeaders))
}

func (r activeRoute) relayHeaders() forwardhttp.RelayHeaders {
	return forwardhttp.RelayHeaders{Auth: r.CallerAuth.Header, Fixed: r.headers, Slots: r.ClientValues}
}

// Use the same redaction as paths without interpreting literal percent escapes.
func (s *Service) relayHistoryRedactor(token string, snap *snapshot) func(string) string {
	return func(value string) string { return s.redactPath(url.PathEscape(value), token, snap) }
}
