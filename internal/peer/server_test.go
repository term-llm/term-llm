package peer

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
)

type replyChannel struct {
	buffered uint64
	send     func(string) error
}

func (c *replyChannel) BufferedAmount() uint64  { return c.buffered }
func (c *replyChannel) SendText(s string) error { return c.send(s) }
func (c *replyChannel) Close() error            { return nil }

func newReplyServer(t *testing.T, dc *replyChannel) *serverConn {
	t.Helper()
	srv, err := NewServer(ServerConfig{
		Handler:     http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		SessionGate: gateOpen, Authorize: allowAll, Limits: Limits{MaxConcurrentStreams: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	c := &conn{dc: dc, limits: srv.cfg.Limits, sendGate: make(chan struct{}, 1), closed: make(chan struct{})}
	c.sendGate <- struct{}{}
	return &serverConn{srv: srv, conn: c, ctx: ctx, cancel: cancel, streams: map[string]*serverStream{}, replies: make(chan struct{}, 1)}
}

func TestServerImmediateRequestAfterResponseEnd(t *testing.T) {
	for _, tc := range []struct {
		name, busyID string
		status       int
		endError     string
	}{
		{"duplicate", "1", 0, "duplicate request id"},
		{"over limit", "other", http.StatusServiceUnavailable, ""},
		{"reuse stream", "", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc := &replyChannel{}
			sc := newReplyServer(t, dc)
			if tc.busyID != "" {
				sc.srv.sem <- struct{}{}
				sc.streams[tc.busyID] = &serverStream{}
			}
			req := &Frame{Type: TypeRequest, ID: "1", Method: "GET", Path: "/"}
			var status, ends int
			dc.send = func(s string) error {
				f, err := decodeFrame([]byte(s), DefaultMaxFrameBytes)
				if err != nil {
					t.Error(err)
					return err
				}
				switch f.Type {
				case TypeResponseStart:
					status = f.Status
				case TypeResponseEnd:
					ends++
					if status != tc.status || f.Error != tc.endError {
						t.Errorf("response %d: status=%d error=%q", ends, status, f.Error)
					}
					status = 0
					if ends == 1 {
						// The peer can see the end before SendText returns.
						sc.startRequest(req)
					}
				}
				return nil
			}
			sc.startRequest(req)
			sc.wg.Wait()
			if ends != 2 || sc.ctx.Err() != nil {
				t.Fatalf("got %d responses, channel error: %v", ends, sc.ctx.Err())
			}
		})
	}
}

func TestServerBackpressuredRejectionsStayBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sc := newReplyServer(t, &replyChannel{buffered: DefaultMaxBufferedBytes + 1})
		sc.srv.sem <- struct{}{}
		sc.streams["1"] = &serverStream{}
		dup := &Frame{Type: TypeRequest, ID: "1", Method: "GET", Path: "/"}
		sc.startRequest(dup)
		synctest.Wait() // The duplicate's response_end is parked on backpressure.
		sc.startRequest(dup)
		if sc.ctx.Err() == nil {
			t.Fatal("channel stayed open after exceeding the pending rejection limit")
		}
		sc.wg.Wait()
		if len(sc.replies) != 0 {
			t.Fatal("canceled rejection retained its slot")
		}
	})
}
