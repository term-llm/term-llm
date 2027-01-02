package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/mcpauth"
	"github.com/term-llm/term-llm/internal/app/runtime/mcpstart"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMCPConfigFlagsRegistration(t *testing.T) {
	supported := []*cli.Command{askCmd, chatCmd, execCmd, loopCmd, editCmd, mcpLoginCmd, mcpLogoutCmd}
	for _, c := range supported {
		for _, flagName := range []string{"mcp-config", "strict-mcp-config"} {
			if c.Flags().Lookup(flagName) == nil {
				t.Errorf("command %q missing expected --%s flag", c.CommandPath(), flagName)
			}
		}
	}

	// serve and all serve subcommands must not expose --mcp-config or --strict-mcp-config.
	var checkAbsent func(*cli.Command)
	checkAbsent = func(c *cli.Command) {
		for _, flagName := range []string{"mcp-config", "strict-mcp-config"} {
			if c.Flags().Lookup(flagName) != nil || c.PersistentFlags().Lookup(flagName) != nil {
				t.Errorf("command %q must not expose --%s", c.CommandPath(), flagName)
			}
		}
		for _, child := range c.Commands() {
			checkAbsent(child)
		}
	}
	checkAbsent(serveCmd)

	// Flags are command-local, not pre-command.
	for _, args := range [][]string{
		{"--mcp-config", "a.json", "ask", "hi"},
		{"--strict-mcp-config", "ask", "hi"},
	} {
		if got := normalizePreCommandFlags(append([]string(nil), args...)); !reflect.DeepEqual(got, args) {
			t.Fatalf("normalizePreCommandFlags(%v) = %v, want unchanged", args, got)
		}
	}
}

func TestStrictMCPConfigAloneYieldsNoServers(t *testing.T) {
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{
		"global_srv": {Command: "echo"},
	})

	overlay, err := mcp.ParseConfigOverlay(nil, true)
	must.NoErr(t, err, "ParseConfigOverlay(nil, true)")
	if overlay == nil || !overlay.Strict || len(overlay.Names()) != 0 {
		t.Fatalf("overlay = %+v, want empty strict overlay", overlay)
	}

	mgr, err := mcpauth.LoadManager(nil, true)
	must.NoErr(t, err, "LoadManager(nil, true)")
	if !mgr.StrictConfig() || len(mgr.AvailableServers()) != 0 {
		t.Fatalf("strict manager: strict=%v available=%v", mgr.StrictConfig(), mgr.AvailableServers())
	}

	var warnings bytes.Buffer
	prepared, err := mcpstart.PrepareSelection("", "global_srv", false, &warnings, mcpstart.OverlayLoader(overlay, nil), mcpstart.PrepareOptions{Overlay: overlay})
	must.NoErr(t, err, "PrepareSelection")
	if prepared.Active != "" || prepared.CanPersist() {
		t.Fatalf("prepared = %+v, want Active=\"\" and CanPersist=false", prepared)
	}
}

func TestMCPLoginAndLogoutResolveOverlayServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{})

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer httpSrv.Close()

	overlayPath := filepath.Join(t.TempDir(), "overlay.json")
	data, err := json.Marshal(map[string]any{
		"mcpServers": map[string]mcp.ServerConfig{
			"ov_stdio":  {Command: "echo"},
			"ov_remote": {Type: "http", URL: httpSrv.URL + "/mcp"},
		},
	})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(overlayPath, data, 0o600))

	oldLoginConfigs, oldLoginStrict := mcpLoginMCPConfigs, mcpLoginStrictMCPConfig
	oldLoginNoBrowser := mcpLoginNoBrowser
	oldLogoutConfigs, oldLogoutStrict, oldLogoutLocal := mcpLogoutMCPConfigs, mcpLogoutStrictMCPConfig, mcpLogoutLocal
	t.Cleanup(func() {
		mcpLoginMCPConfigs, mcpLoginStrictMCPConfig = oldLoginConfigs, oldLoginStrict
		mcpLoginNoBrowser = oldLoginNoBrowser
		mcpLogoutMCPConfigs, mcpLogoutStrictMCPConfig, mcpLogoutLocal = oldLogoutConfigs, oldLogoutStrict, oldLogoutLocal
	})

	t.Run("login resolves overlay stdio server", func(t *testing.T) {
		mcpLoginMCPConfigs = []string{overlayPath}
		mcpLoginStrictMCPConfig = false
		mcpLoginNoBrowser = true
		c := &cli.Command{}
		c.SetContext(context.Background())
		var out, errBuf bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errBuf)
		err := mcpLogin(c, []string{"ov_stdio"})
		if err == nil || !strings.Contains(err.Error(), "does not use automatic OAuth") {
			t.Fatalf("expected non-OAuth error proving overlay server resolved, got %v", err)
		}
	})

	t.Run("login resolves overlay http server", func(t *testing.T) {
		mcpLoginMCPConfigs = []string{overlayPath}
		mcpLoginStrictMCPConfig = true
		mcpLoginNoBrowser = true
		c := &cli.Command{}
		c.SetContext(context.Background())
		var out, errBuf bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errBuf)
		err := mcpLogin(c, []string{"ov_remote"})
		if err == nil || !strings.Contains(err.Error(), "start MCP sign-in") {
			t.Fatalf("expected OAuth start attempt proving overlay server resolved, got %v", err)
		}
	})

	t.Run("logout resolves overlay server", func(t *testing.T) {
		mcpLogoutMCPConfigs = []string{overlayPath}
		mcpLogoutStrictMCPConfig = true
		mcpLogoutLocal = true
		c := &cli.Command{}
		c.SetContext(context.Background())
		var out bytes.Buffer
		c.SetOut(&out)
		must.NoErr(t, mcpLogout(c, []string{"ov_remote"}), "mcpLogout overlay server")
		if !strings.Contains(out.String(), "Signed out of ov_remote") {
			t.Fatalf("stdout = %q", out.String())
		}
	})
}
