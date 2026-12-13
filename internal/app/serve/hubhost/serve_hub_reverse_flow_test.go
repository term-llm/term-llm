package hubhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/hub"
)

// Return exact chunks, so we can see how far the connector reads ahead of a
// paused browser without depending on the kernel's socket buffer size.
type reverseDownload struct {
	data           *bytes.Reader
	reads          atomic.Int64
	paused, closed chan struct{}
}

func (d *reverseDownload) Read(p []byte) (int, error) {
	n, err := d.data.Read(p)
	if d.reads.Add(1) == reverseWindow+1 {
		close(d.paused)
	}
	return n, err
}

func (d *reverseDownload) Close() error {
	close(d.closed)
	return nil
}

func TestHubReverseDownloadFlow(t *testing.T) {
	for _, ending := range []string{"resume", "cancel", "disconnect"} {
		t.Run(ending, func(t *testing.T) {
			// More than twice the old 8 MiB cutoff, including a short last frame.
			body := bytes.Repeat([]byte("0123456789abcdef!"), 1<<20)
			body = body[:len(body)-hubReverseChunkSize-17] // not a whole ACK batch
			file := &reverseDownload{data: bytes.NewReader(body), paused: make(chan struct{}), closed: make(chan struct{})}
			backend := &http.Client{Transport: hubJSONDeadlineTransport(func(req *http.Request) (*http.Response, error) {
				var reader io.ReadCloser = io.NopCloser(strings.NewReader("ready"))
				if req.URL.Path == "/chat/file" {
					reader = file
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/octet-stream"}},
					Body:       reader,
				}, nil
			})}
			node := hub.Node{ID: "video", Connection: "reverse", BasePath: "/chat", Token: "test-node"}
			s := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{node}}), nil)
			node, _ = s.registry.Lookup(node.ID)
			ts := httptest.NewServer(s.handler())
			defer ts.Close()
			done := make(chan error, 1)
			go func() {
				done <- hubReverseConnectOnce(t.Context(), ts.URL, node.ID, node.Token, "http://local", node.BasePath, backend)
			}()
			c := waitForReverseNodeConnection(t, s, node.ID)
			defer func() {
				c.closeWithError(context.Canceled)
				_ = containmentAwait(t, done)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://reverse.local/chat/file", nil)
			resp, err := s.reverse.do(ctx, node, req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			select {
			case <-file.paused:
			case <-ctx.Done():
				t.Fatal("node did not fill its initial window")
			}
			// This request must complete over the same socket while nobody drains the file.
			get := func() {
				t.Helper()
				r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://reverse.local/chat/healthz", nil)
				health, err := s.reverse.do(ctx, node, r)
				if err != nil {
					t.Fatal(err)
				}
				defer health.Body.Close()
				out, err := io.ReadAll(health.Body)
				if err != nil || string(out) != "ready" {
					t.Fatalf("sibling request: %q, %v", out, err)
				}
			}
			get()
			if n := file.reads.Load(); n != reverseWindow+1 {
				t.Fatalf("read %d chunks while paused, want %d frames + one in hand", n, reverseWindow)
			}
			switch ending {
			case "resume":
				// One large upload may own the WebSocket writer. Hold it through
				// a full window: the copier must still deliver buffered bytes,
				// then return the coalesced credits when the writer is released.
				c.writeGate <- struct{}{}
				prefix := make([]byte, reverseWindow*hubReverseChunkSize)
				_, err := io.ReadFull(resp.Body, prefix)
				<-c.writeGate
				if err != nil || !bytes.Equal(prefix, body[:len(prefix)]) {
					t.Fatalf("buffered prefix: %v", err)
				}
				body = body[len(prefix):]
				got, err := io.ReadAll(resp.Body)
				if err != nil || !bytes.Equal(got, body) {
					t.Fatalf("resumed %d/%d bytes: %v", len(got), len(body), err)
				}
			case "cancel":
				_ = resp.Body.Close()
			case "disconnect":
				c.closeWithError(io.EOF)
			}
			waitForClosed(t, file.closed, "node response body close")
			waitForHubIdle(t, c)
			if ending != "disconnect" {
				get()
			}
		})
	}
}

func TestHubReverseCumulativeCredit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender := reverseSender{wake: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		results := make(chan error, reverseWindow*2)
		go func() {
			for range reverseWindow * 2 {
				err := sender.reserve(ctx)
				results <- err
				if err != nil {
					return
				}
			}
		}()
		synctest.Wait()
		if len(results) != reverseWindow {
			t.Fatalf("initial window: %d", len(results))
		}
		sender.acknowledge(reverseWindow + 1) // never sent
		sender.acknowledge(reverseAckBatch)
		sender.acknowledge(reverseAckBatch) // duplicate
		sender.acknowledge(1)               // stale
		synctest.Wait()
		if len(results) != reverseWindow+reverseAckBatch {
			t.Fatalf("after acknowledgement: %d", len(results))
		}
		for range reverseWindow + reverseAckBatch {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("sender still paused: %v", err)
		}
	})
}

func TestHubReverseDownloadIdleReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHubReversePending()
		c := &hubReverseConnection{pending: map[string]*hubReversePending{"file": p}, ackReady: make(chan struct{}, 1)}
		released := make(chan struct{})
		p.slot.Hold(func() { close(released) })
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/file", nil)
		resp, err := c.buildHTTPResponseFromReverseFrame(t.Context(), req, "file", p, hubReverseResponse{Type: hubReverseFrameResponseStart, Status: 200})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		send := func() {
			c.dispatchResponse(hubReverseResponse{Type: hubReverseFrameResponseBody, ID: "file", Body: []byte("a")})
			synctest.Wait()
		}
		// Upstream idle time does not count. Draining one frame resets the limit.
		time.Sleep(2 * reverseDrainTimeout)
		send()
		time.Sleep(reverseDrainTimeout - time.Second)
		if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(2 * reverseDrainTimeout)
		send()
		time.Sleep(reverseDrainTimeout - time.Second)
		select {
		case <-released:
			t.Fatal("premature timeout")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-released:
		default:
			t.Fatal("abandoned reader held slot")
		}
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, errHubReverseSlowConsumer) {
			t.Fatalf("idle body: %v", err)
		}
	})
}

// No Content-Length: closing normally after a body error would make the
// truncated chunked response look like a complete download to the browser.
func TestHubReverseBrokenDownloadIsNotCleanEOF(t *testing.T) {
	_, ts, node, peer, _ := containmentHub(t)
	go func() {
		var req hubReverseRequest
		if peer.ReadJSON(&req) != nil {
			return
		}
		for _, resp := range []hubReverseResponse{
			{Type: hubReverseFrameResponseStart, Status: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}},
			{Type: hubReverseFrameResponseBody, Body: []byte("partial")},
			{Type: hubReverseFrameResponseEnd, Error: "source stopped"},
		} {
			resp.ID = req.ID
			if peer.WriteJSON(resp) != nil {
				return
			}
		}
	}()
	client := ts.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Get(ts.URL + "/node/" + node.ID + "/file")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if string(got) != "partial" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("download = %q, %v; want an interrupted transfer", got, err)
	}
}
