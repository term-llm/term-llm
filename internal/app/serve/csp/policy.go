package csp

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
)

// Mode selects how the web UI policy is delivered.
type Mode string

const (
	// ModeReportOnly sends the full policy as Content-Security-Policy-Report-Only.
	ModeReportOnly Mode = "report-only"
	// ModeEnforce sends the full policy as Content-Security-Policy.
	ModeEnforce Mode = "enforce"
	// ModeOff sends only the enforced Baseline.
	ModeOff Mode = "off"
)

const (
	HeaderEnforce    = "Content-Security-Policy"
	HeaderReportOnly = "Content-Security-Policy-Report-Only"
	// Baseline is enforced in every mode. Interactive HTML previews rely on it:
	// a sandboxed preview's own frame-src only governs its descendants, so the
	// parent document must keep chat iframes on the app origin.
	Baseline = "frame-src 'self'"
	// ReportPath is the violation report endpoint below the UI base path.
	ReportPath = "/v1/csp-report"
)

// ParseMode validates a configured mode. Empty selects ModeReportOnly.
func ParseMode(v string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(v))); m {
	case "":
		return ModeReportOnly, nil
	case ModeReportOnly, ModeEnforce, ModeOff:
		return m, nil
	}
	return "", fmt.Errorf("invalid CSP mode %q (want report-only, enforce or off)", v)
}

// Sources are extra hosts declared by enabled extensions, already validated.
// Fields mirror extensions.Permissions so the two convert directly.
type Sources struct {
	Connect []string
	Img     []string
	Font    []string
	Style   []string
}

// Policy describes one shell document's policy.
type Policy struct {
	// ScriptHashes are 'sha256-…' sources for the shell's inline scripts.
	ScriptHashes []string
	Extra        Sources
	// ReportURI is the absolute path of the report endpoint, if any.
	ReportURI string
}

// String renders the policy. Notable choices:
//   - script-src has no 'unsafe-inline'; the shell's bootstrap globals are
//     allowed by hash. blob: covers the live-voice AudioWorklet module, which
//     is generated in the page.
//   - style-src keeps 'unsafe-inline': the startup splash, KaTeX and
//     highlighted markup use inline styles, and stylesheets cannot send data
//     anywhere img-src/font-src do not already allow.
//   - img-src/media-src do not allow arbitrary https: images in model output
//     are the classic prompt-injection exfiltration channel.
func (p Policy) String() string {
	directives := [][]string{
		{"default-src", "'self'"},
		append([]string{"script-src", "'self'", "blob:"}, p.ScriptHashes...),
		append([]string{"style-src", "'self'", "'unsafe-inline'"}, p.Extra.Style...),
		append([]string{"img-src", "'self'", "data:", "blob:"}, p.Extra.Img...),
		append([]string{"font-src", "'self'", "data:"}, p.Extra.Font...),
		append([]string{"connect-src", "'self'"}, p.Extra.Connect...),
		{"media-src", "'self'", "data:", "blob:"},
		{"worker-src", "'self'"},
		{"frame-src", "'self'"},
		{"manifest-src", "'self'"},
		{"object-src", "'none'"},
		{"base-uri", "'self'"},
		{"form-action", "'self'"},
		{"frame-ancestors", "'self'"},
	}
	if p.ReportURI != "" {
		directives = append(directives, []string{"report-uri", p.ReportURI})
	}
	parts := make([]string, len(directives))
	for i, d := range directives {
		parts[i] = strings.Join(dedupe(d), " ")
	}
	return strings.Join(parts, "; ")
}

// Apply sets the shell's CSP headers for mode. Baseline stays enforced in
// report-only and off modes so existing protections never regress.
func Apply(h http.Header, mode Mode, p Policy) {
	switch mode {
	case ModeOff:
		h.Set(HeaderEnforce, Baseline)
		h.Del(HeaderReportOnly)
	case ModeEnforce:
		h.Set(HeaderEnforce, p.String())
		h.Del(HeaderReportOnly)
	default:
		h.Set(HeaderEnforce, Baseline)
		h.Set(HeaderReportOnly, p.String())
	}
}

// ScriptHash returns the CSP hash source for an inline script body.
func ScriptHash(body []byte) string {
	sum := sha256.Sum256(body)
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// AddedScriptHashes returns hashes present in after but not before.
func AddedScriptHashes(before, after []string) []string {
	seen := make(map[string]bool, len(before))
	for _, h := range before {
		seen[h] = true
	}
	var added []string
	for _, h := range after {
		if !seen[h] {
			added = append(added, h)
		}
	}
	return added
}

// RewriteProxied adapts a node's CSP headers to a Hub document: report-uri
// paths pass through rebase, and scriptHashes (inline scripts the Hub created
// or rewrote) are added to hash-based script-src directives. A script-src
// without hashes or nonces is left alone: adding a hash would disable
// 'unsafe-inline'.
func RewriteProxied(h http.Header, rebase func(string) string, scriptHashes []string) {
	for _, name := range []string{HeaderEnforce, HeaderReportOnly} {
		values := h.Values(name)
		if len(values) == 0 {
			continue
		}
		out := make([]string, len(values))
		for i, value := range values {
			out[i] = rewritePolicy(value, rebase, scriptHashes)
		}
		h[http.CanonicalHeaderKey(name)] = out
	}
}

// rewritePolicy handles a header value that may hold several comma-separated
// policies, each a semicolon-separated directive list.
func rewritePolicy(value string, rebase func(string) string, scriptHashes []string) string {
	policies := strings.Split(value, ",")
	for i, policy := range policies {
		policies[i] = rewriteOnePolicy(policy, rebase, scriptHashes)
	}
	return strings.Join(policies, ", ")
}

func rewriteOnePolicy(policy string, rebase func(string) string, scriptHashes []string) string {
	directives := strings.Split(policy, ";")
	for i, directive := range directives {
		fields := strings.Fields(directive)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "report-uri":
			if rebase != nil {
				for j := 1; j < len(fields); j++ {
					fields[j] = rebase(fields[j])
				}
			}
		case "script-src":
			if !hasHashOrNonce(fields[1:]) {
				continue
			}
			fields = append(fields, scriptHashes...)
		default:
			continue
		}
		directives[i] = strings.Join(dedupe(fields), " ")
	}
	kept := directives[:0]
	for _, d := range directives {
		if d = strings.TrimSpace(d); d != "" {
			kept = append(kept, d)
		}
	}
	return strings.Join(kept, "; ")
}

func isHashSource(source string) bool {
	s := strings.ToLower(source)
	return strings.HasPrefix(s, "'sha256-") || strings.HasPrefix(s, "'sha384-") || strings.HasPrefix(s, "'sha512-")
}

func hasHashOrNonce(sources []string) bool {
	for _, s := range sources {
		if isHashSource(s) || strings.HasPrefix(strings.ToLower(s), "'nonce-") {
			return true
		}
	}
	return false
}

func dedupe(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := values[:0:0]
	for _, v := range values {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
