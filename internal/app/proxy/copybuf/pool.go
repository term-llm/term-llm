package copybuf

// Size is the fixed length of every pooled buffer.
const Size = 32 << 10

// Pool bounds response-copy storage to one fixed-size buffer per
// admission slot. It never grows buffers to match a request or response body.
// Buffers contain proxied data, so Put clears them even when the pool is full.
// The pool is service-local; neither operation waits for a buffer to be returned.
type Pool struct {
	buffers chan []byte
}

// New returns a pool retaining at most limit buffers.
func New(limit int) *Pool {
	return &Pool{buffers: make(chan []byte, limit)}
}

func (p *Pool) Get() []byte {
	select {
	case b := <-p.buffers:
		return b
	default:
		return make([]byte, Size)
	}
}

func (p *Pool) Put(b []byte) {
	if cap(b) != Size {
		clear(b)
		return
	}
	// Clear the whole buffer, not merely a possibly shortened visible slice.
	b = b[:Size]
	clear(b)
	select {
	case p.buffers <- b:
	default:
	}
}

// Retained reports how many cleared buffers wait for reuse.
func (p *Pool) Retained() int { return len(p.buffers) }

// Capacity reports the retention bound.
func (p *Pool) Capacity() int { return cap(p.buffers) }
