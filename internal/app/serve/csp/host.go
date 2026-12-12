package csp

import (
	"fmt"
	"net/http"
	"strings"

	apphub "github.com/term-llm/term-llm/internal/app/serve/hub"
	"github.com/term-llm/term-llm/internal/widgets"
)

// Host is a serve process's policy mode plus its violation recorder. A nil
// Host behaves as report-only and discards reports.
type Host struct {
	mode    Mode
	reports *Recorder
	peers   *apphub.ClientPeerResolver
}

// NewHost returns a Host for mode with an empty recorder that keys report
// rate limits on the direct peer address.
func NewHost(mode Mode) *Host { return &Host{mode: mode, reports: NewRecorder()} }

// Configure resolves the mode (--csp over serve.csp) and returns a Host whose
// report rate limits key on the client address, honouring X-Forwarded-For
// only from trustedProxies (the --passkey-trusted-proxy list).
func Configure(flagValue, configValue string, trustedProxies []string) (*Host, error) {
	mode, err := ResolveMode(flagValue, configValue)
	if err != nil {
		return nil, err
	}
	peers, err := apphub.NewClientPeerResolver(trustedProxies)
	if err != nil {
		return nil, err
	}
	return &Host{mode: mode, reports: NewRecorder(), peers: peers}, nil
}

// ResolveMode applies the --csp flag over serve.csp; both empty is report-only.
func ResolveMode(flagValue, configValue string) (Mode, error) {
	if strings.TrimSpace(flagValue) != "" {
		mode, err := ParseMode(flagValue)
		if err != nil {
			return "", fmt.Errorf("invalid --csp: %w", err)
		}
		return mode, nil
	}
	mode, err := ParseMode(configValue)
	if err != nil {
		return "", fmt.Errorf("invalid serve.csp: %w", err)
	}
	return mode, nil
}

// Mode returns the configured mode, defaulting to report-only.
func (h *Host) Mode() Mode {
	if h == nil || h.mode == "" {
		return ModeReportOnly
	}
	return h.mode
}

// ApplyShell sets the policy for one rendered shell document under basePath.
// Inline bootstrap scripts are allowed by hash, so page must be the final
// bytes sent. extra holds origins declared by enabled extensions.
func (h *Host) ApplyShell(header http.Header, page []byte, basePath string, extra Sources) {
	mode := h.Mode()
	policy := Policy{ReportURI: basePath + ReportPath}
	if mode != ModeOff {
		policy.ScriptHashes = InlineScriptHashes(page)
		policy.Extra = extra
	}
	Apply(header, mode, policy)
}

// Report serves the report endpoint for a UI under basePath. Reports must
// describe a document on the request's host below basePath. viaHub marks a
// request carrying the node token, which the Hub injects: the Hub's public
// host (X-Forwarded-Host) and node mount are then in scope too, and the Hub
// strips client-supplied copies of both headers.
func (h *Host) Report(w http.ResponseWriter, r *http.Request, basePath string, viaHub bool) {
	scope := Scope{Hosts: []string{r.Host}, Prefixes: []string{basePath}}
	if viaHub {
		scope.Hosts = append(scope.Hosts, r.Header.Get("X-Forwarded-Host"))
		if mount := r.Header.Get(widgets.PublicPrefixHeader); mount != "" {
			scope.Prefixes = append(scope.Prefixes, mount)
		}
	}
	var reports *Recorder
	var peers *apphub.ClientPeerResolver
	if h != nil {
		reports, peers = h.reports, h.peers
	}
	reports.serve(w, r, peers.Peer(r), scope)
}

// Status is the CSP section of the extensions status response.
type Status struct {
	Mode       Mode        `json:"mode"`
	Violations []Violation `json:"violations"`
}

// Status reports the mode and recent violations, newest first.
func (h *Host) Status() *Status {
	var reports *Recorder
	if h != nil {
		reports = h.reports
	}
	return &Status{Mode: h.Mode(), Violations: reports.Recent()}
}
