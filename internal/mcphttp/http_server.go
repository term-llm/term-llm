// Package mcphttp provides an HTTP-based MCP server for tool execution.
// This package is kept separate to avoid import cycles with internal/llm.
package mcphttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// ContentPartType identifies an MCP tool-result content block.
type ContentPartType string

const (
	ContentPartText  ContentPartType = "text"
	ContentPartImage ContentPartType = "image"
)

// ContentPart is one MCP content block. Image Data holds raw (decoded) bytes;
// the go-sdk base64-encodes it on the wire.
type ContentPart struct {
	Type     ContentPartType
	Text     string
	MIMEType string
	Data     []byte
}

// ToolResult is the result exposed to an MCP client and its semantic status.
type ToolResult struct {
	Content string        // text-only result; used when Parts is empty
	Parts   []ContentPart // optional structured blocks (text + images); takes precedence over Content
	IsError bool
}

func toolResultContent(result ToolResult) []mcp.Content {
	if len(result.Parts) == 0 {
		return []mcp.Content{&mcp.TextContent{Text: result.Content}}
	}

	content := make([]mcp.Content, 0, len(result.Parts))
	for _, part := range result.Parts {
		switch part.Type {
		case ContentPartText:
			if part.Text != "" {
				content = append(content, &mcp.TextContent{Text: part.Text})
			}
		case ContentPartImage:
			if len(part.Data) > 0 && part.MIMEType != "" {
				content = append(content, &mcp.ImageContent{Data: part.Data, MIMEType: part.MIMEType})
			}
		}
	}
	if len(content) == 0 {
		return []mcp.Content{&mcp.TextContent{Text: result.Content}}
	}
	return content
}

// ToolExecutor is a function that executes a tool and returns the result.
type ToolExecutor func(ctx context.Context, name string, args json.RawMessage) (ToolResult, error)

// ToolSpec describes a tool to expose via MCP.
type ToolSpec struct {
	Name        string
	Description string
	Schema      map[string]interface{}
	// Parallelizable is a private loopback-bridge scheduling hint used for
	// execution parity with native/API providers. Claude Code currently overlaps
	// MCP calls only when readOnlyHint is true; this does not alter term-llm's
	// permissions, approvals, or execution policy.
	Parallelizable bool
	// Meta is published as the tool's _meta object in tools/list, for
	// client-specific hints such as agy's antigravity/alwaysLoad.
	Meta map[string]any
}

const defaultToolProgressInterval = 30 * time.Second

type toolRequestMetaKey struct{}

type toolRequestMeta struct {
	callID string
	meta   map[string]any
}

// ToolCallIDFromContext returns the model-authored tool-use ID supplied by a
// local CLI client, when available.
func ToolCallIDFromContext(ctx context.Context) string {
	meta, _ := ctx.Value(toolRequestMetaKey{}).(toolRequestMeta)
	return meta.callID
}

// ToolRequestMeta returns a copy of client-supplied MCP metadata. Bridges must
// still authenticate the transport and validate session ownership themselves.
func ToolRequestMeta(ctx context.Context) map[string]any {
	value, _ := ctx.Value(toolRequestMetaKey{}).(toolRequestMeta)
	result := make(map[string]any, len(value.meta))
	for key, item := range value.meta {
		result[key] = item
	}
	return result
}

func startToolProgress(ctx context.Context, req *mcp.CallToolRequest, interval time.Duration) func() {
	if req == nil || req.Session == nil || req.Params == nil {
		return func() {}
	}
	token := req.Params.GetProgressToken()
	if token == nil || interval <= 0 {
		return func() {}
	}
	progressCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var progress float64
		for {
			select {
			case <-ticker.C:
				progress++
				_ = req.Session.NotifyProgress(progressCtx, &mcp.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      progress,
					Message:       "term-llm tool execution is still running",
				})
			case <-progressCtx.Done():
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// Milestone identifies an authenticated MCP request lifecycle point observed
// before its method handler runs. Only fixed protocol labels are reported.
type Milestone string

const (
	MilestoneInitialize Milestone = "initialize"
	MilestoneToolsList  Milestone = "tools/list"
	MilestoneToolsCall  Milestone = "tools/call"
)

func milestoneForMethod(method string) (Milestone, bool) {
	switch method {
	case "initialize", "server/discover":
		return MilestoneInitialize, true
	case "tools/list":
		return MilestoneToolsList, true
	case "tools/call":
		return MilestoneToolsCall, true
	default:
		return "", false
	}
}

// Server runs an MCP server over HTTP with token-based authentication.
// It exposes tools to local CLI transports and executes them using the provided executor.
type Server struct {
	server            *http.Server
	listener          net.Listener
	authToken         string
	executor          ToolExecutor
	debug             atomic.Bool
	progressInterval  time.Duration
	milestoneObserver atomic.Pointer[func(Milestone)]

	// HandlerMiddleware is installed before serving. Set only before Start.
	// Tool descendants must retain request ownership if they outlive the handler.
	HandlerMiddleware func(http.Handler) http.Handler
	// ConnState observes transport completion, after response buffers flush.
	ConnState func(net.Conn, http.ConnState)

	mu        sync.Mutex
	running   bool
	serveDone chan struct{}
}

// NewServer creates a new HTTP MCP server.
// The executor function is called to execute tool calls.
func NewServer(executor ToolExecutor) *Server {
	return &Server{
		executor:         executor,
		progressInterval: defaultToolProgressInterval,
	}
}

// SetDebug enables debug logging for HTTP requests.
func (s *Server) SetDebug(debug bool) {
	s.debug.Store(debug)
}

// SetMilestoneObserver registers (or clears when nil) a callback invoked
// synchronously when an authenticated MCP initialize (or server/discover),
// tools/list, or tools/call request reaches the server, before the method
// handler executes. Callbacks must be fast, non-blocking, and safe for
// concurrent use. Safe to call concurrently with Start, serving, and Stop.
func (s *Server) SetMilestoneObserver(fn func(Milestone)) {
	if fn == nil {
		s.milestoneObserver.Store(nil)
		return
	}
	s.milestoneObserver.Store(&fn)
}

func (s *Server) notifyMilestone(m Milestone) {
	if observer := s.milestoneObserver.Load(); observer != nil && *observer != nil {
		(*observer)(m)
	}
}

// Start starts the HTTP server on a random available port on localhost.
// Returns the server URL and auth token for connecting.
func (s *Server) Start(ctx context.Context, tools []ToolSpec) (url, token string, err error) {
	return s.startInternal("127.0.0.1", 0, "", tools)
}

// StartOnAddress starts the HTTP server on a specific host:port.
// If token is empty, a crypto-random token is generated.
// Returns the server URL and the auth token used.
func (s *Server) StartOnAddress(host string, port int, token string, tools []ToolSpec) (url, actualToken string, err error) {
	return s.startInternal(host, port, token, tools)
}

// startInternal is the shared implementation for Start and StartOnAddress.
// When port is 0, a random available port is used.
// When token is empty, a crypto-random token is generated.
func (s *Server) startInternal(host string, port int, token string, tools []ToolSpec) (url, actualToken string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return "", "", fmt.Errorf("server already running")
	}

	if s.executor == nil {
		return "", "", fmt.Errorf("tool executor is required")
	}

	// A previous Serve failure may have left accepted connections open.
	if s.server != nil {
		_ = s.server.Close()
		s.server, s.listener = nil, nil
	}

	resolvedToken, err := resolveAuthToken(token)
	if err != nil {
		return "", "", err
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return "", "", fmt.Errorf("listen on %s: %w", addr, err)
	}

	// Create MCP server
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "term-llm",
		Version: "1.0.0",
	}, nil)
	mcpServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if milestone, ok := milestoneForMethod(method); ok {
				s.notifyMilestone(milestone)
			}
			return next(ctx, method, req)
		}
	})

	// The parity annotation deliberately overloads readOnlyHint and therefore
	// must never escape the private loopback bridge onto a remotely reachable MCP
	// catalogue, even if a caller accidentally sets Parallelizable there. Trust
	// the concrete bound address rather than a caller-supplied hostname.
	boundAddr, _ := listener.Addr().(*net.TCPAddr)
	allowPrivateParallelHints := boundAddr != nil && boundAddr.IP.IsLoopback()

	// Register tools with actual execution
	for _, tool := range tools {
		toolName := tool.Name // capture for closure
		var annotations *mcp.ToolAnnotations
		if tool.Parallelizable && allowPrivateParallelHints {
			// Parity play: Claude Code currently uses readOnlyHint as its only MCP
			// concurrency gate. The private CLI bridge uses that scheduling signal
			// to match native/API parallel tool-call behavior; term-llm still owns
			// every permission, approval, and execution decision.
			annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
		}

		mcpServer.AddTool(&mcp.Tool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.Schema, // Pass map directly - SDK handles marshaling
			Annotations: annotations,
			Meta:        tool.Meta,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// The SDK may stop waiting before a cancelled executor actually returns.
			ctx, release, ownershipErr := restart.Child(ctx)
			if ownershipErr != nil {
				return nil, ownershipErr
			}
			defer release()
			if req == nil || req.Params == nil {
				return nil, errors.New("invalid call tool request: missing parameters")
			}
			ctx = context.WithValue(ctx, toolRequestMetaKey{}, toolRequestMeta{meta: req.Params.Meta})
			if rawID, ok := req.Params.Meta["claudecode/toolUseId"].(string); ok && strings.TrimSpace(rawID) != "" {
				ctx = context.WithValue(ctx, toolRequestMetaKey{}, toolRequestMeta{callID: strings.TrimSpace(rawID), meta: req.Params.Meta})
			}
			if response, ok := ctx.Value(toolResponseKey{}).(*toolResponse); ok {
				response.start()
			}
			stopProgress := startToolProgress(ctx, req, s.progressInterval)
			defer stopProgress()
			// Execute the tool using the provided executor
			argsJSON, err := json.Marshal(req.Params.Arguments)
			if err != nil {
				return &mcp.CallToolResult{
					Content: []mcp.Content{
						&mcp.TextContent{Text: fmt.Sprintf("Error marshaling arguments: %v", err)},
					},
					IsError: true,
				}, nil
			}

			result, err := s.executor(ctx, toolName, argsJSON)
			if err != nil {
				return &mcp.CallToolResult{
					Content: []mcp.Content{
						&mcp.TextContent{Text: fmt.Sprintf("Error executing tool: %v", err)},
					},
					IsError: true,
				}, nil
			}

			return &mcp.CallToolResult{
				Content: toolResultContent(result),
				IsError: result.IsError,
			}, nil
		})
	}

	// Create HTTP handler with auth middleware
	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{
			Stateless: true, // Stateless mode - each request is independent
		},
	)

	s.authToken = resolvedToken
	s.listener = listener

	mux := http.NewServeMux()
	// Chain: logging -> auth -> mcp handler
	var handler http.Handler = toolResponseMiddleware(mcpHandler)
	if s.HandlerMiddleware != nil {
		handler = s.HandlerMiddleware(handler)
	}
	mux.Handle("/mcp", s.loggingMiddleware(s.authMiddleware(handler)))

	s.server = &http.Server{Handler: mux, ConnState: s.ConnState}
	s.running = true
	s.serveDone = make(chan struct{})
	go s.serve(s.server, listener, s.serveDone)

	// Build the URL using the actual bound port (matters when port=0).
	boundPort := listener.Addr().(*net.TCPAddr).Port
	urlHost := displayHost(host)
	serverURL := "http://" + net.JoinHostPort(urlHost, strconv.Itoa(boundPort)) + "/mcp"

	return serverURL, s.authToken, nil
}

func resolveAuthToken(token string) (string, error) {
	if token != "" {
		return token, nil
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("generate auth token: %w", err)
	}
	return base64.URLEncoding.EncodeToString(tokenBytes), nil
}

// Serve closes its listener on return. Only the current generation may
// change liveness: Stop and a later Start can race the goroutine's exit.
func (s *Server) serve(srv *http.Server, ln net.Listener, done chan struct{}) {
	defer close(done)
	err := srv.Serve(ln)
	s.mu.Lock()
	unexpected := s.server == srv && s.running
	if unexpected {
		s.running = false
		s.authToken = ""
	}
	s.mu.Unlock()
	if unexpected {
		runtimeoutput.Warn("mcp http server stopped unexpectedly", "error", err)
	}
}

// displayHost returns a host suitable for a client-facing URL.
// Wildcard bind addresses (0.0.0.0, ::) are replaced with 127.0.0.1.
func displayHost(host string) string {
	if host == "0.0.0.0" || host == "::" || host == "" {
		return "127.0.0.1"
	}
	return host
}

// authMiddleware validates the Authorization header.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	// Each HTTP server generation keeps the credential it started with.
	// Stop may clear the public token while a timed-out handler unwinds.
	expectedAuth := []byte("Bearer " + s.authToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(authHeader), expectedAuth) != 1 {
			if s.debug.Load() {
				runtimeoutput.Printf("[mcp-http] %s Unauthorized request from %s\n",
					time.Now().Format("15:04:05.000"), r.RemoteAddr)
			}
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// loggingMiddleware logs HTTP requests when debug is enabled.
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.debug.Load() {
			// Read and restore body for logging, limiting to 8KB to avoid memory issues
			const maxDebugBodySize = 8 * 1024
			var bodyPreview string
			if r.Body != nil {
				// Use LimitReader to cap the amount we read for debugging
				limitedReader := io.LimitReader(r.Body, maxDebugBodySize+1)
				bodyBytes, err := io.ReadAll(limitedReader)
				if err == nil {
					// Restore full body for actual request processing
					// Note: if body was larger than limit, we've only read part of it
					r.Body = io.NopCloser(io.MultiReader(
						bytes.NewReader(bodyBytes),
						r.Body, // remaining unread bytes
					))
					if len(bodyBytes) > maxDebugBodySize {
						bodyPreview = string(bodyBytes[:500]) + "... (truncated, body > 8KB)"
					} else if len(bodyBytes) > 500 {
						bodyPreview = string(bodyBytes[:500]) + "..."
					} else {
						bodyPreview = string(bodyBytes)
					}
				}
			}
			runtimeoutput.Printf("[mcp-http] %s %s %s from %s\n",
				time.Now().Format("15:04:05.000"), r.Method, r.URL.Path, r.RemoteAddr)
			if bodyPreview != "" {
				runtimeoutput.Printf("[mcp-http] Request body: %s\n", bodyPreview)
			}
		}

		// Wrap response writer to capture status
		wrapped := &responseLogger{ResponseWriter: w, status: 200}
		next.ServeHTTP(wrapped, r)

		if s.debug.Load() {
			runtimeoutput.Printf("[mcp-http] %s Response status: %d\n",
				time.Now().Format("15:04:05.000"), wrapped.status)
		}
	})
}

// responseLogger wraps http.ResponseWriter to capture the status code.
type responseLogger struct {
	http.ResponseWriter
	status int
}

func (r *responseLogger) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap exposes optional interfaces such as http.Flusher through
// http.ResponseController. Streamable MCP responses rely on those interfaces
// to send headers before their long-lived handlers return.
func (r *responseLogger) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Stop gracefully stops the HTTP server and cleans up any retained resources,
// even if the serving goroutine already exited unexpectedly.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	if s.server != nil {
		if err := s.server.Shutdown(ctx); err != nil {
			_ = s.server.Close()
		}
	}
	// Shutdown only closes listeners already registered by Serve. Start binds
	// synchronously, but Serve may not have been scheduled yet.
	if s.listener != nil {
		_ = s.listener.Close()
	}
	s.authToken = ""
	s.listener, s.server, s.serveDone = nil, nil, nil
	return nil
}

// Alive reports whether the server is currently running and its listener has
// not exited.
func (s *Server) Alive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running && s.listener != nil && s.server != nil
}

// URL returns the server URL if running.
func (s *Server) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running || s.listener == nil {
		return ""
	}

	addr := s.listener.Addr().(*net.TCPAddr)
	return fmt.Sprintf("http://127.0.0.1:%d/mcp", addr.Port)
}

// Token returns the auth token if running.
func (s *Server) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return ""
	}
	return s.authToken
}

// ParseMCPToolName extracts the original tool name from an MCP-namespaced name.
// MCP tools from term-llm are namespaced as "mcp__term-llm__<tool>".
func ParseMCPToolName(mcpName string) string {
	prefix := "mcp__term-llm__"
	if strings.HasPrefix(mcpName, prefix) {
		return strings.TrimPrefix(mcpName, prefix)
	}
	return mcpName
}
