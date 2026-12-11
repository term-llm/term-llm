package proxy

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// startupOptions supplies CLI conveniences without weakening Open's explicit
// provisioning contract. Never infer an origin from forwarded/request headers.
func startupOptions(opts Options) (Options, error) {
	if opts.StateDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return opts, fmt.Errorf("locate private proxy state: %w (or set --state-dir)", err)
		}
		opts.StateDir = filepath.Join(dir, "term-llm", "proxy")
	}
	if opts.Auth == "" {
		opts.Auth = "passkey"
	}
	if opts.Auth != "passkey" {
		return opts, nil
	}
	local := loopbackHost(opts.Host)
	if opts.PublicURL == "" {
		if opts.Host != "localhost" && opts.Host != "127.0.0.1" && opts.Host != "::1" {
			return opts, fmt.Errorf("--public-url is required for this listener; set your browser's HTTPS origin (for example --public-url https://proxy.example.com), or use --host 127.0.0.1 for local setup")
		}
		opts.PublicURL = "http://" + net.JoinHostPort("localhost", strconv.Itoa(opts.Port))
	}
	u, err := url.Parse(opts.PublicURL)
	opts.autoBootstrap = local && err == nil && u.Scheme == "http" && u.Hostname() == "localhost"
	return opts, nil
}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (s *Service) printStartup(out io.Writer, address string) {
	adminURL := s.opts.PublicURL
	if adminURL == "" {
		adminURL = "http://" + address
	}
	fmt.Fprintf(out, "Proxy ready · %s\n", adminURL)
	if status, _ := s.payloadDebugStatus(); status.Enabled {
		fmt.Fprintln(out, "Debug capture on · raw payloads may contain secrets.")
	}
	if s.passkey == nil || s.passkey.store.CredentialCount() != 0 {
		return
	}
	path := s.opts.PasskeyBootstrapTokenFile
	if s.passkey.generatedBootstrap != "" {
		path = s.passkey.generatedBootstrap
	}
	// POSIX shell quoting, including paths containing apostrophes or dollar signs.
	quoted := "'" + strings.ReplaceAll(path, "'", "'\"'\"'") + "'"
	fmt.Fprintf(out, "\nFirst passkey: paste this secret into Bootstrap token, then choose Create first passkey:\n  cat %s\nExpires in 10 minutes. Keep it private.\n", quoted)
	if s.passkey.generatedBootstrap != "" {
		fmt.Fprintln(out, "Restart for a new secret.")
	}
}
