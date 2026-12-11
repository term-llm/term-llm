package agyacp

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

func TestEphemeralHasEmptyServersAndNoStateMutation(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	before, _ := p.ExportProviderState()
	req.Ephemeral = true
	req.SessionID = "ephemeral"
	req.Messages = []core.Message{user("title")}
	req.Tools = []core.ToolSpec{{Name: "echo", Schema: map[string]any{"type": "object"}}}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	after, _ := p.ExportProviderState()
	if string(before) != string(after) {
		t.Fatal("ephemeral changed primary cursor")
	}
}
func TestToolSurfaceChangeRestartsAndResumes(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	proc := p.process
	id := p.state.SessionID
	req.Messages = append(req.Messages, user("second"))
	req.Tools = []core.ToolSpec{{Name: "echo", Schema: map[string]any{"type": "object"}}}
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if proc == p.process || id != p.state.SessionID {
		t.Fatal("tool change did not restart+resume")
	}
	if !strings.Contains(logText(t), `"method":"session/resume"`) {
		t.Fatal("missing resume")
	}
}
func TestBranchForksAndInterruptedStateReplays(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	oldID := p.state.SessionID
	req.SessionID = "branch"
	req.Messages = append(req.Messages, user("branch turn"))
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if oldID == p.state.SessionID || !strings.Contains(logText(t), `"method":"session/fork"`) {
		t.Fatal("branch did not fork")
	}
	p.mu.Lock()
	p.state.InFlight = true
	p.mu.Unlock()
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	text := logText(t)
	if strings.Count(text, `"method":"session/new"`) < 2 {
		t.Fatal("interrupted state was resumed")
	}
}
func TestManifestRestoresCLIAndFencesCrash(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	state, _ := p.ExportProviderState()
	id := p.state.SessionID
	p.mu.Lock()
	p.state.InFlight = true
	p.mu.Unlock()
	if err := p.saveManifest(req.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := p.ImportProviderState(state); err != nil {
		t.Fatal(err)
	}
	if !p.state.InFlight {
		t.Fatal("older host cursor hid crash marker")
	}
	p.mu.Lock()
	p.state.InFlight = false
	p.mu.Unlock()
	if err := p.saveManifest(req.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.state = providerState{}
	p.mu.Unlock()
	req.Messages = append(req.Messages, user("second"))
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if p.state.SessionID != id {
		t.Fatal("CLI manifest not resumed")
	}
}
func TestEngineAbortCancelsOwnToolExecution(t *testing.T) {
	p := fixtureProvider(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	tool := &cancelTool{execute: func(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return core.ToolOutput{}, ctx.Err()
	}}
	registry := engine.NewToolRegistry()
	registry.Register(tool)
	e := engine.NewEngine(p, registry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := request("call tool")
	req.Tools = []core.ToolSpec{tool.Spec()}
	s, err := e.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, err := s.Recv()
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool never started")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("own tool kept running after abort")
	}
	_ = s.Close()
	<-done
}

type manualTimer struct {
	stopped bool
	fn      func()
}

func (t *manualTimer) Stop() bool { old := t.stopped; t.stopped = true; return !old }

type manualClock struct {
	now    time.Time
	timers []*manualTimer
}

func (c *manualClock) Now() time.Time { return c.now }
func (c *manualClock) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- c.now
	return ch
}
func (c *manualClock) AfterFunc(_ time.Duration, fn func()) timer {
	t := &manualTimer{fn: fn}
	c.timers = append(c.timers, t)
	return t
}

type closingWriter struct{ io.Writer }

func (closingWriter) Close() error { return nil }
func TestProcessCapLRUAndIdleTimer(t *testing.T) {
	pool := processPool{entries: map[*process]bool{}}
	clock := &manualClock{now: time.Unix(1, 0)}
	var procs []*process
	for i := 0; i < processLimit; i++ {
		done := make(chan struct{})
		close(done)
		proc := &process{stdin: closingWriter{io.Discard}, clock: clock, done: done, busy: true, touched: time.Unix(int64(i), 0)}
		pool.entries[proc] = true
		procs = append(procs, proc)
	}
	if pool.reserve() == nil {
		t.Fatal("cap allowed all-busy overflow")
	}
	procs[1].busy = false
	procs[2].busy = false
	if err := pool.reserve(); err != nil {
		t.Fatal(err)
	}
	if pool.entries[procs[1]] {
		t.Fatal("oldest idle process not killed")
	}
	pool.unreserve()
	// idle callback is driven explicitly, without sleeping or real accounts.
	pool.idle(procs[2])
	if len(clock.timers) != 1 {
		t.Fatal("missing idle timer")
	}
	clock.timers[0].fn()
	if pool.entries[procs[2]] {
		t.Fatal("idle timer did not retire process")
	}
}

type cancelTool struct {
	execute func(context.Context, json.RawMessage) (core.ToolOutput, error)
}

func (t *cancelTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "echo", Description: "cancelable tool", Schema: map[string]any{"type": "object"}}
}
func (t *cancelTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	return t.execute(ctx, args)
}
func (t *cancelTool) Preview(json.RawMessage) string { return "echo" }

func TestRetentionUsesOfficialCLIAndRefusesActiveWriter(t *testing.T) {
	p := fixtureProvider(t)
	req := request("retention")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	if err := p.deleteSession(context.Background(), req.SessionID); err == nil {
		t.Fatal("cleaned active native writer")
	}
	dir := p.state.SessionDir
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.deleteSession(context.Background(), req.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("session directory retained")
	}
	text := logText(t)
	if !strings.Contains(text, `"args":["conversations","clean","-y"`) {
		t.Fatal("did not use official retention command")
	}
}

func TestInterruptedPromptCannotBeAutomaticallyRetried(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.state.InFlight = true
	p.state.PendingTranscriptID = transcriptID(stableMessages(req))
	p.mu.Unlock()
	if _, err := drain(t, p, req, ""); err == nil || !strings.Contains(err.Error(), "refusing to retry") {
		t.Fatalf("%v", err)
	}
	req.Messages = append(req.Messages, user("continue explicitly"))
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSingleNativeOwnerRejectsWithoutChangingConfig(t *testing.T) {
	p := fixtureProvider(t)
	req := request("first")
	if _, err := drain(t, p, req, ""); err != nil {
		t.Fatal(err)
	}
	state, _ := p.ExportProviderState()
	path := filepath.Join(p.state.SessionDir, "config", "mcp_config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	q, err := New(p.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	q.command = p.command
	q.auxiliary = p.auxiliary
	t.Cleanup(func() { _ = q.Close() })
	if err := q.ImportProviderState(state); err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, user("second"))
	if _, err := drain(t, q, req, ""); err == nil {
		t.Fatal("second native writer admitted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected writer changed MCP config")
	}
}
