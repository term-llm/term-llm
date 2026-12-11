package responses

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

func TestResponsesErrorRedactionDoesNotBreakSchemaClassification(t *testing.T) {
	const reflected = "invalid_function_parameters"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"Invalid schema for function 'test_tool': %s"}}`, r.Header.Get("X-Gateway"), r.Header.Get("X-Gateway"))
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL + "/responses", HTTPClient: server.Client()}
	if err := client.SetConfiguredHeaders(map[string]string{"X-Gateway": reflected}); err != nil {
		t.Fatal(err)
	}
	_, err := client.Stream(t.Context(), ResponsesRequest{Model: "test", Stream: true}, false)
	if err == nil || strings.Contains(err.Error(), reflected) {
		t.Fatalf("expected redacted provider error, got %v", err)
	}
	if tool, ok := InvalidFunctionSchemaTool(err); !ok || tool != "test_tool" {
		t.Fatalf("redaction broke schema classification: %q, %v", tool, ok)
	}
}

func TestResponsesWebSocketRedactsEventErrorsWithoutLosingProtocolCode(t *testing.T) {
	const reflected = "invalid_function_parameters"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		value := r.Header.Get("X-Gateway")
		_ = conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"type":"error","error":{"code":%q,"message":"Invalid schema for function 'test_tool': %s"}}`, value, value))
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL + "/responses", UseWebSocket: true}
	defer client.CloseWebSocket()
	if err := client.SetConfiguredHeaders(map[string]string{"X-Gateway": reflected}); err != nil {
		t.Fatal(err)
	}
	s, err := client.Stream(t.Context(), ResponsesRequest{Model: "test", Stream: true, ForceWebSocket: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for {
		event, recvErr := s.Recv()
		if recvErr != nil {
			t.Fatalf("expected WebSocket error event: %v", recvErr)
		}
		if event.Type == EventError {
			err = event.Err
			break
		}
	}
	if err == nil || strings.Contains(err.Error(), reflected) {
		t.Fatal("WebSocket error exposed the configured header value")
	}
	if tool, ok := InvalidFunctionSchemaTool(err); !ok || tool != "test_tool" {
		t.Fatalf("redaction broke WebSocket schema classification: %q, %v (error: %T %v)", tool, ok, err, err)
	}
}

func TestResponsesWebSocketRedactsCloseReasonAndTerminationDiagnostic(t *testing.T) {
	const secret = "reflected-gateway-secret"
	old := ParentHooks.EmitDebugDiagnostic
	diagnostic := make(chan map[string]any, 1)
	ParentHooks.EmitDebugDiagnostic = func(_ context.Context, name string, values map[string]any) {
		if name == "responses_websocket_terminated" {
			select {
			case diagnostic <- values:
			default:
			}
		}
	}
	t.Cleanup(func() { ParentHooks.EmitDebugDiagnostic = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "delta": "started"}); err != nil {
			t.Error(err)
			return
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, r.Header.Get("X-Gateway")))
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL + "/responses", UseWebSocket: true}
	defer client.CloseWebSocket()
	if err := client.SetConfiguredHeaders(map[string]string{"X-Gateway": secret}); err != nil {
		t.Fatal(err)
	}
	s, err := client.Stream(t.Context(), ResponsesRequest{Model: "test", Stream: true, ForceWebSocket: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for {
		event, recvErr := s.Recv()
		if recvErr != nil {
			t.Fatalf("expected WebSocket termination event: %v", recvErr)
		}
		if event.Type == EventError {
			err = event.Err
			break
		}
	}
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation || closeErr.Text != secret {
		t.Fatal("close-frame protocol classification was lost")
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatal("surfaced WebSocket error was not redacted")
	}
	select {
	case got := <-diagnostic:
		if line := fmt.Sprint(got); strings.Contains(line, secret) || !strings.Contains(line, "[redacted]") {
			t.Fatal("termination diagnostic was not redacted")
		}
	default:
		t.Fatal("missing termination diagnostic")
	}
}

func TestResponsesConfiguredHeadersAcrossTransports(t *testing.T) {
	var httpAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/independent" {
			if r.Header.Get("X-Gateway") != "" {
				t.Error("unrelated WebSocket endpoint received configured headers")
			}
		} else if r.Header.Get("X-Gateway") != "extra" {
			t.Error("data-plane request missing configured header")
		}
		if r.Header.Get("Authorization") != "Bearer native" || r.Header.Get("X-Request") != "request" || r.Header.Get("X-Identity") != "native" {
			t.Error("configured extras displaced native or per-request headers")
		}
		if websocket.IsWebSocketUpgrade(r) {
			if r.Header.Get("OpenAI-Beta") != responsesWebSocketBetaHeader {
				t.Error("unexpected WebSocket protocol header")
			}
			u := websocket.Upgrader{}
			conn, err := u.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if _, _, err := conn.ReadMessage(); err == nil {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_ws"}}`))
			}
			return
		}
		if httpAttempts.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http\"}}\n\n")
	}))
	defer server.Close()
	client := &ResponsesClient{
		BaseURL: server.URL + "/responses", HTTPClient: server.Client(),
		UseWebSocket: true, ExtraHeaders: map[string]string{"X-Identity": "native"},
		GetAuthHeader: func() string { return "Bearer native" }, OnAuthRetry: func(context.Context) error { return nil },
	}
	if err := client.SetConfiguredHeaders(map[string]string{"X-Gateway": "extra", "X-Identity": "fake", "Authorization": "fake", "X-Request": "fake", "OpenAI-Beta": "fake", "Sec-WebSocket-Key": "fake"}); err != nil {
		t.Fatal(err)
	}
	req := ResponsesRequest{Model: "test", Input: []ResponsesInputItem{{Type: "message", Role: "user", Content: "hi"}}, Stream: true, ExtraHeaders: map[string]string{"X-Request": "request"}}
	for _, transport := range []string{"HTTP retry", "same endpoint WebSocket", "independent WebSocket endpoint"} {
		t.Run(transport, func(t *testing.T) {
			clone := cloneResponsesClientFreshConversation(client)
			defer clone.CloseWebSocket()
			req.ForceHTTP = transport == "HTTP retry"
			req.ForceWebSocket = !req.ForceHTTP
			if transport == "independent WebSocket endpoint" {
				clone.WebSocketURL, _ = responsesWebSocketURL(server.URL + "/independent")
			}
			s, err := clone.Stream(context.Background(), req, false)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for {
				event, err := s.Recv()
				if err != nil {
					t.Fatal(err)
				}
				if event.Type == EventDone {
					break
				}
			}
		})
	}
	if httpAttempts.Load() != 2 {
		t.Fatal("HTTP did not exercise an auth retry")
	}
}
