package tooldiscovery

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestInspectServersAuthorizedAndEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	configDir := filepath.Join(home, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0700))
	policy := filepath.Join(configDir, "config.yaml")
	must.NoErr(t, os.WriteFile(policy, []byte("{}"), 0600))
	manager := mcp.NewManagerWithConfig(&mcp.Config{Servers: map[string]mcp.ServerConfig{
		"has__tools": inspectServerFixture("tools"),
		"empty":      inspectServerFixture("empty"),
		"failed":     {Command: filepath.Join(home, "secret-command")},
		"stopped":    {},
	}})
	t.Cleanup(manager.StopAll)
	p := &Planner{manager: manager, engine: engine.NewEngine(nil, nil)}
	startInspectServer(t, manager, "has__tools", mcp.StatusReady)
	startInspectServer(t, manager, "empty", mcp.StatusReady)
	startInspectServer(t, manager, "failed", mcp.StatusFailed)

	snapshot := manager.CatalogueSnapshot()
	if len(snapshot.Tools) != 1 {
		t.Fatalf("expected one tool in fixture, got %d", len(snapshot.Tools))
	}
	tool := snapshot.Tools[0]
	entry := core.CatalogueEntry{Server: tool.Server, Spec: tool.ToolSpec()}
	empty := core.CatalogueServer{Name: "empty", Status: "Ready (empty catalogue)"}
	failed := core.CatalogueServer{Name: "failed", Status: "Failed"}
	ready := core.CatalogueServer{Name: "has__tools", Status: "Ready"}
	assertInspectServers(t, inspectServers(p, snapshot, nil), empty, failed)
	assertInspectServers(t, inspectServers(p, snapshot, []core.CatalogueEntry{entry}), empty, failed, ready)

	p.engine.SetAllowedToolsFilter([]string{"local-only"})
	assertInspectServers(t, inspectServers(p, snapshot, []core.CatalogueEntry{entry}))
	p.engine.SetAllowedToolsFilter([]string{tool.Name})
	assertInspectServers(t, inspectServers(p, snapshot, []core.CatalogueEntry{entry}), ready)
	p.engine.ClearAllowedTools()

	must.NoErr(t, os.WriteFile(policy, []byte("mcp: {servers: {failed: {agents: []}}}"), 0600))
	// Inspection is cache-only: only an explicit policy refresh may read the
	// new file and revoke visibility. Failed servers can retain their state.
	assertInspectServers(t, inspectServers(p, snapshot, nil), empty, failed)
	must.NoErr(t, manager.RefreshPolicy())
	if status, _ := manager.ServerStatus("failed"); status != mcp.StatusFailed {
		t.Fatalf("expected cached failed state after revocation, got %s", status)
	}
	assertInspectServers(t, inspectServers(p, snapshot, nil), empty)

	must.NoErr(t, manager.Disable("has__tools"))
	assertInspectServers(t, inspectServers(p, snapshot, []core.CatalogueEntry{entry}))
	assertInspectServers(t, inspectServers(p, manager.CatalogueSnapshot(), nil), empty)
}

func TestInspectServersStartingAndNeedsAuth(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	transport := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/starting":
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		case "/protected":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(transport.Close)
	manager := mcp.NewManagerWithConfig(&mcp.Config{Servers: map[string]mcp.ServerConfig{
		"starting":  {Type: "http", URL: transport.URL + "/starting"},
		"protected": {Type: "http", URL: transport.URL + "/protected", OAuth: &mcp.OAuthConfig{ClientID: "public-client"}},
	}})
	t.Cleanup(manager.StopAll)
	p := &Planner{manager: manager, engine: engine.NewEngine(nil, nil)}
	// The endpoint never answers, so startup cannot complete before the read.
	must.NoErr(t, manager.Enable(t.Context(), "starting"))
	starting := core.CatalogueServer{Name: "starting", Status: "Starting"}
	assertInspectServers(t, inspectServers(p, manager.CatalogueSnapshot(), nil), starting)
	startInspectServer(t, manager, "protected", mcp.StatusAuthRequired)
	assertInspectServers(t, inspectServers(p, manager.CatalogueSnapshot(), nil),
		core.CatalogueServer{Name: "protected", Status: "Authentication required"}, starting)
}

func TestInspectServersRefreshFailureUsesCachedCatalogue(t *testing.T) {
	manager := mcp.NewManagerWithConfig(&mcp.Config{Servers: map[string]mcp.ServerConfig{"cache": inspectServerFixture("tools")}})
	t.Cleanup(manager.StopAll)
	p := &Planner{manager: manager, engine: engine.NewEngine(nil, nil)}
	startInspectServer(t, manager, "cache", mcp.StatusReady)
	snapshot := manager.CatalogueSnapshot()
	if len(snapshot.Tools) != 1 {
		t.Fatalf("expected one tool in fixture, got %d", len(snapshot.Tools))
	}
	tool := snapshot.Tools[0]
	rows := []core.CatalogueEntry{{Server: tool.Server, Spec: tool.ToolSpec()}}
	assertInspectServers(t, inspectServers(p, snapshot, rows), core.CatalogueServer{Name: "cache", Status: "Ready"})

	refresh := make(chan mcp.CatalogueEvent, 2)
	manager.SetCatalogueChangeHandler(func(event mcp.CatalogueEvent) {
		if event.Err != nil {
			select {
			case refresh <- event:
			default:
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err := manager.CallCatalogTool(ctx, tool.Server, tool.OriginalName, tool.Name, []byte(`{}`))
	must.NoErr(t, err)
	select {
	case <-refresh:
	case <-ctx.Done():
		t.Fatal("no failed refresh event")
	}
	if manager.CatalogueSnapshot() != snapshot {
		t.Fatal("failed refresh changed the cached snapshot")
	}
	assertInspectServers(t, inspectServers(p, snapshot, rows), core.CatalogueServer{Name: "cache", Status: "Refresh failed; using cached catalogue"})
	assertInspectServers(t, inspectServers(p, snapshot, nil))
}

func assertInspectServers(t *testing.T, got []core.CatalogueServer, want ...core.CatalogueServer) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("servers = %+v, want %+v", got, want)
	}
}

func startInspectServer(t *testing.T, manager *mcp.Manager, name string, want mcp.ServerStatus) {
	t.Helper()
	updates := make(chan mcp.StatusUpdate, 4)
	manager.SetStatusChannel(updates)
	defer manager.SetStatusChannel(nil)
	must.NoErr(t, manager.Enable(t.Context(), name))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		select {
		case update := <-updates:
			if update.Name != name || update.Status == mcp.StatusStarting {
				continue
			}
			if update.Status != want {
				t.Fatalf("server %s = %s (%v), want %s", name, update.Status, update.Error, want)
			}
			return
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s to reach %s", name, want)
		}
	}
}

const inspectServerFixtureEnv = "TERM_LLM_INSPECT_SERVER_FIXTURE"

func inspectServerFixture(mode string) mcp.ServerConfig {
	return mcp.ServerConfig{Command: os.Args[0], Args: []string{"-test.run=^TestInspectServersMCPFixture$"}, Env: map[string]string{inspectServerFixtureEnv: mode}}
}

func TestInspectServersMCPFixture(t *testing.T) {
	mode := os.Getenv(inspectServerFixtureEnv)
	if mode == "" {
		t.Skip("MCP subprocess fixture")
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "inspect-server-fixture", Version: "1"}, nil)
	if mode == "tools" {
		// The SDK subscribes asynchronously. Removing the tool before the
		// subscription is registered would lose the list-changed notification.
		subscribed := make(chan struct{})
		markSubscribed := sync.OnceFunc(func() { close(subscribed) })
		server.AddSendingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
			return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
				if method == "notifications/subscriptions/acknowledged" {
					markSubscribed()
				}
				return next(ctx, method, req)
			}
		})
		var lists atomic.Int32
		server.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
			return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
				if method == "tools/list" && lists.Add(1) > 1 {
					return nil, errors.New("private refresh error including a credential")
				}
				return next(ctx, method, req)
			}
		})
		sdkmcp.AddTool(server, &sdkmcp.Tool{Name: "trigger_refresh"}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, any, error) {
			select {
			case <-subscribed:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
			server.RemoveTools("trigger_refresh")
			return &sdkmcp.CallToolResult{}, nil, nil
		})
	}
	if err := server.Run(t.Context(), &sdkmcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
