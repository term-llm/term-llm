package agyacp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp/agybound"
	"github.com/term-llm/term-llm/internal/mitmca"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// Use a subprocess for the test-only TLS roots: crypto/x509 caches them for
// the process lifetime. No real config, credentials, agy binary, or proxy.
func TestBoundACPLaunches(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("bound worker platforms")
	}
	if os.Getenv("TERM_LLM_TEST_BOUND_ACP") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBoundACPLaunches$")
		// Go 1.27.5 can stall GC for the entire ACP handshake while another
		// goroutine is in Cmd.Wait (go.dev/issue/81759). Disable automatic GC
		// only in this short-lived fixture until the go.dev/issue/83882 backport.
		cmd.Env = append(os.Environ(), "TERM_LLM_TEST_BOUND_ACP=1", "GODEBUG=x509usefallbackroots=1", "GOGC=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bound worker fixture: %v\n%s", err, out)
		}
		return
	}
	const token = "sk-tlp-fixture-bound-acp"
	accessProbe := "agy-access-tlv2-" + strings.Repeat("p", 42) + "A"
	access := "agy-access-tlv2-" + strings.Repeat("a", 42) + "A"
	hosts := []string{"oauth2.googleapis.com", "www.googleapis.com", "daily-cloudcode-pa.googleapis.com"}
	ca := boundTestCA(t, hosts)
	var discoveries atomic.Int32
	var enrolled atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/team/.well-known/term-llm/agy-proxy" || r.Header.Get("Authorization") != "Bearer "+token || r.TLS == nil {
			t.Error("unexpected bootstrap request")
			w.WriteHeader(403)
			return
		}
		n := discoveries.Add(1)
		meta := map[string]any{"protocol_version": 2, "token_mode": "vault", "hosts": hosts, "certificate_pem": string(ca), "proxy_url": "https://" + r.Host, "route": "team"}
		if enrolled.Load() {
			if n == 2 {
				// First enrolled bootstrap serves the version probe; the real
				// command immediately after must perform its own discovery.
				meta["access_placeholder"] = accessProbe
			} else {
				meta["access_placeholder"] = access
			}
			meta["refresh_placeholder"] = "agy-refresh-tlv2-" + strings.Repeat("b", 42) + "A"
			meta["expires_in"] = 3600
		}
		_ = json.NewEncoder(w).Encode(meta)
	}))
	defer server.Close()
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	x509.SetFallbackRoots(pool)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TERM_LLM_CLI_WIRE_TRACE", "")
	for _, key := range []string{"http_proxy", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "SSL_CERT_DIR", "SSL_CERT_FILE", "NODE_OPTIONS", "GOOGLE_APPLICATION_CREDENTIALS"} {
		t.Setenv(key, "ambient-canary")
	}
	binding := server.URL + "/team"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: binding, Kind: proxyclient.AgyNativeKind, Token: token}}); err != nil {
		t.Fatal(err)
	}
	route, err := agybound.New(binding)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewWithRoute("", map[string]string{"TERM_LLM_AGY_PROXY_ROOT": binding}, route)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	stateDir, err := proxyclient.AgyNativeStateDir(binding, token)
	if err != nil || p.root != filepath.Join(stateDir, "acp") {
		t.Fatal("wrong bound root", err)
	}
	home := filepath.Join(p.root, "home")
	installBoundFake(t, home, server.Listener.Addr().String(), token, accessProbe, access)
	ctx := context.Background()
	// No bootstrap identity must fail even before --version, with no local fallback.
	if _, err := p.ReadUsage(ctx); err == nil || !strings.Contains(err.Error(), "proxy operator") || strings.Contains(err.Error(), token) {
		t.Fatalf("missing identity: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "starts")); !os.IsNotExist(err) {
		t.Fatal("agy ran without a shared identity")
	}
	enrolled.Store(true)
	oldDir := oldOwnerlessProfile(t, p, "old-profile")
	req := request("bound turn")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("ownerless bound profile not collected")
	}
	identity := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	stale := func() {
		t.Helper()
		if err := os.WriteFile(identity, []byte("stale alias"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stale()
	helper := request("ephemeral")
	helper.Ephemeral = true
	if _, err := drain(t, p, helper, ""); err != nil {
		t.Fatal(err)
	}
	stale()
	if _, err := p.ReadUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteModelInfoCache(ModelCacheKey, []cache.CachedModel{{ID: "personal-only"}}); err != nil {
		t.Fatal(err)
	}
	stale()
	if models, err := p.ListModels(ctx); err != nil || len(models) == 0 {
		t.Fatal("bound models:", err)
	}
	if models := CachedModels(); len(models) != 1 || models[0].ID != "personal-only" {
		t.Fatal("bound listing overwrote personal models")
	}
	store, err := agybound.StoreRoot(binding)
	if err != nil || store != p.root || p.CatalogCacheKey() != BoundModelCacheKey(store) || p.CatalogCacheKey() == ModelCacheKey {
		t.Fatal("bound catalog key is not scoped to the bound store", err)
	}
	if models := CachedModelsForKey(p.CatalogCacheKey()); len(models) == 0 {
		t.Fatal("bound listing was not cached for completion")
	}
	state, ok := p.ExportProviderState()
	if !ok {
		t.Fatal("no state")
	}
	personal, err := New("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := personal.ImportProviderState(state); err != nil {
		t.Fatal(err)
	}
	if _, ok := personal.ExportProviderState(); ok || !personal.skipManifest {
		t.Fatal("personal provider resumed bound conversation")
	}
	if _, err := os.Stat(personal.root); !os.IsNotExist(err) {
		t.Fatal("bound helper used the personal root")
	}
	// A fresh tool-free clone also uses the route, including operator-only auth guidance.
	clone := p.IsolateHelperConversation().(*Provider)
	if err := os.WriteFile(filepath.Join(home, "require-auth"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = drain(t, clone, request("clone"), "")
	_ = clone.Close()
	if err == nil || !strings.Contains(err.Error(), "proxy operator") || strings.Contains(err.Error(), "term-llm agy-login") {
		t.Fatalf("bound auth guidance: %v", err)
	}
	if err := os.Remove(filepath.Join(home, "require-auth")); err != nil {
		t.Fatal(err)
	}
	// Simulate an ACP error that quotes the credential-bearing proxy URL.
	if err := os.WriteFile(filepath.Join(home, "echo-proxy-error"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	clone = p.IsolateHelperConversation().(*Provider)
	_, err = drain(t, clone, request("proxy failure"), "")
	_ = clone.Close()
	if err == nil || !strings.Contains(err.Error(), "dial") || strings.Contains(err.Error(), token) {
		t.Fatal("bound ACP error did not preserve the diagnostic while removing proxy credentials")
	}
	dir := p.state.SessionDir
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.deleteSession(ctx, req.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("bound profile not removed")
	}
	seed, err := os.ReadFile(identity)
	if err != nil || !bytes.Contains(seed, []byte(access)) {
		t.Fatal("placeholder not left in the shared app data")
	}
	bundle, err := os.ReadFile(filepath.Join(stateDir, "agy-launcher-trust.pem"))
	if err != nil || !bytes.Equal(bundle, mitmca.SystemRootsBundle(ca)) {
		t.Fatal("wrong worker trust bundle", err)
	}
	log, err := os.ReadFile(filepath.Join(home, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	starts := strings.Fields(string(log))
	// One alias-free bootstrap launched nothing; --version ran once with its own
	// bootstrap, and every subsequent launch (including cleanup) did its own.
	if strings.Count(string(log), "--version") != 1 || len(starts)+1 != int(discoveries.Load()) || strings.Count(string(log), "acp\n") != 4 {
		t.Fatalf("starts %v; bootstraps %d", starts, discoveries.Load())
	}
}

// Check the actual environment and seed from inside each child. Fixture
// failures only print the failed exit status, never the credential-bearing URL.
func installBoundFake(t *testing.T, home, host, token, probeAccess, access string) {
	t.Helper()
	sshCheck := `[ -z "${SSH_CLIENT-}" ]`
	if runtime.GOOS == "darwin" {
		sshCheck = `[ "$SSH_CLIENT" = term-llm-private-home ]`
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eu
[ "$HOME" = %q ] && [ . -ef "$HOME/../neutral" ] || exit 71
[ "$HTTPS_PROXY" = %q ] && [ "$http_proxy" = "$HTTPS_PROXY" ] && [ "$HTTP_PROXY" = "$HTTPS_PROXY" ] && [ "$https_proxy" = "$HTTPS_PROXY" ] || exit 72
[ "$NO_PROXY" = '127.0.0.1,localhost,::1' ] && [ "$no_proxy" = "$NO_PROXY" ] || exit 73
[ "$SSL_CERT_FILE" -ef "$HOME/../../agy-launcher-trust.pem" ] && [ "$NODE_EXTRA_CA_CERTS" = "$SSL_CERT_FILE" ] || exit 74
[ -z "${SSL_CERT_DIR-}${ALL_PROXY-}${NODE_OPTIONS-}${GOOGLE_APPLICATION_CREDENTIALS-}" ] || exit 75
%s || exit 76
echo "$1" >> "$HOME/starts"
auth="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
if [ "$1" = --version ]; then grep -Fq %q "$auth" || exit 77; echo stale > "$auth"; echo 1.5.25; exit 0; fi
grep -Fq %q "$auth" || exit 78
if [ -e "$HOME/require-auth" ]; then export TERM_LLM_AGY_TEST_AUTH=1; fi
if [ -e "$HOME/echo-proxy-error" ]; then
  TERM_LLM_AGY_TEST_RESPONSES=$(printf '{"session/new":[{"error":{"code":-32001,"message":"dial %%s"}}]}' "$HTTPS_PROXY")
  export TERM_LLM_AGY_TEST_RESPONSES
fi
exec %q -test.run=^TestACPHelper$ -- --agy-fixture "$@"
`, home, "https://"+url.UserPassword("team", token).String()+"@"+host, sshCheck, probeAccess, access, os.Args[0])
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func boundTestCA(t *testing.T, hosts []string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour), IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, PermittedDNSDomainsCritical: true, PermittedDNSDomains: hosts}
	for _, host := range hosts {
		cert.ExcludedDNSDomains = append(cert.ExcludedDNSDomains, "."+host)
	}
	for _, cidr := range []string{"0.0.0.0/0", "::/0"} {
		_, block, _ := net.ParseCIDR(cidr)
		cert.ExcludedIPRanges = append(cert.ExcludedIPRanges, block)
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

type fakeBoundRoute struct {
	root     string
	token    string
	proxyURL string
}

func (r fakeBoundRoute) Root() string { return r.root }
func (r fakeBoundRoute) Prepare(_ context.Context, args []string) (string, []string, []string, error) {
	return "agy", args, os.Environ(), nil
}
func (r fakeBoundRoute) Redact(text string) string {
	return proxyclient.RedactAgyProxyText(text, r.token, r.proxyURL)
}

func TestBoundProcessErrorRedactsAllFormsAndPreservesSentinels(t *testing.T) {
	const secret = "custom-proxy-secret-value"
	const token = secret + "#workstation"
	const proxyURL = "https://team:" + secret + "%23workstation@proxy.example.test:443"
	basic := base64.StdEncoding.EncodeToString([]byte("team:" + token))
	p := &Provider{route: fakeBoundRoute{root: t.TempDir(), token: token, proxyURL: proxyURL}}

	// 1. Bound RPC error wrapped with ErrHelperForkUnavailable.
	rpcErr := &acp.RPCError{Code: -32001, Message: "dial " + proxyURL + ": connection refused"}
	err := p.processError(fmt.Errorf("%w: %w", core.ErrHelperForkUnavailable, rpcErr))
	if !errors.Is(err, core.ErrHelperForkUnavailable) {
		t.Fatalf("redaction dropped ErrHelperForkUnavailable: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("proxy token leaked in redacted fork error: %v", err)
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("diagnostic lost in redacted fork error: %v", err)
	}
	if strings.Count(err.Error(), core.ErrHelperForkUnavailable.Error()) != 1 {
		t.Fatalf("duplicate sentinel prefix in redacted fork error: %v", err)
	}

	// 2. Auth-required RPC error wrapped with ErrHelperForkUnavailable preserves sentinel.
	authErr := &acp.RPCError{Code: -32000, Message: "Authentication required"}
	err = p.processError(fmt.Errorf("%w: %w", core.ErrHelperForkUnavailable, authErr))
	if !errors.Is(err, core.ErrHelperForkUnavailable) || !strings.Contains(err.Error(), "proxy operator") {
		t.Fatalf("bound auth fork error lost sentinel or operator guidance: %v", err)
	}

	// 3. Non-RPC errors containing raw secret, URL-encoded secret, or Basic auth are redacted.
	for name, raw := range map[string]string{
		"non-rpc url":      "protocol framing error near " + proxyURL,
		"raw token":        "connect failed with " + token,
		"encoded token":    "connect failed with " + url.QueryEscape(token),
		"proxy auth basic": "rejected Proxy-Authorization: Basic " + basic,
		"bare basic":       "rejected Basic " + basic,
	} {
		t.Run(name, func(t *testing.T) {
			got := p.processError(errors.New(raw))
			if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), basic) {
				t.Fatalf("credential leaked in %s: %v", name, got)
			}
		})
	}
}

func TestBoundImportsRejectPersonalAndForeignState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	personal, err := New("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareRoot(personal.root); err != nil {
		t.Fatal(err)
	}
	if err := personal.newSessionDir(); err != nil {
		t.Fatal(err)
	}
	personal.state.Format = "acp"
	personal.state.SessionID = "personal-session"
	raw, ok := personal.ExportProviderState()
	if !ok {
		t.Fatal("failed to export personal state")
	}

	bound, err := NewWithRoute("", nil, fakeBoundRoute{root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := bound.ImportProviderState(raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := bound.ExportProviderState(); ok || !bound.skipManifest {
		t.Fatal("bound provider resumed personal conversation state")
	}
}

func TestBoundOwnerlessGCKeepsManifestOnCleanErrorAndRetries(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	clock := &manualClock{now: now}
	p := &Provider{root: root, route: fakeBoundRoute{root: root}, timers: clock}
	if err := prepareRoot(root); err != nil {
		t.Fatal(err)
	}
	dir := oldOwnerlessProfile(t, p, "bound-orphan")

	// Simulate transient proxy/clean failure.
	p.auxiliary = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "definitely-not-an-installed-agy")
	}
	p.gcOwnerless(context.Background())
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("bound GC removed manifest after transient clean failure: %v", err)
	}

	// After recovery and retention/GC interval, retry succeeds and removes the profile.
	// Creating owner.lock during the failed attempt updates dir mtime to now.
	clock.now = now.Add(ownerlessRetention + 2*time.Hour)
	p.auxiliary = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestACPHelper$", "--", "--agy-fixture"}, args...)...)
	}
	p.gcOwnerless(context.Background())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("bound GC did not remove manifest after recovery: %v", err)
	}
}
