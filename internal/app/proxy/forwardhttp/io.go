package forwardhttp

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/proxyprofile"
)

func HasConnectionToken(h http.Header, token string) bool {
	for _, v := range h.Values("Connection") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

type CountingBody struct {
	io.ReadCloser
	N                atomic.Int64
	Source, Trailers http.Header
}

func (b *CountingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.N.Add(int64(n))
	if err == io.EOF {
		for key := range b.Trailers {
			b.Trailers[key] = append([]string(nil), b.Source.Values(key)...)
		}
	}
	return n, err
}

// CookieFreeBody also removes late-arriving cookies in response trailers.
type CookieFreeBody struct {
	io.ReadCloser
	Response *http.Response
	Relay    bool
}

func (b *CookieFreeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		if b.Relay {
			StripRelayResponseTrailers(b.Response.Trailer)
		} else {
			b.Response.Trailer.Del("Set-Cookie")
		}
	}
	return n, err
}

type ResponseStats struct {
	http.ResponseWriter
	Status   int
	Bytes    int64
	First    time.Time
	WrapConn func(net.Conn) net.Conn
}

func (w *ResponseStats) WriteHeader(code int) {
	if code >= 200 && w.Status == 0 {
		w.Status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *ResponseStats) Write(p []byte) (int, error) {
	if w.Status == 0 {
		w.WriteHeader(200)
	}
	if w.First.IsZero() {
		w.First = time.Now()
	}
	n, err := w.ResponseWriter.Write(p)
	w.Bytes += int64(n)
	return n, err
}
func (w *ResponseStats) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.Status, w.First = http.StatusSwitchingProtocols, time.Now()
	}
	if err == nil && w.WrapConn != nil {
		conn = w.WrapConn(conn)
	}
	return conn, rw, err
}
func (w *ResponseStats) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *ResponseStats) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func StripHeaders(h http.Header, auth string) {
	h.Del(auth)
	for key := range h {
		lower := strings.ToLower(key)
		// This metadata describes the inbound Cloudflare hop, not the
		// provider request. Preserve CDN-Loop for loop detection. The caller
		// can still apply explicitly configured upstream headers afterward.
		if proxyprofile.ForbiddenUpstreamHeader(key) || lower == "authorization" || lower == "proxy-authorization" ||
			lower == "true-client-ip" || strings.HasPrefix(lower, "cf-") || strings.HasPrefix(lower, "x-cf-") {
			h.Del(key)
		}
	}
}
