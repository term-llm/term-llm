package copybuf

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestRelaySpoolRetainsBytesAndRemovesTemporaryFile(t *testing.T) {
	for _, size := range []int{10, 128 << 10} {
		dir := t.TempDir()
		want := bytes.Repeat([]byte("a"), size)
		body, err := Spool(dir, bytes.NewReader(want))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = body.Close() })
		got, err := io.ReadAll(body)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("spool changed the body: size %d, error %v", len(got), err)
		}
		_ = body.Close()
		assertNoSpoolFiles(t, dir)
	}
}

func TestRelaySpoolRemovesTemporaryFileOnOverLimit(t *testing.T) {
	dir := t.TempDir()
	src := io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 128<<10)))
	body, err := Spool(dir, http.MaxBytesReader(httptest.NewRecorder(), src, 96<<10))
	var tooLarge *http.MaxBytesError
	if body != nil || !errors.As(err, &tooLarge) {
		t.Fatalf("spool did not reject oversized body: %v", err)
	}
	assertNoSpoolFiles(t, dir)
}

func assertNoSpoolFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("spool cleanup: entries=%v err=%v", entries, err)
	}
}
