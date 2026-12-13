package clibin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fakeCLIModeEnv = "TERM_LLM_TEST_FAKE_CLI"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeCLIModeEnv); mode != "" {
		os.Exit(runFakeCLIMode(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// writeGoFakeCLI installs a thin wrapper executable that re-execs this test
// binary in the requested fake CLI mode. This avoids launching Python shims
// (which can take ~2s under isolated HOME) or piping megabytes through BSD tr.
func writeGoFakeCLI(t *testing.T, dir, name, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	path := filepath.Join(dir, name)
	script := fmt.Sprintf("#!/bin/sh\nexport %s=%q\nexec %q \"$@\"\n", fakeCLIModeEnv, mode, exe)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
	return path
}

func runFakeCLIMode(mode string, args []string) int {
	switch mode {
	case "claude_context_passive":
		return runFakeClaudeContextPassive(args)
	case "claude_startup_steering":
		return runFakeClaudeStartupSteering()
	case "claude_native_interrupt":
		return runFakeClaudeNativeInterrupt()
	case "claude_pipes_before_stdin":
		// Exceed both OS pipes and the 256-record stdout channel before
		// reading a prompt larger than the stdin pipe.
		writeRepeatedBytes(os.Stderr, 'e', 512<<10)
		pad := strings.Repeat("x", 1024)
		for range 320 {
			fmt.Fprintf(os.Stdout, `{"type":"rate_limit_event","pad":%q}`+"\n", pad)
		}
		r := bufio.NewReader(os.Stdin)
		line, err := r.ReadString('\n')
		if err != nil || line != strings.Repeat("p", 512<<10)+"\n" {
			return 1
		}
		fmt.Fprintln(os.Stdout, `{"type":"result","result":"done"}`)
		interrupt, err := r.ReadString('\n')
		if err != nil || !strings.Contains(interrupt, `"subtype":"interrupt"`) {
			return 2
		}
		if _, err := r.ReadByte(); err != io.EOF {
			return 3
		}
		return 0
	case "oversized_stdout_claude":
		r := bufio.NewReader(os.Stdin)
		_, _ = r.ReadString('\n')
		writeRepeatedBytes(os.Stdout, 'x', 12582912)
		return 0
	case "oversized_stderr_claude":
		r := bufio.NewReader(os.Stdin)
		_, _ = r.ReadString('\n')
		writeRepeatedBytes(os.Stderr, 'x', 3145728)
		fmt.Fprintln(os.Stdout, `{"type":"system","session_id":"test-session","model":"sonnet","tools":[]}`)
		fmt.Fprintln(os.Stdout, `{"type":"result","is_error":false,"result":"ok","usage":{"input_tokens":1,"output_tokens":1,"cache_read_input_tokens":0}}`)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown fake CLI mode: %q\n", mode)
		return 2
	}
}

func writeRepeatedBytes(w io.Writer, b byte, total int) {
	chunk := bytes.Repeat([]byte{b}, 64<<10)
	for remaining := total; remaining > 0; {
		n := len(chunk)
		if remaining < n {
			n = remaining
		}
		written, err := w.Write(chunk[:n])
		if err != nil {
			return
		}
		remaining -= written
	}
}

func emitFakeJSON(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal fake json: %v\n", err)
		os.Exit(1)
	}
	_, _ = os.Stdout.Write(append(raw, '\n'))
}

func runFakeClaudeContextPassive(args []string) int {
	const (
		opus   = "claude-opus-5-5"
		sonnet = "claude-sonnet-5-5"
	)
	assistant := func(model string, tokens int, id string, parent any) {
		if id == "" {
			id = "main"
		}
		msg := map[string]any{"id": id}
		if model != "" {
			msg["model"] = model
		}
		if tokens >= 0 {
			msg["usage"] = map[string]any{"input_tokens": tokens}
		}
		emitFakeJSON(map[string]any{
			"type":               "assistant",
			"message":            msg,
			"parent_tool_use_id": parent,
		})
	}

	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintf(os.Stderr, "read user frame: %v\n", err)
		return 1
	}
	var user struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &user); err != nil {
		fmt.Fprintf(os.Stderr, "decode user frame: %v\n", err)
		return 1
	}
	if user.Type != "user" || len(user.Message.Content) == 0 {
		fmt.Fprintf(os.Stderr, "unexpected user frame: %s\n", line)
		return 1
	}
	mode := user.Message.Content[0].Text
	emitFakeJSON(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": "test-session",
		"model":      "unverified-init-model",
	})

	var usage map[string]any
	switch mode {
	case "learn":
		assistant(opus, 123, "main", nil)
		assistant("", 999, "unknown", nil)
		usage = map[string]any{
			"opus[1m]": map[string]any{"canonicalModel": opus, "contextWindow": 1000000},
		}
	case "same", "extended":
		if mode == "extended" {
			modelIdx := slices.Index(args, "--model")
			resumeIdx := slices.Index(args, "--resume")
			if modelIdx < 0 || modelIdx+1 >= len(args) || args[modelIdx+1] != "opus[1m]" {
				fmt.Fprintf(os.Stderr, "expected --model opus[1m], got %v\n", args)
				return 1
			}
			if resumeIdx < 0 || resumeIdx+1 >= len(args) || args[resumeIdx+1] != "test-session" {
				fmt.Fprintf(os.Stderr, "expected --resume test-session, got %v\n", args)
				return 1
			}
		}
		assistant(opus, 123, "main", nil)
		usage = map[string]any{
			"haiku": map[string]any{"contextWindow": 200000},
		}
	case "result-only":
		usage = map[string]any{
			opus: map[string]any{"contextWindow": 77000},
		}
	case "no-real-assistant":
		assistant("", 9, "main", nil)
		assistant("<synthetic>", 10, "main", nil)
		assistant(opus, 11, "main", "toolu_side")
		usage = map[string]any{
			opus: map[string]any{"contextWindow": 88000},
		}
	case "ephemeral":
		assistant(sonnet, 321, "main", nil)
		usage = map[string]any{
			sonnet: map[string]any{"contextWindow": 204800},
		}
	case "fallback":
		assistant(opus, 123, "main", nil)
		assistant(sonnet, -1, "fallback", nil)
		assistant("", 456, "fallback", nil)
		usage = map[string]any{
			opus:         map[string]any{"contextWindow": 1000000},
			"sonnet":     map[string]any{"canonicalModel": sonnet, "contextWindow": 200000},
			"sonnet[1m]": map[string]any{"canonicalModel": sonnet, "contextWindow": 1000000},
		}
	case "different":
		assistant(sonnet, 456, "main", nil)
		usage = map[string]any{
			opus: map[string]any{"contextWindow": 1000000},
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown mode: %q\n", mode)
		return 1
	}

	emitFakeJSON(map[string]any{
		"type":       "result",
		"subtype":    "success",
		"result":     "done",
		"modelUsage": usage,
	})
	rest, err := io.ReadAll(r)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin EOF: %v\n", err)
		return 1
	}
	if len(rest) != 0 {
		fmt.Fprintf(os.Stderr, "unexpected trailing stdin: %q\n", string(rest))
		return 1
	}
	return 0
}

func runFakeClaudeStartupSteering() int {
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintf(os.Stderr, "read user frame: %v\n", err)
		return 1
	}
	var user struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &user); err != nil {
		fmt.Fprintf(os.Stderr, "decode user frame: %v\n", err)
		return 1
	}
	if user.Type != "user" || len(user.Message.Content) == 0 || user.Message.Content[0].Text != "hello" {
		fmt.Fprintf(os.Stderr, "unexpected user frame: %s\n", line)
		return 1
	}
	fmt.Fprintln(os.Stdout, `{"type":"result","result":"done"}`)

	var requests []map[string]any
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var frame struct {
			Type      string         `json:"type"`
			RequestID string         `json:"request_id"`
			Request   map[string]any `json:"request"`
		}
		if err := json.Unmarshal([]byte(raw), &frame); err != nil {
			fmt.Fprintf(os.Stderr, "decode control frame: %v\n", err)
			return 1
		}
		if frame.Type != "control_request" || frame.RequestID == "" {
			fmt.Fprintf(os.Stderr, "unexpected control frame: %s\n", raw)
			return 1
		}
		requests = append(requests, frame.Request)
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "scan control frames: %v\n", err)
		return 1
	}
	if len(requests) != 1 || len(requests[0]) != 1 || requests[0]["subtype"] != "interrupt" {
		fmt.Fprintf(os.Stderr, "unexpected control requests: %#v\n", requests)
		return 1
	}
	return 0
}

func runFakeClaudeNativeInterrupt() int {
	r := bufio.NewReader(os.Stdin)
	firstLine, err := r.ReadString('\n')
	if err != nil && len(firstLine) == 0 {
		return 2
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(firstLine), &first); err != nil || first["type"] != "user" {
		return 2
	}
	readyPath := os.Getenv("CLAUDE_INTERRUPT_READY")
	if err := os.WriteFile(readyPath, nil, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write ready file: %v\n", err)
		return 2
	}
	ctrlLine, err := r.ReadString('\n')
	if err != nil && len(ctrlLine) == 0 {
		return 3
	}
	var control struct {
		Type      string         `json:"type"`
		RequestID string         `json:"request_id"`
		Request   map[string]any `json:"request"`
	}
	if err := json.Unmarshal([]byte(ctrlLine), &control); err != nil || control.Type != "control_request" || control.Request["subtype"] != "interrupt" {
		return 3
	}
	emitFakeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": control.RequestID,
			"response":   map[string]any{"still_queued": []any{}},
		},
	})
	emitFakeJSON(map[string]any{
		"type": "stream_event",
		"event": map[string]any{
			"type":  "content_block_delta",
			"delta": map[string]any{"type": "text_delta", "text": "partial"},
		},
	})
	emitFakeJSON(map[string]any{
		"type":     "result",
		"subtype":  "error_during_execution",
		"is_error": true,
		"result":   "interrupted by user",
		"usage":    map[string]any{},
	})
	return 1
}
