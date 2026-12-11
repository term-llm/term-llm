package usage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func stubUsageConfig(t *testing.T, cfg *config.Config) {
	t.Helper()
	old := loadProviderUsageConfig
	t.Cleanup(func() { loadProviderUsageConfig = old })
	loadProviderUsageConfig = func() (*config.Config, error) { return cfg, nil }
}

func TestAgyBinUsageUsesConfiguredProxyBinding(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("AGY proxy workers require macOS or Linux")
	}

	hosts := []string{"oauth2.googleapis.com", "www.googleapis.com", "daily-cloudcode-pa.googleapis.com"}
	ca := usageProxyTestCA(t, hosts...)
	access := "agy-access-tlv2-" + strings.Repeat("a", 42) + "A"
	refresh := "agy-refresh-tlv2-" + strings.Repeat("b", 42) + "A"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/shared/.well-known/term-llm/agy-proxy" || r.Header.Get("Authorization") != "Bearer "+usageProxyTestToken {
			t.Error("unexpected AGY discovery request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"protocol_version": 2, "token_mode": "vault", "hosts": hosts,
			"certificate_pem": string(ca), "proxy_url": "http://" + r.Host, "route": "shared",
			"access_placeholder": access, "refresh_placeholder": refresh, "expires_in": 3600,
		}); err != nil {
			t.Errorf("encode AGY discovery: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	root := server.URL + "/shared"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: usageProxyTestToken}}); err != nil {
		t.Fatal(err)
	}
	stubUsageConfig(t, &config.Config{Providers: map[string]config.ProviderConfig{
		"agy-bin": {Env: map[string]string{"TERM_LLM_AGY_PROXY_ROOT": root}},
	}})
	fixtureDir := t.TempDir()
	t.Setenv("HOME", fixtureDir)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TERM_LLM_CLI_WIRE_TRACE", "")
	t.Setenv("PATH", fixtureDir+":/usr/bin:/bin")
	// Distinct exit codes identify failed checks without printing proxy or OAuth values.
	script := `#!/bin/sh
set -eu
auth="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
if [ "$#" -eq 1 ] && [ "$1" = --version ]; then
  [ -f "$auth" ] || exit 91
  : > "$HOME/version-checked"
  echo 1.5.13
  exit 0
fi
[ "$#" -eq 2 ] && [ "$1" = usage ] && [ "$2" = --json ] || exit 92
[ -n "$HOME" ] && [ "$HOME" != "${0%/*}" ] && [ . -ef "$HOME/../neutral" ] || exit 93
[ -f "$HOME/version-checked" ] || exit 94
case "$HTTPS_PROXY" in http://*) ;; *) exit 95 ;; esac
proxy_host="${HTTPS_PROXY##*@}"
proxy_host="${proxy_host#http://}"
case "$proxy_host" in 127.0.0.1:*) ;; *) exit 95 ;; esac
[ "$proxy_host" = '` + server.Listener.Addr().String() + `' ] || exit 95
grep -Fq '"access_token":"` + access + `"' "$auth" || exit 96
grep -Fq '"refresh_token":"` + refresh + `"' "$auth" || exit 97
cat <<'USAGE'
` + string(safeUsageFixture) + `
USAGE
`
	if err := os.WriteFile(filepath.Join(fixtureDir, "agy"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runAgyBinUsage(context.Background(), &out, false); err != nil {
		t.Fatalf("runAgyBinUsage: %v", err)
	}
	for _, want := range []string{"Live through credential proxy", "Gemini Models", "25% used"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, &out)
		}
	}
}

func TestAgyBinUsageInvalidBindingNoFallback(t *testing.T) {
	stubUsageConfig(t, &config.Config{Providers: map[string]config.ProviderConfig{
		"agy-bin": {ProxyBinding: "https://unregistered.example.test/agy"},
	}})
	err := runAgyBinUsage(context.Background(), &bytes.Buffer{}, false)
	if err == nil || !strings.Contains(err.Error(), "no direct fallback") {
		t.Fatalf("error = %v", err)
	}
}

func TestRedactAgyProxyToken(t *testing.T) {
	err := redactAgyProxyToken(errors.New("agy usage request failed: proxy http://r:"+usageProxyTestToken+"@h"), usageProxyTestToken)
	if strings.Contains(err.Error(), usageProxyTestToken) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("token not redacted: %v", err)
	}
	secret := "sk-tlp-" + strings.Repeat("a", 64)
	if err := redactAgyProxyToken(errors.New("failed for "+secret), secret+".work"); strings.Contains(err.Error(), secret) {
		t.Fatal("tagged worker leaked its untagged credential")
	}
	basic := base64.StdEncoding.EncodeToString([]byte("team:" + usageProxyTestToken))
	for _, raw := range []string{
		"agy usage request failed: Proxy-Authorization: Basic " + basic,
		"agy usage request failed: Basic " + basic,
	} {
		got := redactAgyProxyToken(errors.New(raw), usageProxyTestToken)
		if strings.Contains(got.Error(), basic) || !strings.Contains(got.Error(), "[redacted]") {
			t.Fatalf("Basic auth header not redacted: %v", got)
		}
	}
}

func TestUsageCLIRoutesNamedBoundAgyAlias(t *testing.T) {
	const root = "https://alias-usage.example.test/team"
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	termDir := filepath.Join(cfgDir, "term-llm")
	if err := os.MkdirAll(termDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(termDir, "config.yaml"), []byte("providers:\n  work-agy:\n    type: agy-bin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: usageProxyTestToken}}); err != nil {
		t.Fatal(err)
	}
	stubUsageConfig(t, &config.Config{Providers: map[string]config.ProviderConfig{
		"work-agy": {Type: config.ProviderTypeAgyBin, ProxyBinding: root},
	}})
	var gotRoot string
	stubAgyUsage(t, func(_ context.Context, pc *config.ProviderConfig) ([]byte, error) {
		if pc != nil {
			gotRoot = pc.ProxyBinding
		}
		return safeUsageFixture, nil
	})
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	opts := NewOptions()
	opts.Provider = "work-agy"
	if err := opts.Run(cmd, nil); err != nil {
		t.Fatalf("named agy-bin alias usage failed: %v", err)
	}
	if gotRoot != root || !strings.Contains(out.String(), "Live through credential proxy") {
		t.Fatalf("gotRoot=%q out=%s", gotRoot, out.String())
	}
}

type tokenEchoWriter struct{ token string }

func (w tokenEchoWriter) Write([]byte) (int, error) {
	return 0, errors.New("write rejected by " + w.token)
}

// stubAgyProxyUsage registers a scoped agy-bin binding whose usage command is replaced.
func stubAgyProxyUsage(t *testing.T, command func(context.Context, *config.ProviderConfig) ([]byte, error)) {
	t.Helper()
	root := "https://proxy.example.test/agy"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: usageProxyTestToken}}); err != nil {
		t.Fatal(err)
	}
	stubUsageConfig(t, &config.Config{Providers: map[string]config.ProviderConfig{"agy-bin": {ProxyBinding: root}}})
	stubAgyUsage(t, command)
}

func assertAgyProxyTokenRedacted(t *testing.T, err error) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), usageProxyTestToken) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error = %v", err)
	}
}

func TestAgyBinUsageRedactsProxyTokenFromWriteErrors(t *testing.T) {
	stubAgyProxyUsage(t, func(context.Context, *config.ProviderConfig) ([]byte, error) { return []byte(agyUsageFixture), nil })
	for _, jsonOutput := range []bool{false, true} {
		assertAgyProxyTokenRedacted(t, runAgyBinUsage(context.Background(), tokenEchoWriter{usageProxyTestToken}, jsonOutput))
	}
}

func TestLiveReportAgyBinRedactsProxyToken(t *testing.T) {
	for name, command := range map[string]func(context.Context, *config.ProviderConfig) ([]byte, error){
		"worker error": func(context.Context, *config.ProviderConfig) ([]byte, error) {
			return nil, errors.New("proxy worker failed for " + usageProxyTestToken)
		},
		// Normalization quotes the malformed reset time in its error.
		"normalization error": func(context.Context, *config.ProviderConfig) ([]byte, error) {
			return []byte(strings.Replace(agyUsageFixture, "2026-09-01T00:00:00Z", usageProxyTestToken, 2)), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			stubAgyProxyUsage(t, command)
			report, err := LiveReport(context.Background(), "agy-bin")
			if report != nil {
				t.Fatalf("report = %+v", report)
			}
			assertAgyProxyTokenRedacted(t, err)
		})
	}
}
