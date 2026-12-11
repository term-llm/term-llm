package forwardhttp

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/copybuf"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// RelayHeaders identifies caller and operator-managed headers for a relay.
type RelayHeaders struct {
	Auth  string
	Fixed http.Header
	Slots []string
}

func (r RelayHeaders) relayManaged(name string) bool {
	return r.Fixed[name] != nil || slices.Contains(r.Slots, name)
}

func (r RelayHeaders) Strip(h http.Header) {
	for name := range h {
		if r.relayManaged(http.CanonicalHeaderKey(name)) || strings.EqualFold(name, r.Auth) || strings.EqualFold(name, "Authorization") || proxyprofile.ForbiddenUpstreamHeader(name) {
			delete(h, name)
		}
	}
}

func (r RelayHeaders) Duplicate(header, trailer http.Header) bool {
	counts := make(map[string]int)
	for _, h := range []http.Header{header, trailer} {
		for name, values := range h {
			name = http.CanonicalHeaderKey(name)
			if r.relayManaged(name) {
				counts[name] += len(values)
				if counts[name] > 1 {
					return true
				}
			}
		}
	}
	return false
}

func (r RelayHeaders) QueryAllowed(raw string) bool {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	normalized := func(name string) string { return strings.ReplaceAll(strings.ToLower(name), "-", "_") }
	denied := map[string]bool{"api_key": true, "access_token": true, normalized(r.Auth): true}
	for h := range r.Fixed {
		denied[normalized(h)] = true
	}
	for _, h := range r.Slots {
		denied[normalized(h)] = true
	}
	for key := range query {
		if denied[normalized(key)] {
			return false
		}
	}
	return true
}

func RefusedRedirect(code int) bool {
	switch code {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

func relayResponseHeaders(h http.Header) {
	StripRelayResponseTrailers(h)
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
}

// ReverseProxy can publish 1xx headers before ModifyResponse. Relay upstreams
// must not send informational headers (such as Early Hints) to the browser.
func IsolateRelayResponse(w http.ResponseWriter) http.ResponseWriter {
	return &relayResponse{ResponseWriter: w}
}

type relayResponse struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *relayResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *relayResponse) WriteHeader(status int) {
	if status >= 200 && !w.wroteHeader {
		w.wroteHeader = true
		relayResponseHeaders(w.Header())
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *relayResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.ResponseWriter.Write(p)
}

func StripRelayResponseTrailers(h http.Header) {
	for name := range h {
		switch strings.ToLower(name) {
		case "content-security-policy", "x-content-type-options", "cache-control", "set-cookie":
			delete(h, name)
		}
	}
}

// A chunked or HTTP/2 body can deliver undeclared trailers at EOF. Read those
// bodies before dispatch so a late duplicate can never reach the upstream.
func (h RelayHeaders) CheckTrailers(w http.ResponseWriter, r *http.Request, dir string, maxBody int64, deadline time.Time) (io.ReadCloser, int, string) {
	var spool io.ReadCloser
	if r.Body != nil && r.Body != http.NoBody && (r.ProtoMajor >= 2 || r.ContentLength < 0 || len(r.Trailer) > 0) {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(deadline)
		body, err := copybuf.Spool(dir, http.MaxBytesReader(w, r.Body, maxBody))
		_ = rc.SetReadDeadline(time.Time{})
		if err != nil {
			var limit *http.MaxBytesError
			var file *os.PathError
			switch {
			case errors.As(err, &limit):
				return nil, 413, "request body too large"
			case errors.As(err, &file):
				return nil, 503, "request body could not be buffered; not dispatched"
			default:
				return nil, 400, "invalid request body or trailers"
			}
		}
		spool = body
	}
	if h.Duplicate(r.Header, r.Trailer) {
		if spool != nil {
			_ = spool.Close()
		}
		return nil, 400, "duplicate managed header"
	}
	return spool, 0, ""
}

func (l *RelayRateLimits) Admit(w http.ResponseWriter, r *http.Request, headers RelayHeaders, caller, route, entry string, limit *int, dir string, maxBody int64, deadline time.Time) (io.ReadCloser, int, string, string) {
	if !headers.QueryAllowed(r.URL.RawQuery) {
		return nil, 400, "denied", "invalid query or managed query parameter"
	}
	if entry == "" {
		return nil, 403, "denied", "route policy denied request"
	}
	if limit != nil {
		if retry := l.RetryAfter(caller, route, *limit, time.Now()); retry > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(int64((retry+time.Second-1)/time.Second), 10))
			return nil, 429, "rate_limited", "relay rate limit exceeded"
		}
	}
	spool, status, message := headers.CheckTrailers(w, r, dir, maxBody, deadline)
	return spool, status, "denied", message
}

// WithClientValues only copies the compiled headers when a grant adds values.
// No per-request value is written to the shared snapshot.
func WithClientValues(fixed http.Header, values map[string]string) http.Header {
	if len(values) == 0 {
		return fixed
	}
	out := fixed.Clone()
	for name, value := range values {
		out.Set(name, value)
	}
	return out
}
