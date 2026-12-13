package forwardhttp

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"golang.org/x/net/http/httpguts"
)

type HeaderRule struct {
	Secret string  `json:"secret,omitempty" yaml:"secret,omitempty"`
	Prefix string  `json:"prefix,omitempty" yaml:"prefix,omitempty"`
	Value  *string `json:"value,omitempty" yaml:"value,omitempty"`
}

// Origin normalizes an HTTP(S) upstream origin, including the effective port.
func Origin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("upstream must be an HTTP(S) URL without userinfo, query or fragment")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("upstream port must be between 1 and 65535")
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		// Canonicalize IP spelling without lowercasing case-sensitive IPv6 zones.
		host = ip.String()
	} else {
		host = strings.ToLower(host)
	}
	return (&url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(host, strconv.Itoa(n))}).String(), nil
}

func ValidHeader(h string) bool {
	return httpguts.ValidHeaderFieldName(h) && !proxyprofile.ForbiddenUpstreamHeader(h)
}
func CompileHeaders(rules map[string]HeaderRule, enabled bool, knownSecret func(string) bool, lookup func(string) (string, bool)) (http.Header, error) {
	if len(rules) > 32 {
		return nil, fmt.Errorf("at most 32 header substitutions")
	}
	headers := make(http.Header)
	keys := make([]string, 0, len(rules))
	for key := range rules {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		rule := rules[key]
		if rule.Secret != "" && !knownSecret(rule.Secret) {
			return nil, fmt.Errorf("substitution secret reference must be a name of at most 64 letters, numbers, - or _")
		}
		if !ValidHeader(key) || headers.Values(key) != nil || (rule.Secret == "") == (rule.Value == nil) {
			return nil, fmt.Errorf("header rules need unique valid names and either secret or value")
		}
		value := ""
		if rule.Value != nil {
			if rule.Prefix != "" {
				return nil, fmt.Errorf("literal headers cannot have a prefix")
			}
			value = *rule.Value
		} else {
			v, ok := lookup(rule.Secret)
			if !ok {
				if enabled {
					return nil, fmt.Errorf("header substitution references an unavailable secret; store it first or disable the route")
				}
			} else {
				value = v
			}
			value = rule.Prefix + value
		}
		if !httpguts.ValidHeaderFieldValue(value) || len(value) > 16<<10 {
			return nil, fmt.Errorf("invalid substitution header value")
		}
		headers.Set(key, value)
	}
	return headers, nil
}

func DestinationURL(target *url.URL, path string, in *url.URL) *url.URL {
	escaped := strings.TrimSuffix(target.EscapedPath(), "/") + "/" + path
	decoded, _ := url.PathUnescape(escaped)
	return &url.URL{Scheme: target.Scheme, Host: target.Host, Path: decoded, RawPath: escaped, RawQuery: in.RawQuery, ForceQuery: in.ForceQuery}
}

// RequestRewrite prepares ReverseProxy's outbound request after it has removed
// hop-by-hop fields. Strip handles inherited fields before trusted headers are set.
type RequestRewrite struct {
	Target                  *url.URL
	Path                    string
	Body                    io.ReadCloser
	Trailers, Headers       http.Header
	Strip                   func(http.Header)
	WebSocket, ObserveUsage bool
}

func (r RequestRewrite) Rewrite(pr *httputil.ProxyRequest) {
	pr.Out.URL = DestinationURL(r.Target, r.Path, pr.In.URL)
	pr.Out.Host = r.Target.Host
	// ReverseProxy clears zero-length bodies; restore the non-replayable sentinel.
	pr.Out.Body = r.Body
	pr.Out.Trailer = r.Trailers
	pr.Out.GetBody = nil
	r.Strip(pr.Out.Header)
	if r.WebSocket {
		pr.Out.Header.Set("Connection", "Upgrade")
		pr.Out.Header.Set("Upgrade", "websocket")
	}
	if r.ObserveUsage {
		pr.Out.Header.Del("Sec-WebSocket-Extensions")
		pr.Out.Header.Set("Accept-Encoding", "identity")
	}
	for key, values := range r.Headers {
		pr.Out.Header[key] = append([]string(nil), values...)
	}
}
