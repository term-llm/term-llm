package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/llm/core"
)

var persistentFixtureItems = []json.RawMessage{
	json.RawMessage(`{"type":"reasoning_deadline","id":"deadline","deadline":"2030-01-02T00:00:00Z","reason":"activated"}`),
	json.RawMessage(`{"type":"current_time_reminder","id":"reminder","current_time":"2030-01-01T00:00:00Z"}`),
	json.RawMessage(`{"type":"reasoning","id":"reasoning","summary":[],"encrypted_content":"opaque"}`),
	json.RawMessage(`{"type":"clock_call","id":"call-clock","call_id":"clock"}`),
	json.RawMessage(`{"type":"clock_call_output","id":"output-clock","call_id":"clock","output":"2030-01-01T00:01:00Z"}`),
	json.RawMessage(`{"type":"message","id":"message","phase":"commentary","role":"assistant","content":[{"type":"output_text","text":"Checking the data."}]}`),
	json.RawMessage(`{"type":"function_call","id":"call","call_id":"tool","name":"lookup","arguments":"{}"}`),
}

func persistentFixtureTerminal(t *testing.T) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "output": persistentFixtureItems}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func persistentFixtureReplay(t *testing.T, s Stream) Message {
	t.Helper()
	defer s.Close()
	msg := Message{Role: RoleAssistant}
	calls := 0
	_, err := core.CollectTextStream(s, func(event Event) error {
		switch event.Type {
		case EventToolCall:
			calls++
			msg.Parts = append(msg.Parts, Part{Type: PartToolCall, ToolCall: event.Tool})
			if event.Tool.ID != "tool" {
				t.Errorf("hosted clock became a client tool: %+v", event.Tool)
			}
		case EventProviderReplay:
			msg.Parts = append(msg.Parts, Part{Type: PartProviderReplay, ProviderReplay: event.ProviderReplay})
		}
		return nil
	})
	if err != nil || calls != 1 || len(msg.Parts) != len(persistentFixtureItems)+1 {
		t.Fatalf("fixture replay: calls=%d parts=%d err=%v", calls, len(msg.Parts), err)
	}
	for i, part := range msg.Parts[1:] {
		if string(part.ProviderReplay.Raw) != string(persistentFixtureItems[i]) {
			t.Fatalf("replay item %d = %s; want %s", i, part.ProviderReplay.Raw, persistentFixtureItems[i])
		}
	}
	return msg
}

func persistentFixtureRequest() ResponsesRequest {
	return ResponsesRequest{
		Model: "gpt-6.3-astra", SessionID: "session", Store: boolPtr(false), Stream: true,
		Persistent: core.NewPersistentTurn(), Messages: []Message{core.UserText("root task")},
		Reasoning: &ResponsesReasoning{Experimental: &ResponsesReasoningExperimental{Persistent: &ResponsesPersistentReasoning{Deadline: "24h"}}},
	}
}

func persistentFixtureResult() core.Message {
	return core.Message{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &core.ToolResult{ID: "tool", Content: "value"}}}}
}

func assertPersistentFullReplay(t *testing.T, wire map[string]json.RawMessage) {
	t.Helper()
	if len(wire["previous_response_id"]) != 0 {
		t.Fatalf("stateless request included a prior response ID: %s", wire["previous_response_id"])
	}
	var items []json.RawMessage
	if err := json.Unmarshal(wire["input"], &items); err != nil || len(items) != len(persistentFixtureItems)+2 {
		t.Fatalf("invalid full replay: %s (%v)", wire["input"], err)
	}
	if !slices.EqualFunc(items[1:len(items)-1], persistentFixtureItems, func(a, b json.RawMessage) bool { return string(a) == string(b) }) {
		t.Fatalf("replay lost timing, phases, encrypted state, or ordering: %s", wire["input"])
	}
	if !strings.Contains(string(items[len(items)-1]), `"type":"function_call_output"`) || !strings.Contains(string(items[len(items)-1]), `"output":"value"`) {
		t.Fatalf("missing tool result: %s", items[len(items)-1])
	}
}

func TestResponsesPersistentStatelessHTTPReplayAndHistoryIsolation(t *testing.T) {
	terminal := persistentFixtureTerminal(t)
	requests := make(chan map[string]json.RawMessage, 3)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&wire)
		first := calls.Add(1) == 1
		requests <- wire
		w.Header().Set("Content-Type", "text/event-stream")
		if first {
			// Some output arrives out of order and the remaining timing items
			// only appear in the completed response snapshot.
			for _, i := range []int{6, 2, 0} {
				fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, persistentFixtureItems[i])
			}
			fmt.Fprintf(w, "data: %s\n\n", terminal)
		} else {
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\"}}\n\n")
		}
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL, HTTPClient: server.Client()}
	req := persistentFixtureRequest()
	first, err := client.Stream(context.Background(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	replay := persistentFixtureReplay(t, first)
	req.Messages = append(req.Messages, replay, persistentFixtureResult())
	second, err := client.Stream(context.Background(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	drainStreamToDone(t, second)
	_ = second.Close()
	<-requests
	assertPersistentFullReplay(t, <-requests)

	// Reload a durable transcript: raw metadata survives for inspection, but
	// neither activation nor authority to replay another run's timing survives.
	body, err := json.Marshal(req.Messages)
	if err != nil {
		t.Fatal(err)
	}
	req = ResponsesRequest{Model: req.Model, SessionID: "session", Persistent: core.NewPersistentTurn(), Stream: true}
	if err := json.Unmarshal(body, &req.Messages); err != nil {
		t.Fatal(err)
	}
	for _, persistent := range []*core.PersistentTurn{req.Persistent, nil} {
		req.Persistent = persistent
		next, err := client.Stream(context.Background(), req, false)
		if err != nil {
			t.Fatal(err)
		}
		drainStreamToDone(t, next)
		_ = next.Close()
		input := string((<-requests)["input"])
		if strings.Contains(input, "reasoning_deadline") || strings.Contains(input, "current_time_reminder") || strings.Contains(input, "clock_call") || !strings.Contains(input, `"phase":"commentary"`) || !strings.Contains(input, `"encrypted_content":"opaque"`) {
			t.Fatalf("timing leaked or ordinary assistant metadata was removed: %s", input)
		}
	}
}

func TestResponsesPersistentWebSocketReplaysOnRejectedPreviousResponse(t *testing.T) {
	terminal := persistentFixtureTerminal(t)
	requests := make(chan map[string]json.RawMessage, 3)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for _, response := range [][]byte{
			terminal,
			[]byte(`{"type":"response.failed","status":400,"response":{"error":{"code":"previous_response_not_found","message":"missing response","param":"previous_response_id"}}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_2"}}`),
		} {
			var wire map[string]json.RawMessage
			if err := conn.ReadJSON(&wire); err != nil {
				t.Errorf("read request: %v", err)
				return
			}
			requests <- wire
			if err := conn.WriteMessage(websocket.TextMessage, response); err != nil {
				t.Errorf("write response: %v", err)
				return
			}
		}
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL, UseWebSocket: true}
	defer client.ResetConversation()
	parent, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx := withResponsesWebSocketContinuationLifetime(parent)
	req := persistentFixtureRequest()
	first, err := client.Stream(ctx, req, false)
	if err != nil {
		t.Fatal(err)
	}
	replay := persistentFixtureReplay(t, first)
	req.Messages = append(req.Messages, replay, persistentFixtureResult())
	second, err := client.Stream(ctx, req, false)
	if err != nil {
		t.Fatal(err)
	}
	drainStreamToDone(t, second)
	_ = second.Close()
	<-requests
	incremental := <-requests
	if string(incremental["previous_response_id"]) != `"resp_1"` || strings.Contains(string(incremental["input"]), "reasoning_deadline") || !strings.Contains(string(incremental["input"]), "function_call_output") {
		t.Fatalf("expected only tool result on incremental continuation: %+v", incremental)
	}
	assertPersistentFullReplay(t, <-requests)
}

func TestResponsesPersistentDeadlineIsDistinctAndNeverDispatchesTools(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls <- struct{}{}
				if status == http.StatusBadRequest {
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":{"code":"reasoning_deadline_exceeded","message":"expired"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", persistentFixtureItems[6])
				fmt.Fprint(w, "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"reasoning_deadline_exceeded\"},\"usage\":{\"input_tokens\":42}}}\n\n")
			}))
			defer server.Close()
			client := &ResponsesClient{BaseURL: server.URL, HTTPClient: server.Client()}
			s, err := client.Stream(context.Background(), persistentFixtureRequest(), false)
			if err == nil {
				defer s.Close()
				result, streamErr := core.CollectTextStream(s, func(e Event) error {
					if e.Type == EventToolCall {
						t.Errorf("expired stream dispatched a tool: %+v", e.Tool)
					}
					return nil
				})
				err = streamErr
				if result.Usage.InputTokens != 42 {
					t.Fatalf("lost usage on provider expiry: %+v", result.Usage)
				}
			}
			if !errors.Is(err, core.ErrPersistentDeadlineExceeded) || len(calls) != 1 {
				t.Fatalf("expiry error = %v after %d dispatches", err, len(calls))
			}
		})
	}
}

func TestPersistentRetriesOnlyBeforeDispatch(t *testing.T) {
	withResponsesWebSocketBaseBackoff(t, 0)
	for _, tc := range []struct {
		name   string
		status int
		err    error
		want   int
	}{
		{"dial", 0, &net.OpError{Op: "dial", Err: errors.New("unavailable")}, 2},
		{"rate limited", 429, nil, 2},
		{"uncertain proxy error", 503, nil, 1},
		{"uncertain write", 0, &net.OpError{Op: "write", Err: io.ErrUnexpectedEOF}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			req := persistentFixtureRequest()
			deadline := req.Persistent.Deadline()
			client := &ResponsesClient{BaseURL: "https://responses.test/", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if tc.err != nil {
						return nil, tc.err
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"retry later"}}`))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\"}}\n\n"))}, nil
			})}}
			stream, err := client.Stream(t.Context(), req, false)
			if err == nil {
				defer stream.Close()
				_, err = core.CollectTextStream(stream, nil)
			}
			if calls != tc.want || (err == nil) != (tc.want == 2) || !deadline.Equal(req.Persistent.Deadline()) {
				t.Fatalf("%d attempts; %v", calls, err)
			}
		})
	}
}

func TestPersistentWebSocketRetriesUpgradeNotDroppedResponse(t *testing.T) {
	withResponsesWebSocketBaseBackoff(t, 0)
	var attempts, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		upgrader := websocket.Upgrader{}
		socket, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer socket.Close()
		if _, _, err := socket.ReadMessage(); err == nil {
			writes.Add(1)
		}
		// Lose the response before its first event. No new send is safe.
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL, UseWebSocket: true}
	defer client.ResetConversation()
	stream, err := client.Stream(t.Context(), persistentFixtureRequest(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := core.CollectTextStream(stream, nil); err == nil || attempts.Load() != 2 || writes.Load() != 1 {
		t.Fatalf("upgrades=%d dispatches=%d err=%v", attempts.Load(), writes.Load(), err)
	}
}
