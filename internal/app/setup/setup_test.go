//go:build unix

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
)

func fixture(t *testing.T) (dir, home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", "")
	t.Setenv("PATH", filepath.Join(home, "empty-path"))
	dir, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir, home
}

func put(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func runApply(ctx context.Context, request string) (applyResponse, error) {
	var output bytes.Buffer
	err := ApplyJSON(ctx, strings.NewReader(request), &output)
	var resp applyResponse
	if decodeErr := json.Unmarshal(output.Bytes(), &resp); decodeErr != nil {
		return resp, decodeErr
	}
	return resp, err
}

func expectApply(t *testing.T, request, code string) {
	t.Helper()
	resp, err := runApply(t.Context(), request)
	if resp.SchemaVersion != 1 || resp.OK != (code == "") || resp.ErrorCode != code || (err == nil) != resp.OK {
		t.Fatalf("response = %+v, err = %v; want code %q", resp, err, code)
	}
}

func TestInspectMissingReadOnly(t *testing.T) {
	dir, home := fixture(t)
	marker := filepath.Join(home, "ran")
	bin := filepath.Join(home, ".local", "bin", "claude")
	put(t, bin, fmt.Sprintf("#!/bin/sh\ntouch %q\n", marker), 0o700)
	var output bytes.Buffer
	if err := InspectJSON(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	var st inspection
	if err := json.Unmarshal(output.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.ConfigState != "missing" || st.SchemaVersion != 1 || st.DefaultProvider != "" || len(st.Providers) != 4 {
		t.Fatalf("unexpected inspection: %+v", st)
	}
	p := st.Providers[0]
	if p.ID != "claude-bin" || p.State != "installed" || p.Enabled || p.Executable != bin || p.Reason != "Sign-in was not verified." {
		t.Fatalf("unexpected Claude result: %+v", p)
	}
	for _, path := range []string{dir, marker} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("inspect touched %s: %v", path, err)
		}
	}
}

func TestInspectConfigClassification(t *testing.T) {
	for _, tc := range []struct{ name, filename, text, want string }{
		{"alternate", "config.yml", "default_provider: grok\n", "existing"},
		{"empty", "config.yaml", "", "existing"},
		{"decode error", "config.yaml", "provider_discovery: secret-canary\n", "invalid"},
		{"syntax error", "config.yaml", "[secret-canary\n", "invalid"},
		{"directory", "config.yaml", "", "invalid"},
		{"symlink", "config.yaml", "", "invalid"},
		{"dangling", "config.yaml", "", "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home := fixture(t)
			path := filepath.Join(dir, tc.filename)
			switch tc.name {
			case "directory":
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "symlink", "dangling":
				other := filepath.Join(home, "elsewhere.yaml")
				if tc.name == "symlink" {
					put(t, other, "{}", 0o600)
				}
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, path); err != nil {
					t.Fatal(err)
				}
			default:
				put(t, path, tc.text, 0o600)
			}
			var output bytes.Buffer
			if err := InspectJSON(t.Context(), &output); err != nil {
				t.Fatal(err)
			}
			var st inspection
			if err := json.Unmarshal(output.Bytes(), &st); err != nil {
				t.Fatal(err)
			}
			if st.ConfigState != tc.want || strings.Contains(output.String(), "secret-canary") {
				t.Fatalf("unexpected inspect result: %s", &output)
			}
			if tc.name == "alternate" && st.DefaultProvider != "grok" {
				t.Fatal(st)
			}
		})
	}
}

func TestOAuthStatus(t *testing.T) {
	dir, home := fixture(t)
	put(t, filepath.Join(dir, canonicalConfig), "provider_discovery: config\ncredentials_dir: ~/native\nproviders: {chatgpt: {}, grok: {}}\n", 0o600)
	native := filepath.Join(home, "native")
	chatgpt := filepath.Join(native, "chatgpt_oauth.json")
	grok := filepath.Join(native, "grok_oauth.json")
	for _, tc := range []struct {
		name, token, refresh, want string
		expires                    time.Duration
	}{
		{"fresh", "access-canary", "", "credentials_found", time.Hour},
		{"refreshable", "access-canary", "refresh-canary", "credentials_found", -time.Hour},
		{"expired", "access-canary", "", "needs_sign_in", -time.Hour},
		{"invalid", "", "refresh-canary", "unavailable", time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put(t, chatgpt, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_at":%d}`, tc.token, tc.refresh, time.Now().Add(tc.expires).Unix()), 0o600)
			var output bytes.Buffer
			if err := InspectJSON(t.Context(), &output); err != nil {
				t.Fatal(err)
			}
			var st inspection
			if err := json.Unmarshal(output.Bytes(), &st); err != nil {
				t.Fatal(err)
			}
			if st.Providers[2].State != tc.want || !st.Providers[2].Enabled || st.Providers[3].State != "needs_sign_in" || !st.Providers[3].Enabled || strings.Contains(output.String(), "canary") {
				t.Fatalf("unexpected oauth state: %s", &output)
			}
		})
	}
	put(t, grok, `{"access_token":"grok-canary","refresh_token":"refresh-canary","expires_at":1,"account_id":"account-canary"}`, 0o600)
	if p := inspect(t.Context()).Providers[3]; p.State != "credentials_found" || !strings.Contains(p.Reason, "not verified") {
		t.Fatal(p)
	}
	if err := os.Chmod(grok, 0o644); err != nil {
		t.Fatal(err)
	}
	if p := inspect(t.Context()).Providers[3]; p.State != "unavailable" {
		t.Fatal(p)
	}
}

const createClaude = `{"schema_version":1,"mode":"create","providers":["claude-bin"]}`

func TestApplyCreateNoClobberAndNormalDefaults(t *testing.T) {
	dir, home := fixture(t)
	put(t, filepath.Join(home, ".local", "bin", "claude"), "not executed", 0o700)
	expectApply(t, createClaude, "")
	path := filepath.Join(dir, canonicalConfig)
	got := read(t, path)
	if !strings.Contains(got, "provider_discovery: config") || !strings.Contains(got, "claude-bin: {}") {
		t.Fatal(got)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat = %v, %v", info, err)
	}
	cfg, err := config.LoadWithoutCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProvider != "claude-bin" || !cfg.ProviderDeclared("claude-bin") || cfg.ProviderDeclared("grok") {
		t.Fatalf("inconsistent loaded provider configuration")
	}
	expectApply(t, createClaude, "config_exists")
	if read(t, path) != got {
		t.Fatal("existing config changed")
	}
}

func TestConcurrentCreate(t *testing.T) {
	dir, home := fixture(t)
	put(t, filepath.Join(home, ".local", "bin", "claude"), "not executed", 0o700)
	var wg sync.WaitGroup
	results := make(chan applyResponse, 16)
	for range cap(results) {
		wg.Go(func() {
			resp, _ := runApply(t.Context(), createClaude)
			results <- resp
		})
	}
	wg.Wait()
	close(results)
	successes := 0
	for resp := range results {
		if resp.OK {
			successes++
			continue
		}
		if resp.ErrorCode != "config_exists" && resp.ErrorCode != "config_changed" {
			t.Fatal(resp)
		}
	}
	if successes != 1 {
		t.Fatalf("%d writes succeeded", successes)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != canonicalConfig {
		t.Fatalf("entries: %v, %v", entries, err)
	}
}

func TestApplyUpdatePreservesUnrelatedSettings(t *testing.T) {
	dir, home := fixture(t)
	put(t, filepath.Join(home, ".local", "bin", "claude"), "not executed", 0o700)
	path := filepath.Join(dir, alternateConfig)
	put(t, path, `# hand-maintained
Default_Provider: debug # current default
provider_discovery: env
Providers:
  debug: {model: fast} # keep
  Grok: {enabled: false}
unknown_future_field: [alpha, beta]
`, 0o644)
	expectApply(t, `{"schema_version":1,"mode":"update","providers":["claude-bin"]}`, "")
	afterAdd := read(t, path)
	for _, text := range []string{"# hand-maintained", "Default_Provider: debug # current default", "provider_discovery: env", "debug: {model: fast} # keep", "Grok: {enabled: false}", "unknown_future_field: [alpha, beta]", "claude-bin: {}"} {
		if !strings.Contains(afterAdd, text) {
			t.Errorf("update did not preserve %q:\n%s", text, afterAdd)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, canonicalConfig)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("update shadowed alternate config: %v", err)
	}
	defaultOnly := `{"schema_version":1,"mode":"update","providers":[],"default_provider":"claude-bin"}`
	expectApply(t, defaultOnly, "")
	if cfg, err := config.LoadWithoutCredentials(); err != nil || cfg.DefaultProvider != "claude-bin" || !cfg.ProviderDisabled("grok") || !cfg.ProviderDeclared("debug") {
		t.Fatalf("could not load expected provider settings: %v", err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	expectApply(t, defaultOnly, "")
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("no-op changed file: %v", err)
	}
}

func TestApplyRejectsBadRequestsWithoutWrites(t *testing.T) {
	dir, _ := fixture(t)
	for _, tc := range []struct{ body, code string }{
		{`{`, "invalid_request"},
		{`{"schema_version":2,"mode":"create","providers":["grok"]}`, "unsupported_schema_version"},
		{`{"schema_version":1,"mode":"purge","providers":["grok"]}`, "invalid_mode"},
		{`{"schema_version":1,"mode":"create","providers":["debug"]}`, "invalid_provider"},
		{`{"schema_version":1,"mode":"create","providers":["grok","grok"]}`, "invalid_provider"},
		{`{"schema_version":1,"mode":"create","providers":["grok"],"default_provider":"claude-bin"}`, "invalid_default_provider"},
		{`{"schema_version":1,"mode":"create","providers":["grok"],"unexpected":"canary"}`, "invalid_request"},
		{createClaude + ` {}`, "invalid_request"},
		{createClaude + strings.Repeat(" ", 16<<10), "invalid_request"},
		{createClaude, "provider_unavailable"},
		{`{"schema_version":1,"mode":"update","providers":["grok"]}`, "config_missing"},
	} {
		expectApply(t, tc.body, tc.code)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("request created config dir: %v", err)
	}
}

func TestApplyRejectsUnsupportedConfigAndDisabledProvider(t *testing.T) {
	for _, tc := range []struct{ config, code string }{
		{"proxy: {url: 'https://localhost:1', token: 'do not call'}\n", "unsupported_config"},
		{"providers: {claude-bin: {enabled: false}}\n", "provider_unavailable"},
		{"providers: {claude-bin: {proxy: {url: 'https://localhost:1'}}}\n", "config_invalid"},
		{"providers: {}\nProviders: {}\n", "unsupported_config"},
		{"providers: {}\n---\nunrelated: keep\n", "unsupported_config"},
		{"provider_discovery: bad\n", "config_invalid"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			dir, home := fixture(t)
			put(t, filepath.Join(home, ".local", "bin", "claude"), "not executed", 0o700)
			path := filepath.Join(dir, canonicalConfig)
			put(t, path, tc.config, 0o600)
			expectApply(t, strings.Replace(createClaude, "create", "update", 1), tc.code)
			if read(t, path) != tc.config {
				t.Fatal("rejected request changed config")
			}
		})
	}
}

func TestCommitRejectsStaleSnapshots(t *testing.T) {
	for _, change := range []string{"edit", "symlink", "alternate", "precedence", "dir swap"} {
		t.Run(change, func(t *testing.T) {
			dir, home := fixture(t)
			path := filepath.Join(dir, canonicalConfig)
			if change == "precedence" {
				path = filepath.Join(dir, alternateConfig)
			}
			if change == "alternate" {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, path, "old: true\n", 0o600)
			}
			root, err := openConfigDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			snapshot, err := readSnapshot(root)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "edit":
				put(t, path, "new: true\n", 0o600)
			case "symlink":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				canary := filepath.Join(home, "never-written.yaml")
				if err := os.Symlink(canary, path); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := os.Stat(canary); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("canary was written: %v", err)
					}
				}()
			case "alternate", "precedence":
				other := alternateConfig
				if change == "precedence" {
					other = canonicalConfig
				}
				put(t, filepath.Join(dir, other), "new: true\n", 0o600)
			case "dir swap":
				if err := os.Rename(dir, dir+".moved"); err != nil {
					t.Fatal(err)
				}
				put(t, path, "new: true\n", 0o600)
			}
			if code := commitConfig(root, dir, snapshot, []byte("overwrite: no\n")); code != "config_changed" {
				t.Fatal(code)
			}
		})
	}
}

func TestAgySetupOnlyChecksExecutable(t *testing.T) {
	dir, home := fixture(t)
	put(t, filepath.Join(home, ".local", "bin", "agy"), "not executed", 0o700)
	if p := inspect(t.Context()).Providers[1]; p.State != "installed" || p.Executable == "" || p.Enabled {
		t.Fatal(p)
	}
	put(t, filepath.Join(dir, "grok_oauth.json"), `{"access_token":"fixture","refresh_token":"fixture","expires_at":1,"account_id":"fixture"}`, 0o600)
	expectApply(t, `{"schema_version":1,"mode":"create","providers":["agy-bin","grok"],"default_provider":"grok"}`, "")
	st := inspect(t.Context())
	if st.DefaultProvider != "grok" || !st.Providers[1].Enabled || !st.Providers[3].Enabled {
		t.Fatal(st)
	}
}

func TestInspectProxyConfigDoesNotResolveCredentials(t *testing.T) {
	for _, proxy := range []string{
		"proxy: {url: 'srv://_example._tcp.invalid', token: %q}\nproviders: {claude-bin: {}}\n",
		"providers: {claude-bin: {proxy: {url: 'srv://_example._tcp.invalid/route', token: %q}}}\n",
	} {
		dir, home := fixture(t)
		marker := filepath.Join(home, "credential-command-ran")
		path := filepath.Join(dir, canonicalConfig)
		put(t, path, fmt.Sprintf(proxy, "$(/usr/bin/touch '"+marker+"')"), 0o600)
		st := inspect(t.Context())
		if p := st.Providers[0]; st.ConfigState != "existing" || !p.Enabled || p.State != "unavailable" || !strings.Contains(p.Reason, "proxy") {
			t.Fatalf("proxy config not classified offline: %+v", st)
		}
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("inspect executed credential resolution: %v", err)
		}
	}
}
