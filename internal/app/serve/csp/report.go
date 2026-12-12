package csp

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// MaxReportBytes bounds one report request body.
	MaxReportBytes = 16 << 10
	// MaxViolations bounds the in-memory ring of distinct recent violations.
	MaxViolations = 64
	// Reports are unauthenticated. Each client peer gets a small bucket and
	// all peers share a global cap on top.
	peerBurst    = 10
	peerRefill   = 6 * time.Second
	globalBurst  = 60
	globalRefill = time.Second
	maxPeers     = 1024
	// maxReportsPerRequest bounds application/reports+json batches.
	maxReportsPerRequest = 16
	maxSourcePath        = 200
)

// Violation is a distinct would-be-blocked request. Only the blocked origin
// (or CSP keyword such as "inline"), the directive and the source file path
// are kept; document URLs, query strings and samples are discarded.
type Violation struct {
	Directive   string    `json:"directive"`
	Blocked     string    `json:"blocked"`
	SourcePath  string    `json:"source_path,omitempty"`
	Extension   string    `json:"extension,omitempty"`
	Disposition string    `json:"disposition,omitempty"`
	Count       int       `json:"count"`
	LastSeen    time.Time `json:"last_seen"`
}

// Recorder keeps recent violations. The zero value is not usable; a nil
// Recorder accepts and discards reports.
type Recorder struct {
	mu         sync.Mutex
	violations []Violation // oldest first
	global     bucket
	peers      map[string]*bucket
	now        func() time.Time
}

type bucket struct {
	tokens   float64
	refilled time.Time
}

// refill adds tokens earned since the last refill and reports whether one is available.
func (b *bucket) refill(now time.Time, burst float64, every time.Duration) bool {
	if elapsed := now.Sub(b.refilled); elapsed > 0 {
		b.tokens = min(burst, b.tokens+float64(elapsed)/float64(every))
		b.refilled = now
	}
	return b.tokens >= 1
}

// NewRecorder returns an empty recorder.
func NewRecorder() *Recorder { return newRecorder(time.Now) }

func newRecorder(now func() time.Time) *Recorder {
	return &Recorder{global: bucket{tokens: globalBurst, refilled: now()}, peers: map[string]*bucket{}, now: now}
}

// Recent returns violations newest first.
func (r *Recorder) Recent() []Violation {
	out := []Violation{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.violations) - 1; i >= 0; i-- {
		out = append(out, r.violations[i])
	}
	return out
}

// allow admits one report from peer against its own bucket and the global cap.
func (r *Recorder) allow(peer string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	b := r.peers[peer]
	if b == nil {
		if len(r.peers) >= maxPeers {
			for key, old := range r.peers {
				// A peer idle long enough to have refilled carries no state.
				if now.Sub(old.refilled) > peerBurst*peerRefill {
					delete(r.peers, key)
				}
			}
			if len(r.peers) >= maxPeers {
				return false
			}
		}
		b = &bucket{tokens: peerBurst, refilled: now}
		r.peers[peer] = b
	}
	if !b.refill(now, peerBurst, peerRefill) || !r.global.refill(now, globalBurst, globalRefill) {
		return false
	}
	b.tokens--
	r.global.tokens--
	return true
}

// Record stores v, coalescing repeats of the same directive, blocked origin
// and source so a looping request cannot evict other entries.
func (r *Recorder) Record(v Violation) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	v.LastSeen = r.now().UTC()
	for i, old := range r.violations {
		if old.Directive == v.Directive && old.Blocked == v.Blocked && old.SourcePath == v.SourcePath && old.Disposition == v.Disposition {
			v.Count = old.Count + 1
			r.violations = append(append(r.violations[:i:i], r.violations[i+1:]...), v)
			return
		}
	}
	v.Count = 1
	if len(r.violations) >= MaxViolations {
		r.violations = append(r.violations[:0:0], r.violations[1:]...)
	}
	r.violations = append(r.violations, v)
}

// serve accepts report-uri (application/csp-report) and Reporting API
// (application/reports+json) bodies from peer. Browsers send reports without
// custom headers, so the endpoint cannot require bearer auth; it is rate
// limited per peer and globally, size limited, drops reports about documents
// outside scope, and stores only normalized fields.
func (r *Recorder) serve(w http.ResponseWriter, req *http.Request, peer string, scope Scope) {
	w.Header().Set("Cache-Control", "no-store")
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !r.allow(peer) {
		w.Header().Set("Retry-After", "6")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxReportBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reports, ok := parseReports(req.Header.Get("Content-Type"), body, scope)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, v := range reports {
		r.Record(v)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Scope lists the documents a report may describe: one of Hosts (compared
// case-insensitively, ignoring default ports) with a path below one of
// Prefixes ("" allows any path). This filters forged or misdirected reports
// that a non-browser client could send; it is not authentication.
type Scope struct {
	Hosts    []string
	Prefixes []string
}

func (s Scope) hostAllowed(host string) bool {
	host = canonicalHost(host)
	for _, h := range s.Hosts {
		if h != "" && canonicalHost(h) == host {
			return true
		}
	}
	return false
}

// document requires an http(s) document URL in scope.
func (s Scope) document(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !s.hostAllowed(u.Host) {
		return false
	}
	for _, prefix := range s.Prefixes {
		prefix = strings.TrimRight(prefix, "/")
		if prefix == "" || u.Path == prefix || strings.HasPrefix(u.Path, prefix+"/") {
			return true
		}
	}
	return false
}

// source allows an absent or non-http(s) source file (inline code, browser
// extensions), but an http(s) one must be on an in-scope host.
func (s Scope) source(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return (u.Scheme != "http" && u.Scheme != "https") || s.hostAllowed(u.Host)
}

func canonicalHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	return strings.TrimSuffix(strings.TrimSuffix(host, ":443"), ":80")
}

type legacyReport struct {
	DocumentURI        string `json:"document-uri"`
	EffectiveDirective string `json:"effective-directive"`
	ViolatedDirective  string `json:"violated-directive"`
	BlockedURI         string `json:"blocked-uri"`
	SourceFile         string `json:"source-file"`
	Disposition        string `json:"disposition"`
}

type apiReport struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Body struct {
		DocumentURL        string `json:"documentURL"`
		EffectiveDirective string `json:"effectiveDirective"`
		BlockedURL         string `json:"blockedURL"`
		SourceFile         string `json:"sourceFile"`
		Disposition        string `json:"disposition"`
	} `json:"body"`
}

func parseReports(contentType string, body []byte, scope Scope) ([]Violation, bool) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch mediaType {
	case "application/csp-report", "application/json":
		var envelope struct {
			Report *legacyReport `json:"csp-report"`
		}
		if json.Unmarshal(body, &envelope) != nil || envelope.Report == nil {
			return nil, false
		}
		rep := envelope.Report
		if !scope.document(rep.DocumentURI) || !scope.source(rep.SourceFile) {
			return nil, true
		}
		directive := rep.EffectiveDirective
		if directive == "" {
			directive, _, _ = strings.Cut(strings.TrimSpace(rep.ViolatedDirective), " ")
		}
		v, ok := normalize(directive, rep.BlockedURI, rep.SourceFile, rep.Disposition)
		if !ok {
			return nil, true
		}
		return []Violation{v}, true
	case "application/reports+json":
		var batch []apiReport
		if json.Unmarshal(body, &batch) != nil {
			return nil, false
		}
		var out []Violation
		for i, rep := range batch {
			if i >= maxReportsPerRequest {
				break
			}
			document := rep.Body.DocumentURL
			if document == "" {
				document = rep.URL
			}
			if rep.Type != "csp-violation" || !scope.document(document) || !scope.source(rep.Body.SourceFile) {
				continue
			}
			if v, ok := normalize(rep.Body.EffectiveDirective, rep.Body.BlockedURL, rep.Body.SourceFile, rep.Body.Disposition); ok {
				out = append(out, v)
			}
		}
		return out, true
	}
	return nil, false
}

var (
	directivePattern = regexp.MustCompile(`^[a-z-]{1,40}$`)
	keywordPattern   = regexp.MustCompile(`^[a-z-]{1,32}$`)
	// Extension assets are served at <base>/extensions/<generation>/<id>/…,
	// possibly below a Hub node mount.
	extensionAssetPattern = regexp.MustCompile(`/extensions/[a-z0-9]{1,40}/([a-z0-9][a-z0-9-]{0,63})/`)
)

func normalize(directive, blocked, source, disposition string) (Violation, bool) {
	directive = strings.ToLower(strings.TrimSpace(directive))
	if !directivePattern.MatchString(directive) {
		return Violation{}, false
	}
	v := Violation{Directive: directive, Blocked: blockedOrigin(blocked)}
	switch d := strings.ToLower(strings.TrimSpace(disposition)); d {
	case "enforce", "report":
		v.Disposition = d
	}
	if u, err := url.Parse(strings.TrimSpace(source)); err == nil && u.Path != "" && (u.Scheme == "http" || u.Scheme == "https") {
		v.SourcePath = u.EscapedPath()
		if len(v.SourcePath) > maxSourcePath {
			v.SourcePath = v.SourcePath[:maxSourcePath]
		}
		if m := extensionAssetPattern.FindStringSubmatch(u.Path); m != nil {
			v.Extension = m[1]
		}
	}
	return v, true
}

// blockedOrigin reduces a blocked URL to its origin, or keeps a CSP keyword
// such as "inline", "eval", "data" or "blob".
func blockedOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		switch scheme := strings.ToLower(u.Scheme); scheme {
		case "http", "https", "ws", "wss":
			return scheme + "://" + strings.ToLower(u.Host)
		}
	}
	keyword := strings.ToLower(raw)
	if scheme, _, ok := strings.Cut(keyword, ":"); ok {
		keyword = scheme
	}
	if keywordPattern.MatchString(keyword) {
		return keyword
	}
	return "other"
}
