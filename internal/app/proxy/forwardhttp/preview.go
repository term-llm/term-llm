package forwardhttp

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/pathpolicy"
	"golang.org/x/net/http/httpguts"
)

func credentialHeader(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "api-key", "x-api-key", "x-goog-api-key":
		return true
	}
	return false
}

type Preview struct {
	Allowed        bool              `json:"allowed"`
	Reason         string            `json:"reason,omitempty"`
	MatchedEntry   string            `json:"matched_entry,omitempty"`
	UpstreamURL    string            `json:"upstream_url,omitempty"`
	ManagedHeaders map[string]string `json:"managed_headers"`
}

func PreviewURL(method, path string) (*url.URL, bool) {
	u, err := url.ParseRequestURI(path)
	return u, err == nil && !u.IsAbs() && !strings.Contains(path, "#") && pathpolicy.Safe(u.EscapedPath()) &&
		httpguts.ValidHeaderFieldName(method) && len(method) <= 64
}

func (h RelayHeaders) Preview(target, u *url.URL, method string, allow []string, fixed map[string]HeaderRule, values map[string]string, enabled, granted, revoked bool, mask func(string) string) Preview {
	out := Preview{MatchedEntry: pathpolicy.MatchedEntry(allow, method, u.EscapedPath()), ManagedHeaders: make(map[string]string)}
	for name, rule := range fixed {
		value := "[redacted]"
		if rule.Value != nil && !credentialHeader(name) && !strings.EqualFold(name, h.Auth) {
			value = mask(*rule.Value)
		}
		out.ManagedHeaders[http.CanonicalHeaderKey(name)] = value
	}
	if !revoked && granted {
		for h, value := range values {
			out.ManagedHeaders[h] = mask(value)
		}
	}
	if h.QueryAllowed(u.RawQuery) {
		out.UpstreamURL = mask(DestinationURL(target, strings.TrimPrefix(u.EscapedPath(), "/"), u).String())
	}
	switch {
	case out.UpstreamURL == "":
		out.Reason = "query_rejected"
	case revoked:
		out.Reason = "client_revoked"
	case !granted:
		out.Reason = "needs_approval"
	case !enabled:
		out.Reason = "route_disabled"
	case out.MatchedEntry == "":
		out.Reason = "policy_denied"
	default:
		out.Allowed = true
	}
	return out
}
