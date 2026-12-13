package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStripRequestHeadersSubpathAndNativeScope(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%t", native), func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "opaque" || r.URL.RequestURI() != "/api/messages?q=a%2Fb" {
					t.Errorf("request target or body changed: %s %q (%v)", r.URL, body, err)
				}
				wantHeaders := map[string][]string{"X-Trusted": {"configured"}, "X-Keep": {"ordinary"}}
				wantTrailers := http.Header{"X-Checksum": {"safe"}}
				if native {
					wantHeaders["X-Private"] = []string{"first", "second"}
					wantTrailers["X-Private-Tail"] = []string{"sensitive"}
				} else {
					wantHeaders["X-Private"] = nil
				}
				for name, want := range wantHeaders {
					if got := r.Header.Values(name); !slices.Equal(got, want) {
						t.Errorf("%s = %v, want %v", name, got, want)
					}
				}
				if r.Header.Get("X-Local") != "" || r.Header.Get("X-Sibling-Auth") != "" || !reflect.DeepEqual(r.Trailer, wantTrailers) {
					t.Errorf("credentials or unsafe trailers survived: headers=%v trailers=%v", r.Header, r.Trailer)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Private", "response header")
				io.WriteString(w, "data: response\n\n")
			}))
			defer up.Close()
			s := testService(t)
			r := Route{Name: "subpaths", LocalPrefix: "/r/", Enabled: true, AllowHTTP: true, Rules: []RouteRule{
				{PathPrefix: "/first/", Upstream: up.URL + "/api", CallerAuth: Auth{Header: "X-Local", Prefix: "Local "},
					SetHeaders: map[string]HeaderRule{"X-Trusted": {Value: new("configured")}}},
				{PathPrefix: "/second/", Upstream: up.URL, CallerAuth: Auth{Header: "X-Sibling-Auth"}},
			}}
			configure(t, s, Config{Routes: []Route{r}, StripRequestHeaders: []string{"X-Private", "X-Private-*", "X-Local", "X-Trusted"}}, nil)
			token := caller(t, s, r.Name)
			req := httptest.NewRequest(http.MethodPost, "/r/first/messages?q=a%2Fb", nil)
			req.Header = http.Header{"X-Local": {"Local " + token}, "X-Sibling-Auth": {"sibling"}, "X-Private": {"first", "second"}, "X-Keep": {"ordinary"}, "X-Trusted": {"inherited"}}
			req.ContentLength = -1
			req.Trailer = http.Header{"X-Private-Tail": nil, "X-Checksum": nil, "X-Trusted": nil, "X-Sibling-Auth": nil}
			req.Body = &relayEOFBody{Reader: strings.NewReader("opaque"), finish: func() {
				req.Trailer.Set("X-Private-Tail", "sensitive")
				req.Trailer.Set("X-Checksum", "safe")
				req.Trailer.Set("X-Trusted", "inherited trailer")
				req.Trailer.Set("X-Sibling-Auth", "sibling trailer")
				req.Trailer.Set("X-Late-Undeclared", "not whitelisted at dispatch")
			}}
			if native {
				// Exercise the same scoped forward entry used by mapped inner CONNECT requests.
				ar := s.snap.selectRoute(req.URL.EscapedPath())
				req = req.WithContext(context.WithValue(req.Context(), claudeForwardScopeKey{}, claudeForwardScope{route: ar.Name, authority: ar.authority}))
			}
			before := req.Header.Clone()
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != 200 || w.Body.String() != "data: response\n\n" || w.Header().Get("X-Private") != "response header" {
				t.Fatalf("response = %d %q %v", w.Code, w.Body.String(), w.Header())
			}
			if !reflect.DeepEqual(req.Header, before) || req.Trailer.Get("X-Private-Tail") != "sensitive" || req.Trailer.Get("X-Trusted") != "inherited trailer" {
				t.Fatal("original request headers or trailers were modified")
			}
			duplicate := httptest.NewRequest(http.MethodPost, req.URL.RequestURI(), nil)
			duplicate.Header = before.Clone()
			duplicate.Header.Add("X-Trusted", "duplicate")
			w = httptest.NewRecorder()
			s.ServeHTTP(w, duplicate)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("duplicate configured header: status = %d", w.Code)
			}
		})
	}
}

func TestStripRequestHeadersNativeCONNECT(t *testing.T) {
	f := newClaudeSharedHTTPFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		claudeSharedIssueCode(w, 3600, sharedFixtureScope)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Cookie") != "" {
			t.Errorf("native request headers: %v", r.Header)
		}
		io.WriteString(w, `{"data":[]}`)
	})
	device, _ := claudeSharedEnrolledWorkers(t, f)
	func() {
		f.service.mu.Lock()
		defer f.service.mu.Unlock()
		c := f.service.snap.config
		c.StripRequestHeaders = []string{"Anthropic-*", "Authorization"}
		configure(t, f.service, c, f.service.snap.secrets)
	}()
	discovery := f.discover(t, device, http.StatusOK)
	client := claudeSharedNativeClient(t, discovery, device.Token)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+claudeAPIHost+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+discovery.AccessPlaceholder)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Cookie", "local=must-not-leak")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK || string(body) != `{"data":[]}` {
		t.Fatalf("native catalog = %d %q (%v)", resp.StatusCode, body, err)
	}
	f.assertAccesses(t, sharedFixtureAccess)
}

func TestStripRequestHeadersAccountCatalog(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []string
		want  int
	}{
		{name: "default pass-through", want: http.StatusForbidden},
		{name: "strip inherited", rules: []string{"CF-Access-*", "X-Employee", "Authorization", "ChatGPT-Account-ID"}, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.RequestURI() != "/api/models?client=fixture" || !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer synthetic-old-access"}) ||
					!slices.Equal(r.Header.Values("ChatGPT-Account-ID"), []string{"synthetic-account-id"}) || r.Header.Get("CF-Aig-Metadata") != "application" ||
					r.Header.Get("CDN-Loop") != "example-hop" {
					t.Errorf("catalog target, trusted credentials or unrelated headers changed: %s %v", r.URL, r.Header)
				}
				if len(r.Header.Values("CF-Access-JWT-Assertion")) != 0 || len(r.Header.Values("X-Employee")) != 0 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				io.WriteString(w, `{"models":[]}`)
			}))
			defer up.Close()
			s := testService(t)
			testAccount(t, s, "chatgpt", up, false)
			r := accountRoute(up.URL)
			r.Allow = []string{"GET /models"}
			configure(t, s, Config{Routes: []Route{r}, StripRequestHeaders: tc.rules}, nil)
			token := caller(t, s, r.Name)
			req := httptest.NewRequest(http.MethodGet, "/account/models?client=fixture", nil)
			req.Header = http.Header{"Authorization": {"Bearer " + token}, "Chatgpt-Account-Id": {"placeholder"},
				"Cf-Access-Jwt-Assertion": {"ingress assertion"}, "X-Employee": {"one", "two"}, "Cf-Aig-Metadata": {"application"}, "Cdn-Loop": {"example-hop"}}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != tc.want || (w.Code == http.StatusOK && w.Body.String() != `{"models":[]}`) {
				t.Fatalf("catalog = %d %q, want %d", w.Code, w.Body.String(), tc.want)
			}
			req.Header.Add("ChatGPT-Account-ID", "duplicate")
			w = httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest || calls.Load() != 1 {
				t.Fatalf("duplicate account identity: status=%d, upstream calls=%d", w.Code, calls.Load())
			}
		})
	}
}

func TestStripRequestHeadersRelay(t *testing.T) {
	s := testService(t)
	var calls atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "opaque" || r.URL.RequestURI() != "/posts.json?ordinary=yes" {
			t.Errorf("relay target or body changed: %s %q (%v)", r.URL, body, err)
		}
		if len(r.Header.Values("X-Private-Trace")) != 0 || r.Header.Get("X-Relay-Token") != "" || r.Header.Get("X-Keep") != "ordinary" ||
			!slices.Equal(r.Header.Values("Api-Key"), []string{relaySecrets["relay-key"].Value}) || !slices.Equal(r.Header.Values("Api-Username"), []string{"alice"}) {
			t.Errorf("relay strippings, fixed key or approved value wrong: %v", r.Header)
		}
		if want := (http.Header{"X-Checksum": {"safe"}}); !reflect.DeepEqual(r.Trailer, want) {
			t.Errorf("trailers = %v, want %v", r.Trailer, want)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	c := relayConfig(up.URL, "Api-Username")
	c.StripRequestHeaders = []string{"X-Private-*", "Api-*", "X-Relay-Token"}
	configure(t, s, c, relaySecrets)
	token := relayClient(t, s, "Alice", "alice").Token
	server := httptest.NewServer(s)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	for _, tc := range []struct {
		query     string
		duplicate bool
		want      int
	}{
		{query: "ordinary=yes", want: http.StatusNoContent},
		{query: "ordinary=yes", duplicate: true, want: http.StatusBadRequest},
		{query: "api-key=inherited", want: http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/relay/posts.json?"+tc.query, io.NopCloser(strings.NewReader("opaque")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = http.Header{"X-Relay-Token": {"Local " + token}, "Api-Key": {"untrusted"}, "X-Private-Trace": {"one", "two"}, "X-Keep": {"ordinary"}}
		req.Trailer = http.Header{"Api-Username": {"untrusted"}, "X-Private-Tail": {"sensitive"}, "X-Checksum": {"safe"}}
		if tc.duplicate {
			// The second value doesn't exist in the inbound trailer map until EOF.
			req.Trailer.Set("Api-Key", "duplicate")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.want {
			t.Fatalf("relay = %d %q (%v), want %d", resp.StatusCode, body, err, tc.want)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

func TestStripRequestHeadersWebSocket(t *testing.T) {
	clientFrame := []byte{0x89, 0x80, 1, 2, 3, 4} // Masked ping with no payload.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validWebsocketRequest(r) || r.Header.Get("X-Private-Trace") != "" || r.Header.Get("Sec-WebSocket-Protocol") != "responses" || r.Header.Get("X-Upstream-Key") != "Real trusted" {
			t.Errorf("invalid upstream handshake: %v", r.Header)
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		if err := rw.Flush(); err != nil {
			t.Error(err)
			return
		}
		got := make([]byte, len(clientFrame))
		if _, err := io.ReadFull(rw, got); err != nil || !bytes.Equal(got, clientFrame) {
			t.Errorf("frame = %x (%v), want %x", got, err, clientFrame)
			return
		}
		_, _ = conn.Write([]byte{0x8a, 0x00}) // Unmasked empty pong.
	}))
	defer up.Close()
	s := testService(t)
	r := route("ws", "/ws/", up.URL, "X-Local", "key")
	r.WebSocket = true
	configure(t, s, Config{Routes: []Route{r}, StripRequestHeaders: []string{"X-Private-*", "X-Upstream-Key", "Upgrade"}}, map[string]material{"key": boundMaterial(t, up.URL, "trusted")})
	token := caller(t, s, r.Name)
	wsDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(wsDone)
		s.ServeHTTP(w, r)
	}))
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /ws/socket HTTP/1.1\r\nHost: local\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Protocol: responses\r\nX-Local: Local %s\r\nX-Private-Trace: inherited\r\nX-Upstream-Key: spoofed\r\n\r\n", token)
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake = %v (%v)", resp, err)
	}
	if _, err := conn.Write(clientFrame); err != nil {
		t.Fatal(err)
	}
	pong := make([]byte, 2)
	if _, err := io.ReadFull(reader, pong); err != nil || !bytes.Equal(pong, []byte{0x8a, 0x00}) {
		t.Fatalf("pong = %x (%v)", pong, err)
	}
	conn.Close()
	select {
	case <-wsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("socket did not close")
	}
}
