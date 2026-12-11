package agyacp

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

//go:embed testdata/initialize-1.5.25.json
var initializeFixture json.RawMessage

type helperAgent struct {
	mu       sync.Mutex
	out      sync.Mutex
	promptID json.RawMessage
	session  string
	dir      string
	toolName string
}

func (a *helperAgent) send(object any) {
	a.out.Lock()
	defer a.out.Unlock()
	_ = json.NewEncoder(os.Stdout).Encode(object)
}
func (a *helperAgent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
func (a *helperAgent) update(update any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": a.session, "update": update}})
}
func (a *helperAgent) finish(stop string) {
	a.mu.Lock()
	id := a.promptID
	a.promptID = nil
	a.mu.Unlock()
	if len(id) == 0 {
		return
	}
	if stop != "cancelled" {
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "fixture answer"}})
	}
	a.reply(id, map[string]any{"stopReason": stop, "usage": map[string]int{"inputTokens": 200, "outputTokens": 20, "cachedReadTokens": 30, "thoughtTokens": 5, "totalTokens": 255}})
}
func helperLog(method string, params any) {
	path := os.Getenv("TERM_LLM_AGY_TEST_LOG")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	defer file.Close()
	_ = json.NewEncoder(file).Encode(map[string]any{"method": method, "params": params})
}
func (a *helperAgent) tool(id, name string) {
	var cfg struct {
		Servers map[string]struct {
			URL     string            `json:"serverUrl"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	data, err := os.ReadFile(filepath.Join(a.dir, "config", "mcp_config.json"))
	if err != nil {
		panic(err)
	}
	if json.Unmarshal(data, &cfg) != nil {
		panic("config")
	}
	server := cfg.Servers["term-llm"]
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": map[string]any{"text": "fixture input"}, "_meta": map[string]any{"antigravity.google/conversation_id": a.session}}})
	request, _ := http.NewRequest("POST", server.URL, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range server.Headers {
		request.Header.Set(k, v)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		panic(err)
	}
	output, _ := io.ReadAll(response.Body)
	response.Body.Close()
	helperLog("mcp_result", map[string]any{"status": response.StatusCode, "body": string(output)})
	a.update(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    id,
		"status":        "completed",
		"content":       []map[string]any{{"type": "content", "content": map[string]string{"type": "text", "text": "result kept"}}},
		"rawOutput":     map[string]string{"text": "result kept"},
	})
	// The provider must cancel before the following permission can be granted.
	if os.Getenv("TERM_LLM_AGY_TEST_FLUSH") == "1" && id == "call-1" {
		a.send(map[string]any{"jsonrpc": "2.0", "id": 901, "method": "session/request_permission", "params": map[string]any{"sessionId": a.session, "toolCall": map[string]string{"name": "mcp_term-llm_echo", "toolCallId": "call-2"}, "options": []map[string]string{{"optionId": "yes", "kind": "allow_once"}, {"optionId": "no", "kind": "reject_once"}}}})
	} else {
		a.finish("end_turn")
	}
}

// TestACPHelper is an executable fake agent. It never invokes agy, credentials,
// account APIs or a network endpoint other than the authenticated loopback MCP.
func TestACPHelper(t *testing.T) {
	args := os.Args
	at := -1
	for i, v := range args {
		if v == "--agy-fixture" {
			at = i + 1
			break
		}
	}
	if at < 0 {
		return
	}
	args = args[at:]
	a := &helperAgent{session: "fixture-session", toolName: "echo"}
	for i, v := range args {
		if v == "--gemini-dir" && i+1 < len(args) {
			a.dir = args[i+1]
		}
	}
	a.session = "fixture-" + filepath.Base(a.dir)
	cwd, _ := os.Getwd()
	helperLog("launch", map[string]any{"args": args, "cwd": cwd, "HOME": os.Getenv("HOME"), "SSH_CLIENT": os.Getenv("SSH_CLIENT")})
	if len(args) > 0 && args[0] != "acp" {
		if args[0] == "models" {
			fmt.Println("gemini-4-neon-high\tGemini 4 Neon (High)")
		}
		os.Exit(0)
	}
	var scripts map[string][]map[string]json.RawMessage
	_ = json.Unmarshal([]byte(os.Getenv("TERM_LLM_AGY_TEST_RESPONSES")), &scripts)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	for scanner.Scan() {
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(scanner.Bytes(), &message) != nil {
			panic("invalid json")
		}
		if message.Method == "" {
			helperLog("permission_result", json.RawMessage(message.Result))
			if string(message.ID) == "900" {
				if strings.Contains(string(message.Result), `"optionId":"yes"`) {
					go a.tool("call-1", "echo")
				} else {
					a.finish("cancelled")
				}
			}
			if string(message.ID) == "902" && strings.Contains(string(message.Result), `"optionId":"yes"`) {
				go a.tool("call-2", "block")
			}
			continue
		}
		helperLog(message.Method, json.RawMessage(message.Params))
		if responses := scripts[message.Method]; len(responses) > 0 {
			step := responses[0]
			scripts[message.Method] = responses[1:]
			if string(step["exit"]) == "true" {
				os.Exit(17)
			}
			if string(step["wait"]) == "true" {
				continue
			}
			if raw := step["error"]; len(raw) > 0 {
				a.send(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": raw})
				continue
			}
			if raw := step["text"]; len(raw) > 0 {
				var text string
				_ = json.Unmarshal(raw, &text)
				a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
			}
			if raw := step["result"]; len(raw) > 0 {
				a.reply(message.ID, raw)
			} else {
				a.reply(message.ID, map[string]string{"stopReason": "end_turn"})
			}
			continue
		}
		switch message.Method {
		case "initialize":
			a.reply(message.ID, initializeFixture)
		case "session/new":
			if os.Getenv("TERM_LLM_AGY_TEST_AUTH") == "1" {
				a.send(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				continue
			}
			a.reply(message.ID, map[string]any{"sessionId": a.session, "configOptions": fixtureOptions})
		case "session/fork":
			a.session = "fork-session"
			a.reply(message.ID, map[string]string{"sessionId": a.session})
		case "session/list":
			a.reply(message.ID, map[string]any{"sessions": []map[string]string{{"sessionId": a.session}}})
		case "session/resume", "session/load":
			a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "MUST NOT REPLAY"}})
			a.reply(message.ID, map[string]any{})
		case "session/set_config_option", "session/close":
			a.reply(message.ID, map[string]any{})
		case "session/prompt":
			a.mu.Lock()
			a.promptID = append(json.RawMessage(nil), message.ID...)
			a.mu.Unlock()
			a.update(map[string]any{"sessionUpdate": "usage_update", "used": 250, "size": 1048576})
			if strings.Contains(string(message.Params), "call tool") {
				a.send(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "session/request_permission", "params": map[string]any{"sessionId": a.session, "toolCall": map[string]string{"name": "mcp_term-llm_echo", "toolCallId": "call-1"}, "options": []map[string]string{{"optionId": "yes", "kind": "allow_once"}, {"optionId": "no", "kind": "reject_once"}}}})
				if os.Getenv("TERM_LLM_AGY_TEST_PARALLEL") == "1" {
					a.send(map[string]any{"jsonrpc": "2.0", "id": 902, "method": "session/request_permission", "params": map[string]any{"sessionId": a.session, "toolCall": map[string]string{"name": "mcp_term-llm_block", "toolCallId": "call-2"}, "options": []map[string]string{{"optionId": "yes", "kind": "allow_once"}, {"optionId": "no", "kind": "reject_once"}}}})
				}
			} else if strings.Contains(string(message.Params), "wait for abort") {
				a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "waiting"}})
			} else {
				a.finish("end_turn")
			}
		case "session/cancel":
			if os.Getenv("TERM_LLM_AGY_TEST_CANCEL_ERROR") == "1" {
				a.mu.Lock()
				id := a.promptID
				a.promptID = nil
				a.mu.Unlock()
				a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32001, "message": "synthetic cancel failure"}})
			} else if os.Getenv("TERM_LLM_AGY_TEST_CANCEL_END") == "1" {
				a.finish("end_turn")
			} else {
				a.finish("cancelled")
			}
		default:
			a.send(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32601, "message": fmt.Sprintf("unsupported %s", message.Method)}})
		}
	}
	os.Exit(0)
}

var fixtureOptions = json.RawMessage(`[{"id":"model","currentValue":"gemini-4-neon","options":[{"value":"gemini-4-neon"}]},{"id":"thought_level","currentValue":"high","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]`)
