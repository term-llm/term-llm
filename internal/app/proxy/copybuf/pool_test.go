package copybuf

import (
	"bytes"
	"sync"
	"testing"
	"time"
)

func assertCleared(t *testing.T, b []byte) {
	t.Helper()
	if len(b) != Size || cap(b) != Size {
		t.Fatalf("copy buffer shape = %d/%d, want %d/%d", len(b), cap(b), Size, Size)
	}
	for i, value := range b {
		if value != 0 {
			t.Fatalf("proxied data retained at buffer offset %d", i)
		}
	}
}

func TestCopyBufferPoolClearsEntireBufferAndReuses(t *testing.T) {
	pool := New(1)
	b := pool.Get()
	assertCleared(t, b)
	for i := range b {
		b[i] = 0xff
	}
	pool.Put(b[:7])
	// A caller retaining its original slice must observe clearing before Put
	// returns, including bytes outside the shortened slice passed to Put.
	assertCleared(t, b)
	reused := pool.Get()
	if &reused[0] != &b[0] {
		t.Fatal("returned buffer was not reused")
	}
	assertCleared(t, reused)
}

func TestCopyBufferPoolBoundsRetentionAndNeverWaits(t *testing.T) {
	pool := New(2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5 {
			b := bytes.Repeat([]byte{0xff}, Size)
			pool.Put(b)
			for _, value := range b {
				if value != 0 {
					t.Error("full pool discarded uncleared data")
					return
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("returning a buffer to a full pool blocked")
	}
	if pool.Retained() != 2 {
		t.Fatalf("retained %d buffers, want bounded capacity 2", pool.Retained())
	}
	// A third simultaneous checkout allocates rather than waiting for reuse.
	for range 3 {
		assertCleared(t, pool.Get())
	}
}

func TestCopyBufferPoolRejectsForeignSizes(t *testing.T) {
	pool := New(2)
	for _, size := range []int{0, Size / 2, Size * 2} {
		b := bytes.Repeat([]byte{0xff}, size)
		pool.Put(b)
		if pool.Retained() != 0 {
			t.Fatalf("retained foreign buffer of size %d", size)
		}
		for _, value := range b {
			if value != 0 {
				t.Fatalf("discarded foreign buffer of size %d was not cleared", size)
			}
		}
	}
	pool.Put(nil)
}

func TestCopyBufferPoolConcurrentIsolation(t *testing.T) {
	pool := New(4)
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			for range 16 {
				b := pool.Get()
				if len(b) != Size || cap(b) != Size || bytes.Count(b, []byte{0}) != Size {
					t.Error("concurrent checkout received retained data or a nonstandard buffer")
					return
				}
				for i := range b {
					b[i] = 0xff
				}
				pool.Put(b)
			}
		})
	}
	workers.Wait()
	if pool.Retained() > 4 {
		t.Fatal("concurrent reuse exceeded the retention bound")
	}
}
