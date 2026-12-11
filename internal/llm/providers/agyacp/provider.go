package agyacp

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/mcphttp"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

type byteBudget struct{ atomic.Int64 }

func (b *byteBudget) LoadAsInt() int { return int(b.Load()) }

// Provider leaves inference, tool selection, compaction and native history to agy.
// One active turn owns each instance; ephemeral requests use a different instance.
type Provider struct {
	ephemeral       bool
	noTools         bool
	requireFork     bool
	temporary       bool
	forkParentDir   string
	forkParentState providerState
	legacyHintShown bool
	turnMu          sync.Mutex
	mu              sync.Mutex
	model           string
	route           LaunchRoute
	env             map[string]string
	root            string
	state           providerState
	skipManifest    bool
	profileUnlock   func() error
	profileDir      string
	process         *process
	bridge          *mcphttp.Server
	bridgeDir       string
	fingerprint     string
	active          *turn
	closing         int                // guarded by mu
	closeGen        uint64             // guarded by mu
	cancelTurn      context.CancelFunc // guarded by mu
	flush           atomic.Bool
	forkCap         atomic.Int32 // 0=unknown, 1=supported, -1=unsupported
	outputBudget    byteBudget
	// Command and timers are injectable in package tests, never via config/argv.
	command   func(string, ...string) *exec.Cmd
	auxiliary func(context.Context, string, ...string) *exec.Cmd
	timers    clock
}

// LaunchRoute prepares each command for an explicitly bound account. A route
// owns the entire child environment; personal settings are never merged into it.
type LaunchRoute interface {
	Root() string
	Prepare(ctx context.Context, args []string) (binary string, argv, env []string, err error)
	Redact(text string) string
}

func New(model string, env map[string]string) (*Provider, error) {
	return NewWithRoute(model, env, nil)
}

// NewWithRoute uses the supplied launch boundary for every agy command,
// including disposable helpers. A nil route selects the personal profile.
func NewWithRoute(model string, env map[string]string, route LaunchRoute) (*Provider, error) {
	if err := ValidateEnvironment(env); err != nil {
		return nil, err
	}
	if strings.ContainsAny(model, "\r\n") {
		return nil, fmt.Errorf("agy-bin model contains a newline")
	}
	if slices.Contains(effortLevels, strings.ToLower(strings.TrimSpace(model))) {
		return nil, fmt.Errorf("agy-bin model %q is an effort level, not a model", model)
	}
	var root string
	if route != nil {
		root = route.Root()
	} else {
		if _, err := inferenceEnv(env); err != nil {
			return nil, err
		}
		var err error
		root, err = Root()
		if err != nil {
			return nil, err
		}
	}
	copyEnv := make(map[string]string, len(env))
	for k, v := range env {
		copyEnv[k] = v
	}
	p := &Provider{model: model, env: copyEnv, root: root, route: route, command: exec.Command, auxiliary: exec.CommandContext, timers: realClock{}}
	p.outputBudget.Store(resultBudget)
	return p, nil
}
func (p *Provider) Name() string {
	profile := "safe"
	if p.route != nil {
		profile = "credential proxy"
	}
	if p.model != "" {
		profile += ", " + p.model
	}
	return "agy CLI ACP (" + profile + ")"
}
func (p *Provider) Credential() string { return "agy-bin" }
func (p *Provider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true, ManagesOwnContext: true, InlineToolLoop: true, OrderedInlineToolEvents: true}
}

// SetToolExecutor preserves the engine bridge interface. Execution intentionally
// uses Event.ToolResponse, so the engine owns approvals, snapshots and lifetimes;
// calling the raw callback here would bypass that supervision.
func (p *Provider) SetToolExecutor(func(context.Context, string, json.RawMessage) (core.ToolOutput, error)) {
}
func (p *Provider) SupportsInlineFlush() bool           { return true }
func (p *Provider) SupportsImmediateInterruption() bool { return true }
func (p *Provider) RequestInlineFlush() {
	p.flush.Store(true)
	p.tryImmediateInterrupt()
}
func (p *Provider) ClearInlineFlush() { p.flush.Store(false) }

func (p *Provider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if err := ValidateEnvironment(p.env); err != nil {
		return nil, err
	}
	if req.Ephemeral {
		other, err := NewWithRoute(p.model, p.env, p.route)
		if err != nil {
			return nil, err
		}
		other.command = p.command
		other.auxiliary = p.auxiliary
		other.timers = p.timers
		req.Tools = nil
		req.SessionID = ""
		other.skipManifest = true
		other.ephemeral = true
		return stream.New(ctx, func(ctx context.Context, send stream.Sender) error {
			defer other.removeEphemeral()
			defer other.Close()
			return other.run(ctx, req, send, 0)
		}), nil
	}
	p.mu.Lock()
	gen := p.closeGen
	p.mu.Unlock()
	return stream.New(ctx, func(ctx context.Context, send stream.Sender) error { return p.run(ctx, req, send, gen) }), nil
}

func (p *Provider) run(ctx context.Context, req core.Request, send stream.Sender, gen uint64) error {
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	ctx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	p.mu.Lock()
	if p.closing > 0 || p.closeGen != gen {
		p.mu.Unlock()
		return context.Canceled
	}
	p.cancelTurn = cancelTurn
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.cancelTurn = nil; p.mu.Unlock() }()
	send = send.WithContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := prepareRoot(p.root); err != nil {
		return err
	}
	if !req.Ephemeral && !p.noTools {
		p.gcOwnerless(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.prepareState(req); err != nil {
		return err
	}
	if p.profileDir != p.state.SessionDir {
		p.releaseProfile()
		release, err := filelock.TryLock(filepath.Join(p.state.SessionDir, "owner.lock"))
		if err != nil {
			return fmt.Errorf("agy ACP session already has an active owner: %w", err)
		}
		p.profileUnlock = release
		p.profileDir = p.state.SessionDir
	}
	toolCtx, toolCancel := context.WithCancel(ctx)
	registered := map[string]bool{}
	if !req.Ephemeral && !p.noTools {
		registered["read_spill"] = true
		for _, tool := range req.Tools {
			registered[tool.Name] = true
		}
	}
	t := &turn{registered: registered, running: map[string]bool{}, sessionDir: p.state.SessionDir, send: send, ctx: toolCtx, cancelTools: toolCancel, req: req, permissions: map[string]string{}, seen: map[string]bool{}, cancelSignal: make(chan struct{}, 1)}
	p.mu.Lock()
	p.active = t
	p.mu.Unlock()
	defer func() { toolCancel(); p.mu.Lock(); p.active = nil; p.mu.Unlock() }()
	if err := p.prepareBridge(req); err != nil {
		return err
	}
	if !req.Ephemeral && !p.noTools && p.route == nil && !p.legacyHintShown && legacyCacheExists() {
		p.legacyHintShown = true
		_ = send.Send(core.Event{Type: core.EventPhase, Text: "Safe mode leaves legacy cached login copies untouched. Optional cleanup: term-llm agy-login --purge-legacy-copies"})
	}
	appendText := systemAppend(req)
	if err := p.ensureProcess(ctx, req, appendText); err != nil {
		return p.processError(err)
	}
	proc := p.process
	defer processes.idle(proc)
	p.mu.Lock()
	t.proc = proc
	p.mu.Unlock()
	model := req.Model
	if model == "" {
		model = p.model
	}
	if err := p.configure(ctx, proc, model, req.ReasoningEffort); err != nil {
		return p.processError(err)
	}
	blocks, err := p.promptBlocks(req)
	if err != nil {
		return err
	}
	p.mu.Lock()
	wasInFlight, previousPending := p.state.InFlight, p.state.PendingTranscriptID
	p.state.InFlight = true
	p.state.PendingTranscriptID = transcriptID(stableMessages(req))
	p.mu.Unlock()
	if err := p.saveManifest(req.SessionID); err != nil {
		p.mu.Lock()
		p.state.InFlight, p.state.PendingTranscriptID = wasInFlight, previousPending
		p.mu.Unlock()
		return err
	}
	response, err := p.prompt(ctx, proc, t, blocks)
	if err != nil {
		if authenticationRequired(err) {
			if saveErr := p.clearInFlight(req.SessionID); saveErr != nil {
				return fmt.Errorf("persist rejected prompt: %w", saveErr)
			}
		}
		return p.processError(err)
	}
	if response.StopReason == "" {
		return fmt.Errorf("agy ACP prompt response has no stop reason")
	}
	return p.finalizePromptTurn(req, t, response.StopReason, response.Usage, send)
}

func (p *Provider) finalizePromptTurn(req core.Request, t *turn, stopReason string, usage json.RawMessage, send stream.Sender) error {
	p.mu.Lock()
	agentText := t.text.String()
	hadTools := t.hadToolCalls
	toolViolation := t.toolViolation
	p.mu.Unlock()
	if toolViolation {
		return fmt.Errorf("agy ACP tool-free session attempted native tool execution")
	}
	noticeErr := agentTextError(agentText, hadTools)
	p.finishState(req, t, stopReason)
	if noticeErr != nil {
		p.mu.Lock()
		p.state.RetryableNotice = true
		p.mu.Unlock()
	}
	if err := p.saveManifest(req.SessionID); err != nil {
		return err
	}
	if noticeErr != nil {
		return noticeErr
	}
	emitUsage(send, usage)
	return send.Send(core.Event{Type: core.EventDone, TerminationReason: stopReason, HasFinalAnswer: stopReason == "end_turn"})
}

// Close is called by engine/runtime eviction, provider replacement and shutdown.
func (p *Provider) Close() error {
	p.mu.Lock()
	p.closing++
	p.closeGen++
	if p.cancelTurn != nil {
		p.cancelTurn()
	}
	if p.active != nil && p.active.cancelTools != nil {
		p.active.cancelTools()
	}
	p.mu.Unlock()
	p.turnMu.Lock()
	var tempDir, tempID string
	func() {
		defer p.turnMu.Unlock()
		defer func() {
			p.mu.Lock()
			p.closing--
			// Also invalidate admissions captured while Close was in progress.
			p.closeGen++
			p.mu.Unlock()
		}()
		p.stopProcess()
		p.releaseProfile()
		if p.bridge != nil {
			ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
			defer cancel()
			_ = p.bridge.Stop(ctx)
			p.bridge = nil
		}
		if p.temporary {
			p.mu.Lock()
			tempDir, tempID = p.state.SessionDir, p.state.SessionID
			if tempDir != "" {
				p.state = providerState{}
			}
			p.mu.Unlock()
		}
	}()
	if tempDir != "" {
		p.removeTemporarySession(tempDir, tempID)
	}
	return nil
}

func (p *Provider) removeEphemeral() {
	p.mu.Lock()
	dir, id := p.state.SessionDir, p.state.SessionID
	p.state.SessionDir, p.state.SessionID = "", ""
	p.mu.Unlock()
	p.removeTemporarySession(dir, id)
}

func (p *Provider) removeTemporarySession(dir, id string) {
	if dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := p.removeSessionDirWithPolicy(ctx, dir, id, true); err != nil {
		runtimeoutput.Warn("could not remove ephemeral agy profile", "error", err)
	}
}

// CleanupMCP implements the runtime lifecycle hook used by CLI providers.
func (p *Provider) CleanupMCP() { _ = p.Close() }

// ResetConversation prevents implicit manifest restoration after an explicit
// host reset, transcript replacement or a switch from foreign provider state.
func (p *Provider) ResetConversation() {
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	p.stopProcess()
	p.releaseProfile()
	p.mu.Lock()
	p.state = providerState{}
	p.skipManifest = true
	p.mu.Unlock()
	p.flush.Store(false)
}

func (p *Provider) releaseProfile() {
	if p.profileUnlock != nil {
		_ = p.profileUnlock()
		p.profileUnlock = nil
		p.profileDir = ""
	}
}
