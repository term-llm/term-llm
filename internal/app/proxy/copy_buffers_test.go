package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/copybuf"
)

func assertClearedCopyBuffer(t *testing.T, b []byte) {
	t.Helper()
	if len(b) != copybuf.Size || cap(b) != copybuf.Size {
		t.Fatalf("copy buffer shape = %d/%d, want %d/%d", len(b), cap(b), copybuf.Size, copybuf.Size)
	}
	for i, value := range b {
		if value != 0 {
			t.Fatalf("proxied data retained at buffer offset %d", i)
		}
	}
}

func TestCopyBufferPoolsAreServiceLocalAndConcurrencyBounded(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin")
	if err := os.WriteFile(admin, bytes.Repeat([]byte("a"), 64), 0600); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 2} {
		s, err := Open(Options{Auth: "token", StateDir: filepath.Join(t.TempDir(), "state"), AdminTokenFile: admin, MaxConcurrent: limit})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if s.copyBuffers.Capacity() != s.opts.MaxConcurrent || s.copyBuffers.Retained() != 0 {
			t.Fatal("service did not create a lazy, concurrency-bounded pool")
		}
		b := s.copyBuffers.Get()
		s.copyBuffers.Put(b)
		other := copybuf.New(1)
		if fresh := other.Get(); &fresh[0] == &b[0] {
			t.Fatal("independent pools shared a response buffer")
		}
	}
}

func TestForwardReturnsClearedCopyBuffer(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "partial"}[partial], func(t *testing.T) {
			payload := bytes.Repeat([]byte("opaque private response"), 4000)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if partial {
					w.Header().Set("Content-Length", "100")
					w.Write([]byte("private partial"))
					return
				}
				w.Write(payload)
			}))
			defer up.Close()
			s := testService(t)
			configure(t, s, Config{Routes: []Route{route("r", "/r/", up.URL, "X-Local", "key")}}, map[string]material{"key": boundMaterial(t, up.URL, "fixture")})
			token := caller(t, s, "r")
			r := httptest.NewRequest("GET", "/r/opaque", nil).WithContext(context.WithValue(context.Background(), http.ServerContextKey, &http.Server{}))
			r.Header.Set("X-Local", "Local "+token)
			out := httptest.NewRecorder()
			func() {
				defer func() {
					p := recover()
					if (partial && p != http.ErrAbortHandler) || (!partial && p != nil) {
						t.Errorf("unexpected response-copy panic: %v", p)
					}
				}()
				s.ServeHTTP(out, r)
			}()
			if !partial && !bytes.Equal(out.Body.Bytes(), payload) {
				t.Fatal("buffer reuse altered opaque response bytes")
			}
			if s.copyBuffers.Retained() != 1 {
				t.Fatal("response copy did not return its buffer")
			}
			assertClearedCopyBuffer(t, s.copyBuffers.Get())
		})
	}
}
