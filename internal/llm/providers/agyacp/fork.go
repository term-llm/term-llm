package agyacp

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// HelperPromptByteBudget reports agy-bin safe mode's serialized prompt byte cap
// for tool-free helper requests (such as ephemeral /side replays).
func (p *Provider) HelperPromptByteBudget() int {
	return promptBudget
}

func (p *Provider) cloneHelperProvider() *Provider {
	if p == nil {
		return nil
	}
	copyEnv := make(map[string]string, len(p.env))
	for k, v := range p.env {
		copyEnv[k] = v
	}
	clone := &Provider{
		model:        p.model,
		env:          copyEnv,
		root:         p.root,
		route:        p.route,
		skipManifest: true,
		noTools:      true,
		temporary:    true,
		command:      p.command,
		auxiliary:    p.auxiliary,
		timers:       p.timers,
	}
	clone.outputBudget.Store(p.outputBudget.Load())
	return clone
}

// IsolateHelperConversation returns a fresh tool-free provider clone with no
// inherited session state so one-shot helper calls cannot mutate the live provider.
func (p *Provider) IsolateHelperConversation() core.Provider {
	return p.cloneHelperProvider()
}

// ForkHelperConversation implements the suffix-only handover fork contract: the
// clone opens a native ACP fork of the live session and sends only the helper's
// suffix messages without applying the parent transcript offset.
func (p *Provider) ForkHelperConversation() (core.Provider, bool) {
	if p == nil || p.forkCap.Load() < 0 {
		return nil, false
	}
	p.mu.Lock()
	state := p.state
	p.mu.Unlock()
	if !validID(state.SessionID) || state.InFlight || state.MessagesSent <= 0 {
		return nil, false
	}
	if state.SessionDir != "" && !p.parentMatchesManifest(state.SessionDir, state) {
		return nil, false
	}
	clone := p.cloneHelperProvider()
	clone.requireFork = true
	clone.state = providerState{
		Format:   "acp",
		ForkFrom: state.SessionID,
	}
	if state.SessionDir != "" {
		clone.forkParentDir = state.SessionDir
		clone.forkParentState = state
	}
	return clone, true
}

// ForkConversationAtBoundary implements llm.HelperBoundaryForker: it validates
// captured agy ACP provider state against requestMessages and returns a cloned
// tool-free provider that opens a native ACP session/fork and sends only the
// messages after state.MessagesSent.
func (p *Provider) ForkConversationAtBoundary(raw []byte, requestMessages []core.Message) (core.Provider, bool) {
	if p == nil || p.forkCap.Load() < 0 || len(raw) == 0 || len(requestMessages) == 0 {
		return nil, false
	}
	var state providerState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, false
	}
	if state.Format != "acp" || !validID(state.SessionID) || state.InFlight {
		return nil, false
	}
	if state.MessagesSent <= 0 || state.MessagesSent > len(requestMessages) || state.TranscriptID == "" {
		return nil, false
	}
	if !transcriptIDMatches(requestMessages, state.MessagesSent, state.TranscriptID) {
		return nil, false
	}
	if !p.parentMatchesManifest(state.SessionDir, state) {
		return nil, false
	}
	clone := p.cloneHelperProvider()
	clone.requireFork = true
	clone.state = providerState{
		Format:       "acp",
		ForkFrom:     state.SessionID,
		MessagesSent: state.MessagesSent,
		TranscriptID: state.TranscriptID,
	}
	clone.forkParentDir = filepath.Clean(state.SessionDir)
	clone.forkParentState = state
	return clone, true
}

// parentMatchesManifest checks that a parent session directory inside p.root
// still holds a non-in-flight manifest at the exact expected boundary.
func (p *Provider) parentMatchesManifest(dir string, expected providerState) bool {
	if dir == "" || !validID(expected.SessionID) {
		return false
	}
	clean := filepath.Clean(dir)
	if filepath.Dir(clean) != filepath.Join(p.root, "sessions") || !validID(filepath.Base(clean)) {
		return false
	}
	data, err := os.ReadFile(filepath.Join(clean, "term-llm-state.json"))
	if err != nil {
		return false
	}
	var local providerState
	if json.Unmarshal(data, &local) != nil {
		return false
	}
	return local.Format == "acp" &&
		local.SessionID == expected.SessionID &&
		!local.InFlight &&
		local.MessagesSent == expected.MessagesSent &&
		local.TranscriptID == expected.TranscriptID
}
