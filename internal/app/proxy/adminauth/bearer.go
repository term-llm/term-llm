package adminauth

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// Result classifies the operator bearer header on a request.
type Result int

const (
	Absent Result = iota
	Valid
	Invalid
)

// Bearer checks the operator secret header, matching serve web and Hub: exactly
// one "Authorization: Bearer <secret>" or "X-Api-Key: <secret>". Other
// Authorization schemes (for example Basic forwarded by a gateway) are not
// operator credentials and are ignored. An empty hash means header auth is not
// configured and headers are ignored. Tokens with rejectPrefix (scoped admin
// API keys) never qualify.
func Bearer(h http.Header, hash, rejectPrefix string) Result {
	if hash == "" {
		return Absent
	}
	tokens := h.Values("X-Api-Key")
	for _, v := range h.Values("Authorization") {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
		if strings.EqualFold(scheme, "Bearer") {
			tokens = append(tokens[:len(tokens):len(tokens)], rest)
		}
	}
	if len(tokens) == 0 {
		return Absent
	}
	if len(tokens) != 1 {
		return Invalid
	}
	token := strings.TrimSpace(tokens[0])
	if token == "" || rejectPrefix != "" && strings.HasPrefix(token, rejectPrefix) ||
		subtle.ConstantTimeCompare([]byte(Hash(token)), []byte(hash)) != 1 {
		return Invalid
	}
	return Valid
}

// CSRF derives the stable CSRF token for bearer-authenticated browser use.
func CSRF(hash string) string { return Hash("proxy-session-csrf:bearer:" + hash) }

// MutationAllowed applies CSRF policy to a bearer-authenticated mutation. A
// gateway-injected header is ambient like a cookie, so browsers must echo the
// derived token; non-browser callers send neither Origin nor Sec-Fetch-Site.
func MutationAllowed(h http.Header, csrf string) bool {
	if csrf != "" && subtle.ConstantTimeCompare([]byte(h.Get("X-CSRF-Token")), []byte(csrf)) == 1 {
		return true
	}
	return len(h.Values("Origin")) == 0 && len(h.Values("Sec-Fetch-Site")) == 0
}

// NonBrowserCandidate reports a non-browser request (no Origin or
// Sec-Fetch-Site header at all, not even empty) to the session-gated admin API
// (relative path under /_proxy/api/) presenting an operator header, whose
// Origin check is deferred until the header is authenticated. Passkey
// ceremonies and the login form keep their unconditional Origin requirement.
func NonBrowserCandidate(apiPath string, h http.Header) bool {
	if apiPath == "login" || strings.HasPrefix(apiPath, "auth/") || len(h.Values("Origin")) != 0 || len(h.Values("Sec-Fetch-Site")) != 0 {
		return false
	}
	return len(h.Values("Authorization"))+len(h.Values("X-Api-Key")) != 0
}
