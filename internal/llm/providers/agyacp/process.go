package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/procutil"
	"github.com/term-llm/term-llm/internal/secrettext"
)

const stopTimeout = 5 * time.Second
const idleTimeout = 10 * time.Minute
const processLimit = 4

type timer interface{ Stop() bool }
type clock interface {
	After(time.Duration) <-chan time.Time
	AfterFunc(time.Duration, func()) timer
	Now() time.Time
}
type realClock struct{}

func (realClock) After(d time.Duration) <-chan time.Time    { return time.After(d) }
func (realClock) AfterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }
func (realClock) Now() time.Time                            { return time.Now() }

type process struct {
	client     *acp.Client
	conn       *acp.Connection
	stdin      io.WriteCloser
	owned      *procutil.Command
	done       chan struct{}
	once       sync.Once
	cleanup    sync.Once
	nativeMu   sync.Mutex
	exited     bool
	ephemeral  bool
	releaseAux func()
	options    map[string]configOption
	clock      clock
	caps       acp.AgentCapabilities
	unlock     func() error
	version    string
	// Fields below are guarded by processes.mu, not the provider turn lock.
	busy           bool
	touched        time.Time
	idleTimer      timer
	idleGeneration uint64
}

func (proc *process) stop() {
	if proc == nil {
		return
	}
	proc.once.Do(func() {
		_ = proc.stdin.Close()
		select {
		case <-proc.done:
		case <-proc.clock.After(stopTimeout):
			_ = proc.owned.Close()
			<-proc.done
		}
		_ = proc.owned.Close()
		proc.releaseResources()
	})
}
func (proc *process) releaseResources() {
	proc.cleanup.Do(func() {
		proc.nativeMu.Lock()
		proc.exited = true
		if proc.unlock != nil {
			_ = proc.unlock()
			proc.unlock = nil
		}
		proc.nativeMu.Unlock()
		processes.remove(proc)
		if proc.releaseAux != nil {
			proc.releaseAux()
		}
	})
}
func (proc *process) releaseNative() {
	proc.nativeMu.Lock()
	defer proc.nativeMu.Unlock()
	if proc.unlock != nil {
		_ = proc.unlock()
		proc.unlock = nil
	}
}

var ephemeralSlots = make(chan struct{}, 1)

func (p *Provider) stopProcess() {
	old := p.process
	p.process = nil
	if old != nil {
		old.stop()
	}
}

type processPool struct {
	mu       sync.Mutex
	entries  map[*process]bool
	starting int
}

var processes = processPool{entries: map[*process]bool{}}

func (pool *processPool) reserve() error {
	pool.mu.Lock()
	count := pool.starting
	for proc := range pool.entries {
		if !proc.ephemeral {
			count++
		}
	}
	if count < processLimit {
		pool.starting++
		pool.mu.Unlock()
		return nil
	}
	var oldest *process
	for proc := range pool.entries {
		if !proc.ephemeral && !proc.busy && (oldest == nil || proc.touched.Before(oldest.touched)) {
			oldest = proc
		}
	}
	if oldest == nil {
		pool.mu.Unlock()
		return fmt.Errorf("agy-bin safe-mode process cap (%d) reached; all processes are active", processLimit)
	}
	// Remove admission before stopping outside the lock; reserve this slot now.
	delete(pool.entries, oldest)
	pool.starting++
	pool.mu.Unlock()
	oldest.stop()
	return nil
}
func (pool *processPool) register(proc *process) {
	pool.mu.Lock()
	if !proc.ephemeral {
		pool.starting--
	}
	pool.entries[proc] = true
	proc.busy = true
	pool.mu.Unlock()
}
func (pool *processPool) unreserve() { pool.mu.Lock(); pool.starting--; pool.mu.Unlock() }
func (pool *processPool) remove(proc *process) {
	pool.mu.Lock()
	delete(pool.entries, proc)
	proc.idleGeneration++
	if proc.idleTimer != nil {
		proc.idleTimer.Stop()
	}
	pool.mu.Unlock()
}
func (pool *processPool) activate(proc *process) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if !pool.entries[proc] {
		return false
	}
	select {
	case <-proc.done:
		return false
	default:
	}
	if proc.idleTimer != nil {
		proc.idleTimer.Stop()
	}
	proc.busy = true
	proc.idleGeneration++
	return true
}
func (pool *processPool) idle(proc *process) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if !pool.entries[proc] {
		return
	}
	proc.busy = false
	proc.touched = proc.clock.Now()
	proc.idleGeneration++
	generation := proc.idleGeneration
	proc.idleTimer = proc.clock.AfterFunc(idleTimeout, func() {
		pool.mu.Lock()
		kill := pool.entries[proc] && !proc.busy && proc.idleGeneration == generation
		if kill {
			delete(pool.entries, proc)
		}
		pool.mu.Unlock()
		if kill {
			proc.stop()
		}
	})
}

func (p *Provider) startProcess(ctx context.Context) (_ *process, retErr error) {
	if err := validateNeutral(filepath.Join(p.root, "neutral")); err != nil {
		return nil, err
	}
	if p.ephemeral {
		select {
		case ephemeralSlots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if err := processes.reserve(); err != nil {
		return nil, err
	}
	reserved := true
	defer func() {
		if reserved {
			if p.ephemeral {
				<-ephemeralSlots
			} else {
				processes.unreserve()
			}
		}
	}()
	// Fixed allowlist. These paths configure agy through its public interfaces;
	// no user workspace, endpoint override or permission-bypass flag is accepted.
	binary, args, env, err := p.launch(ctx, []string{"acp", "--agent", "term-llm", "--gemini-dir", p.state.SessionDir, "--app-data-dir", "../../home/.gemini/antigravity-cli"})
	if err != nil {
		return nil, err
	}
	cmd := p.command(binary, args...)
	cmd.Dir = filepath.Join(p.root, "neutral")
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard // Never include personal prompts/tokens from CLI diagnostics.
	owned, err := procutil.PrepareCommand(cmd)
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := owned.Start(); err != nil {
		_ = owned.Close()
		_ = stdin.Close()
		return nil, fmt.Errorf("start agy ACP: %w", err)
	}
	proc := &process{stdin: stdin, owned: owned, done: make(chan struct{}), clock: p.timers, ephemeral: p.ephemeral}
	if p.ephemeral {
		proc.releaseAux = func() { <-ephemeralSlots }
	}
	proc.conn = acp.NewConnection(stdout, stdin, &handler{provider: p, process: proc}, acp.Options{})
	proc.client = acp.NewClient(proc.conn)
	processes.register(proc)
	reserved = false
	go func() { _ = owned.Wait(); proc.releaseResources(); close(proc.done) }()
	defer func() {
		if retErr != nil {
			proc.stop()
		}
	}()
	if p.state.SessionID != "" {
		if err := p.lockNative(proc, p.state.SessionID); err != nil {
			return nil, err
		}
	}
	handshake, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	watchdog := context.AfterFunc(handshake, func() { _ = stdin.Close(); _ = owned.Close() })
	defer watchdog()
	initialized, err := proc.client.Initialize(handshake, acp.InitializeRequest{ProtocolVersion: 1, ClientInfo: &acp.Implementation{Name: "term-llm", Version: buildinfo.Version}})
	if err != nil {
		if handshake.Err() != nil {
			return nil, handshake.Err()
		}
		return nil, fmt.Errorf("initialize agy ACP: %w", err)
	}
	if err := checkCapabilities(initialized); err != nil {
		return nil, err
	}
	proc.caps = initialized.AgentCapabilities
	if initialized.AgentInfo != nil {
		proc.version = initialized.AgentInfo.Version
	}
	return proc, nil
}

func checkCapabilities(response acp.InitializeResponse) error {
	caps := response.AgentCapabilities
	var meta struct {
		Antigravity struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	}
	_ = json.Unmarshal(caps.Meta, &meta)
	if response.ProtocolVersion != 1 || !caps.LoadSession || !caps.SessionCapabilities.SupportsResume() || !caps.PromptCapabilities.Image || !meta.Antigravity.SystemPrompt.Append {
		return fmt.Errorf("agy-bin safe mode requires ACP v1 loadSession, resume, image and antigravity.systemPrompt.append support; update agy (tested with 1.5.25)")
	}
	return nil
}

func authenticationRequired(err error) bool {
	var rpc *acp.RPCError
	return errors.As(err, &rpc) && rpc.Code == -32000 && strings.Contains(strings.ToLower(rpc.Message), "authentication required")
}

func (p *Provider) processError(err error) error {
	if err == nil {
		return nil
	}
	if authenticationRequired(err) {
		if p.route != nil {
			const msg = "agy-bin: authentication required; ask the proxy operator to enroll or renew the shared login"
			if errors.Is(err, core.ErrHelperForkUnavailable) {
				return fmt.Errorf("%w: %s", core.ErrHelperForkUnavailable, msg)
			}
			return errors.New(msg)
		}
		return fmt.Errorf("agy-bin safe mode: authentication required; run `term-llm agy-login`: %w", err)
	}
	return p.redactError(err)
}

// redactError removes proxy credentials from any bound diagnostic—RPC or
// non-RPC—while preserving core.ErrHelperForkUnavailable for fork fallbacks.
func (p *Provider) redactError(err error) error {
	if err == nil || p.route == nil {
		return err
	}
	orig := err.Error()
	redacted := secrettext.Redact(p.route.Redact(orig))
	if redacted == orig {
		return err
	}
	if errors.Is(err, core.ErrHelperForkUnavailable) {
		detail := strings.TrimPrefix(redacted, core.ErrHelperForkUnavailable.Error()+": ")
		return fmt.Errorf("%w: %s", core.ErrHelperForkUnavailable, detail)
	}
	return errors.New(redacted)
}

func (p *Provider) lockNative(proc *process, id string) error {
	proc.nativeMu.Lock()
	defer proc.nativeMu.Unlock()
	if proc.exited {
		return fmt.Errorf("agy ACP process exited before native session acquisition")
	}
	if proc.unlock != nil {
		return nil
	}
	dir := filepath.Join(p.root, "locks")
	if err := privateDir(dir); err != nil {
		return err
	}
	unlock, err := filelock.TryLock(filepath.Join(dir, id+".lock"))
	if err != nil {
		return fmt.Errorf("agy native session already has an owner: %w", err)
	}
	proc.unlock = unlock
	return nil
}
