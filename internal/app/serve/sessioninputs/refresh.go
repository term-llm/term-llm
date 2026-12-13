// Package sessioninputs coordinates durable runtime input selection and lazy agent edit refresh.
package sessioninputs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

// Immutable selections contain no runtime, provider, manager, or store references.
type SessionInputSelection struct{ BasePrompt, Prompt, Tools string }
type SessionInputBinding struct{ Agent, Dir string }
type sessionInputEntry struct {
	binding         SessionInputBinding
	agentGeneration uint64
	done            chan struct{}
	selection       *SessionInputSelection
	previous        *sessionInputEntry // last published entry while staging a replacement
}
type SessionInputCoordinator struct {
	mu               sync.Mutex
	agentGenerations map[string]uint64
	entries          map[string]*sessionInputEntry
	pairs            map[SessionInputSelection]*SessionInputSelection
	strings          map[string]string
}

func NewSessionInputCoordinator() *SessionInputCoordinator {
	return &SessionInputCoordinator{agentGenerations: make(map[string]uint64), entries: make(map[string]*sessionInputEntry), pairs: make(map[SessionInputSelection]*SessionInputSelection), strings: make(map[string]string)}
}

var ErrBusy = errors.New("session is busy processing another request")

type SessionInputTicket struct {
	coordinator *SessionInputCoordinator
	key         string
	entry       *sessionInputEntry
	owner       bool
}

func sessionInputKey(store session.Store, id string) (string, error) {
	ns, err := session.SessionInputStoreIdentity(store)
	return ns + "\x00" + id, err
}

// acquire must run before acquiring runtime/session-operation locks. Failed
// owners wake waiters to retry election rather than caching failures.
func (c *SessionInputCoordinator) Acquire(ctx context.Context, store session.Store, id string, binding SessionInputBinding) (*SessionInputTicket, error) {
	key, err := sessionInputKey(store, id)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		e := c.entries[key]
		if e != nil && e.binding != binding {
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: session input binding changed; explicitly rebind the session before resuming", ErrBusy)
		}
		generation := c.agentGenerations[binding.Agent]
		// An edit leaves an elected owner in place. Publish its captured
		// generation, then let the next owning turn select the newer one.
		if e == nil || (e.selection != nil && e.agentGeneration != generation) {
			return c.electLocked(key, binding, e), nil
		}
		if e.selection != nil {
			c.mu.Unlock()
			return &SessionInputTicket{coordinator: c, key: key, entry: e}, nil
		}
		done := e.done
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
func (t *SessionInputTicket) Current() bool {
	c := t.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	return t.currentLocked()
}
func (t *SessionInputTicket) currentLocked() bool {
	c := t.coordinator
	return c.entries[t.key] == t.entry
}

// AgentEdited is conservative for a cold session: without a prior selection
// this process cannot know whether its durable continuation predates an edit.
func (t *SessionInputTicket) AgentEdited() bool {
	previous := t.entry.previous
	return t.owner && t.entry.agentGeneration != 0 &&
		(previous == nil || previous.binding != t.entry.binding || previous.agentGeneration != t.entry.agentGeneration)
}

// Previous returns the input selection to which an already-active runtime is
// bound. The owner may use it for admission without publishing new inputs.
func (t *SessionInputTicket) Previous() *SessionInputSelection {
	if prior := t.entry.previous; prior != nil && prior.binding == t.entry.binding {
		return prior.selection
	}
	return nil
}

func (t *SessionInputTicket) Selected() *SessionInputSelection { return t.entry.selection }
func (t *SessionInputTicket) Finish(pair SessionInputSelection) *SessionInputSelection {
	c := t.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.currentLocked() {
		return nil
	}
	if !t.owner {
		return t.entry.selection
	}
	intern := func(value string) string {
		if s, ok := c.strings[value]; ok {
			return s
		}
		c.strings[value] = value
		return value
	}
	pair.BasePrompt = intern(pair.BasePrompt)
	pair.Prompt = intern(pair.Prompt)
	pair.Tools = intern(pair.Tools)
	p := c.pairs[pair]
	if p == nil {
		p = &pair
		c.pairs[pair] = p
	}
	t.entry.selection = p
	t.entry.previous = nil
	t.owner = false
	close(t.entry.done)
	return p
}
func (t *SessionInputTicket) Fail() {
	if t == nil {
		return
	}
	c := t.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.owner && c.entries[t.key] == t.entry {
		delete(c.entries, t.key)
		if t.entry.previous != nil {
			c.entries[t.key] = t.entry.previous
		}
		close(t.entry.done)
	}
	t.owner = false
}
func (c *SessionInputCoordinator) Invalidate(store session.Store, id string) {
	key, err := sessionInputKey(store, id)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		delete(c.entries, key)
		if e.selection == nil {
			close(e.done)
		}
	}
}
func EqualSessionTools(a, b string) bool {
	canonical := func(s string) []string {
		names := tools.ParseToolsFlag(s)
		slices.Sort(names)
		return slices.Compact(names)
	}
	return slices.Equal(canonical(a), canonical(b))
}
func InputBinding(agent, dir string) SessionInputBinding {
	return SessionInputBinding{Agent: strings.TrimSpace(agent), Dir: dir}
}

func (c *SessionInputCoordinator) Ready(store session.Store, id string) *SessionInputSelection {
	key, err := sessionInputKey(store, id)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.readyLocked(key); e != nil {
		return e.selection
	}
	return nil
}

// A deliberate fresh-history replacement stages a new selection but keeps the
// former ready entry available for rollback until durable preparation succeeds.
func (c *SessionInputCoordinator) AcquireFresh(ctx context.Context, store session.Store, id string, binding SessionInputBinding) (*SessionInputTicket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := sessionInputKey(store, id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	previous := c.entries[key]
	if previous != nil && previous.selection == nil {
		c.mu.Unlock()
		return c.Acquire(ctx, store, id, binding)
	}
	return c.electLocked(key, binding, previous), nil
}

// electLocked publishes a pending owner and releases the coordinator mutex.
func (c *SessionInputCoordinator) electLocked(key string, binding SessionInputBinding, previous *sessionInputEntry) *SessionInputTicket {
	e := &sessionInputEntry{binding: binding, done: make(chan struct{}), agentGeneration: c.agentGenerations[binding.Agent], previous: previous}
	c.entries[key] = e
	c.mu.Unlock()
	return &SessionInputTicket{coordinator: c, key: key, entry: e, owner: true}
}

func (c *SessionInputCoordinator) readyLocked(key string) *sessionInputEntry {
	entry := c.entries[key]
	if entry != nil && entry.selection == nil {
		return entry.previous
	}
	return entry
}

// RegisterOwned is called only after explicit owning-surface
// creation/rebinding succeeds. It performs no refresh transaction or reset.
func (c *SessionInputCoordinator) RegisterOwned(store session.Store, sess *session.Session, pair SessionInputSelection) {
	if sess == nil {
		return
	}
	if _, supported := session.AsSessionInputRefresher(store); !supported {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	persisted, err := store.Get(ctx, sess.ID)
	if err != nil || persisted == nil {
		return
	}
	binding := InputBinding(sess.Agent, appruntime.EffectiveSessionDirectory(sess))
	key, err := sessionInputKey(store, sess.ID)
	if err != nil {
		return
	}
	c.mu.Lock()
	e := c.entries[key]
	if e != nil && e.selection != nil && e.binding == binding && c.agentGenerations[binding.Agent] == e.agentGeneration && e.selection.Prompt == pair.Prompt && EqualSessionTools(e.selection.Tools, pair.Tools) {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	ticket, err := c.AcquireFresh(ctx, store, sess.ID, binding)
	if err != nil {
		return
	}
	defer ticket.Fail()
	if ticket.owner {
		ticket.Finish(pair)
	}
}

// Owner reports whether this ticket owns selection preparation.
func (t *SessionInputTicket) Owner() bool { return t.owner }

// AgentChanged makes the next idle preparation resolve fresh inputs. A
// preparation already holding a ticket can still finish its own generation.
func (c *SessionInputCoordinator) AgentChanged(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agentGenerations[name]++
}

// ResolvePrepared checks the binding for compatibility runtime creation.
func (c *SessionInputCoordinator) ResolvePrepared(store session.Store, id string, binding SessionInputBinding) (*SessionInputSelection, string, error) {
	key, err := sessionInputKey(store, id)
	if err != nil {
		return nil, "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.readyLocked(key)
	if entry == nil {
		return nil, "", nil
	}
	if binding.Agent != entry.binding.Agent || (binding.Dir != "" && binding.Dir != entry.binding.Dir) {
		return nil, "", fmt.Errorf("session input binding differs from the prepared conversation")
	}
	return entry.selection, entry.binding.Dir, nil
}

// MarkCommitted disallows rolling back to an older selection after its durable
// prompt or provider continuation has changed.
func (t *SessionInputTicket) MarkCommitted() {
	c := t.coordinator
	c.mu.Lock()
	defer c.mu.Unlock()
	t.entry.previous = nil
}
