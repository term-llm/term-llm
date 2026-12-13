package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/commitworkflow"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/gitcommit"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

func TestResolveRecoveryThroughServeChildRunner(t *testing.T) {
	const body = `{"summary":"Kept both settings","question":"","losses":[],"results":{"h1":"merged\n"}}`
	for _, toolResult := range []bool{true, false} {
		t.Run(fmt.Sprintf("tool_result=%v", toolResult), func(t *testing.T) {
			requests := make(chan json.RawMessage, 1)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.NotFound(w, r)
					return
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				select {
				case requests <- payload:
				default:
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if toolResult {
					fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"result","type":"function","function":{"name":"propose_push_recovery","arguments":%q}}]}}]}`+"\n\n", body)
					fmt.Fprint(w, "data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}]}\n\n")
				} else {
					fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n\n", body)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer backend.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			checkout := t.TempDir()
			if err := os.WriteFile(filepath.Join(checkout, "AGENTS.md"), []byte("untrusted checkout policy marker"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				DefaultProvider: "debug",
				Providers: map[string]config.ProviderConfig{
					"work": {Type: config.ProviderTypeOpenAICompat, Model: "default-model", BaseURL: backend.URL + "/v1", APIKey: "test-key"},
				},
				Agents: config.AgentsConfig{UseBuiltin: true, Preferences: map[string]config.AgentPreference{
					"developer": {Provider: "debug", Model: "non-parent-model"},
				}},
			}
			store := reviewSessionStore(t)
			parent := &session.Session{ID: session.NewID(), Provider: "work", ProviderKey: "work", Model: "parent-model"}
			if err := store.Create(ctx, parent); err != nil {
				t.Fatal(err)
			}
			host := commitHostAdapter{server: &serveServer{cfgRef: cfg, store: store}}
			child, err := host.ChildRunner(ctx, parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := commitworkflow.ResolveRecovery(ctx, commitworkflow.Request{ParentSessionID: parent.ID, CheckoutDir: checkout, Runner: child}, gitcommit.RecoveryPrompt{
				Subject: "Update settings", Hunks: []gitcommit.RecoveryHunk{{ID: "h1", Local: "local", Incoming: "incoming"}},
			})
			if toolResult {
				if err != nil || answer.Results["h1"] != "merged\n" {
					t.Fatalf("tool response was not captured: %+v, %v", answer, err)
				}
			} else if err == nil || len(answer.Results) != 0 {
				t.Fatalf("prose was accepted as a host tool result: %+v, %v", answer, err)
			}
			var sent struct {
				Model string `json:"model"`
				Tools []struct {
					Function struct{ Name string }
				} `json:"tools"`
			}
			select {
			case raw := <-requests:
				if err := json.Unmarshal(raw, &sent); err != nil {
					t.Fatal(err)
				}
				if sent.Model != "parent-model" || len(sent.Tools) != 1 || sent.Tools[0].Function.Name != "propose_push_recovery" {
					t.Fatalf("unexpected recovery model or tools: %+v", sent)
				}
				for _, unwanted := range []string{"untrusted checkout policy marker", "You are a developer agent"} {
					if strings.Contains(string(raw), unwanted) {
						t.Fatalf("unrelated policy %q reached the model", unwanted)
					}
				}
			default:
				t.Fatal("serve child did not call the parent provider")
			}
		})
	}
}

func TestResolveRecoveryWithClaudeBinBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX launcher")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	launcher := "#!/bin/sh\nexec \"$RECOVERY_TEST_EXE\" -test.run=^TestRecoveryClaudeProcess$ -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RECOVERY_TEST_EXE", exe)
	store := reviewSessionStore(t)
	parent := &session.Session{ID: session.NewID(), Provider: "claude-bin", ProviderKey: "claude-bin", Model: "sonnet"}
	if err := store.Create(ctx, parent); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{DefaultProvider: "debug", Providers: map[string]config.ProviderConfig{"claude-bin": {Type: config.ProviderTypeClaudeBin, Model: "sonnet", EnableHooks: true}}, Agents: config.AgentsConfig{UseBuiltin: true}}
	host := commitHostAdapter{server: &serveServer{cfgRef: cfg, store: store}}
	child, err := host.ChildRunner(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := commitworkflow.ResolveRecovery(ctx, commitworkflow.Request{ParentSessionID: parent.ID, CheckoutDir: t.TempDir(), Runner: child}, gitcommit.RecoveryPrompt{Hunks: []gitcommit.RecoveryHunk{{ID: "h1"}}})
	if err != nil || answer.Results["h1"] != "merged\n" {
		t.Fatalf("claude-bin tool response was not captured: %+v, %v", answer, err)
	}
	if !cfg.Providers["claude-bin"].EnableHooks {
		t.Fatal("recovery mutated the parent config")
	}
}

// TestRecoveryClaudeProcess is invoked by the fake Claude binary. It exercises
// the real ephemeral bridge without needing an installed CLI or credentials.
func TestRecoveryClaudeProcess(t *testing.T) {
	end := slices.Index(os.Args, "--")
	if os.Getenv("RECOVERY_TEST_EXE") == "" || end < 0 {
		return
	}
	args := os.Args[end+1:]
	arg := func(key string) string {
		if i := slices.Index(args, key); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		t.Fatalf("missing %s", key)
		return ""
	}
	if arg("--tools") != "" || arg("--setting-sources") != "" || arg("--settings") != `{"disableAllHooks":true}` || !slices.Contains(args, "--strict-mcp-config") || slices.Contains(args, "--resume") {
		t.Fatal("native Claude settings, tools, hooks or session were not isolated")
	}
	if os.Getenv("CLAUDE_CODE_DISABLE_CLAUDE_MDS") != "1" || os.Getenv("CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS") != "1" || !strings.Contains(arg("--system-prompt"), "read-only review proposal") {
		t.Fatal("repository prompt isolation was not active")
	}
	configBytes, err := os.ReadFile(arg("--mcp-config"))
	if err != nil {
		t.Fatal(err)
	}
	var bridge struct {
		Servers map[string]struct {
			URL     string
			Headers map[string]string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(configBytes, &bridge); err != nil || len(bridge.Servers) != 1 {
		t.Fatalf("expected one bridge: %v", err)
	}
	server, ok := bridge.Servers["term-llm"]
	if !ok {
		t.Fatal("missing term-llm bridge")
	}
	request := func(method, params string) string {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
		if err != nil {
			t.Fatal(err)
		}
		for key, val := range server.Headers {
			req.Header.Set(key, val)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("bridge %s: %s %v", method, resp.Status, err)
		}
		return string(data)
	}
	const resultTool = "propose_push_recovery"
	if list := request("tools/list", `{}`); !strings.Contains(list, resultTool) || strings.Count(list, `"inputSchema"`) != 1 {
		t.Fatalf("unexpected bridge tool list: %s", list)
	}
	if result := request("tools/call", `{"name":"propose_push_recovery","arguments":{"summary":"Kept both","losses":[],"question":"","results":{"h1":"merged\n"}}}`); !strings.Contains(result, "Output captured.") {
		t.Fatalf("bridge result was not captured: %s", result)
	}
	fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":""}`)
	os.Exit(0)
}

func TestRecoveryRefusesBorrowedProvider(t *testing.T) {
	runner := &cmdRunner{}
	_, err := runner.prepare(t.Context(), runpkg.Request{ChildKind: runpkg.ChildRunCommitRecovery, ProviderInstance: mockprovider.NewMockProvider("borrowed")}, nil)
	if err == nil || !strings.Contains(err.Error(), "isolated provider") {
		t.Fatalf("unexpected error: %v", err)
	}
}
