package hubhost

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

// Negotiated on the WebSocket, not inferred from an HTTP header or version.
// Older connectors treat every non-cancel message as a new request. Never send
// them an acknowledgement. Event streams keep their own smaller queue/cutoff.
const (
	reverseFlowProtocol = "term-llm.response-window.v1"
	reverseFrameAck     = "response_ack"
	// A credit is one body frame, including a short read. Even at the maximum
	// 32 KiB per frame this leaves room in both pending limits for start/end.
	reverseWindow       = 128
	reverseAckBatch     = reverseWindow / 4
	reverseDrainTimeout = 2 * time.Minute
)

// Only this request's sender can wait for credit, before taking the shared
// socket writer. The connector's sole reader publishes cumulative progress;
// duplicate or stale acknowledgements cannot create more credit.
type reverseSender struct {
	cancel         context.CancelFunc
	sent, consumed atomic.Uint64
	wake           chan struct{}
}

func (s *reverseSender) acknowledge(n uint64) {
	if s.wake == nil || n <= s.consumed.Load() || n > s.sent.Load() {
		return
	}
	s.consumed.Store(n)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *reverseSender) reserve(ctx context.Context) error {
	for s.sent.Load()-s.consumed.Load() >= reverseWindow {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wake:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.sent.Add(1)
	return nil
}

// writeBody returns credit only after the pipe reader has taken the whole
// frame. Bound an abandoned reader, not the duration of a download or a wait
// for the next upstream frame. Each pending has exactly one copying goroutine.
func (c *hubReverseConnection) writeBody(id string, p *hubReversePending, pw *io.PipeWriter, body []byte) error {
	if !p.flow {
		_, err := pw.Write(body)
		return err
	}
	if p.stall == nil {
		p.stall = time.AfterFunc(reverseDrainTimeout, func() { c.abortPending(id, p, errHubReverseSlowConsumer, true) })
	} else {
		p.stall.Reset(reverseDrainTimeout)
	}
	_, err := pw.Write(body)
	if !p.stall.Stop() {
		// Let the timeout transfer the slot to its cancel before the copier exits.
		<-p.done
		return errHubReverseSlowConsumer
	}
	if err != nil {
		return err
	}
	p.delivered++
	if p.delivered%reverseAckBatch == 0 {
		p.ack.Store(p.delivered)
		select {
		case c.ackReady <- struct{}{}:
		default:
		}
	}
	return nil
}

// An upload can occupy the Hub writer for many seconds. Don't block a body
// copier behind it or allocate a queue of obsolete credits. At most one
// cumulative update per live request is waiting; never hold pendingMu on I/O.
// No final ACK is needed: the sender never waits to send response_end. Once
// that arrives (or a cancel replaces it), any remaining credit is obsolete.
func (c *hubReverseConnection) ackLoop() {
	var batch []hubReverseRequest
	for {
		select {
		case <-c.closed:
			return
		case <-c.ackReady:
		}
		batch = batch[:0]
		c.pendingMu.Lock()
		for id, p := range c.pending {
			if n := p.ack.Swap(0); n != 0 {
				batch = append(batch, hubReverseRequest{ID: id, Type: reverseFrameAck, Consumed: n})
			}
		}
		c.pendingMu.Unlock()
		for _, ack := range batch {
			if err := c.writeFrame(context.Background(), ack); err != nil {
				c.closeWithError(err)
				return
			}
		}
	}
}
