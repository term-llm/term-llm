package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// droppedStreamProvider loses its first stream after some text, then answers.
type droppedStreamProvider struct {
	calls int
	fatal bool
}

func (p *droppedStreamProvider) Name() string                    { return "dropped" }
func (p *droppedStreamProvider) Credential() string              { return "mock" }
func (p *droppedStreamProvider) Capabilities() core.Capabilities { return core.Capabilities{} }

func (p *droppedStreamProvider) Stream(ctx context.Context, _ core.Request) (core.Stream, error) {
	p.calls++
	first := p.calls == 1
	return corestream.New(ctx, func(_ context.Context, send corestream.Sender) error {
		if !first {
			return send.Send(core.Event{Type: core.EventTextDelta, Text: "final answer"})
		}
		if err := send.Send(core.Event{Type: core.EventTextDelta, Text: "withdrawn text"}); err != nil {
			return err
		}
		if p.fatal {
			return errors.New("fixture failure")
		}
		if err := send.Send(core.Event{Type: core.EventTextDelta, Text: "![half"}); err != nil {
			return err
		}
		return &corestream.StreamIncompleteError{Transport: "test stream", Terminal: "done", Err: io.ErrUnexpectedEOF}
	}), nil
}

func TestLoopIterationKeepsWithdrawnAttemptOutOfSummary(t *testing.T) {
	var stdout, stderr bytes.Buffer
	eng := engine.NewEngine(&droppedStreamProvider{}, engine.NewToolRegistry())
	summary, err := runLoopIteration(t.Context(), eng, core.Request{Messages: []core.Message{core.UserText("work")}}, &stdout, &stderr)
	must.NoErr(t, err)
	// Text streams live, so the withdrawn attempt stays visible on its own line.
	if stdout.String() != "withdrawn text\nfinal answer" {
		t.Errorf("stdout = %q, want the attempts on separate lines", stdout.String())
	}
	// The summary goes into the next iteration's prompt.
	if summary != "Output: final answer" {
		t.Errorf("summary = %q, want only the final attempt", summary)
	}
	if !strings.Contains(stderr.String(), "Retrying") {
		t.Errorf("stderr = %q, want the retry notice", stderr.String())
	}
}

func TestLoopIterationShowsPartialTextOfFailedIteration(t *testing.T) {
	var stdout bytes.Buffer
	eng := engine.NewEngine(&droppedStreamProvider{fatal: true}, engine.NewToolRegistry())
	_, err := runLoopIteration(t.Context(), eng, core.Request{Messages: []core.Message{core.UserText("work")}}, &stdout, io.Discard)
	if err == nil || stdout.String() != "withdrawn text" {
		t.Fatalf("stdout = %q, err = %v", stdout.String(), err)
	}
}
