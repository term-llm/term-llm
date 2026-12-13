//go:build unix

package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/mediafixture"
	"golang.org/x/sys/unix"
)

func TestInspectMediaCancelsRunningDecoder(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not installed")
	}
	bin := t.TempDir()
	fifo := filepath.Join(bin, "started")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	ready, err := os.OpenFile(fifo, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	// Keep a writer open so the asynchronous read waits for a message instead
	// of seeing EOF before the synthetic decoder has started.
	writer, err := os.OpenFile(fifo, os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	// The non-blocking open only avoids waiting for a writer. Reads must block:
	// Darwin does not poll FIFOs, so a non-blocking read returns EAGAIN.
	if err := unix.SetNonblock(int(ready.Fd()), false); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf . > %q\nexec %q 60\n", fifo, sleep)
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	writeInspectMediaFile(t, filepath.Join(bin, "sound.wav"), mediafixture.WAV())
	tool := newFixtureInspectTool(bin)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		out core.ToolOutput
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := tool.Execute(ctx, json.RawMessage(`{"path":"sound.wav"}`))
		done <- result{out, err}
	}()
	started := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(ready, make([]byte, 1))
		started <- err
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case r := <-done:
		t.Fatalf("decoder did not start: %s, %v", r.out.Content, r.err)
	case <-timer.C:
		t.Fatal("timed out waiting for the decoder to start")
	}
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.err, context.Canceled) || len(r.out.ContentParts) != 0 {
			t.Fatalf("cancelled decoder = %+v, %v", r.out, r.err)
		}
	case <-timer.C:
		t.Fatal("decoder did not stop on cancellation")
	}
}
