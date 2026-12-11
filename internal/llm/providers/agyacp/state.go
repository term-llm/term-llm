package agyacp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

type providerState struct {
	RetryableNotice     bool   `json:"retryableNotice,omitempty"`
	Format              string `json:"format"`
	SessionID           string `json:"sessionID"`
	SessionDir          string `json:"sessionDir"`
	SystemPromptHash    string `json:"systemPromptHash"`
	ToolFingerprint     string `json:"toolFingerprint"`
	AgyVersion          string `json:"agyVersion"`
	TranscriptID        string `json:"transcriptID"`
	MessagesSent        int    `json:"messagesSent"`
	InFlight            bool   `json:"inFlight"`
	PendingTranscriptID string `json:"pendingTranscriptID,omitempty"`
	Owner               string `json:"owner,omitempty"`
	ForkFrom            string `json:"forkFrom,omitempty"`
}

func digest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func validID(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
func transcriptID(messages []core.Message) string {
	return transcriptIDEncoded(messages, false)
}

func transcriptIDEncoded(messages []core.Message, includeSystem bool) string {
	// Full structured parts include image bytes/MIME, file data/attachment IDs,
	// tool arguments and results. UI-only message envelope fields do not matter.
	// System messages are excluded because they travel via _meta on session open
	// and are tracked separately by SystemPromptHash.
	type entry struct {
		Role  core.Role
		Parts []core.Part
	}
	entries := make([]entry, 0, len(messages))
	for _, m := range messages {
		if m.Role == core.RoleSystem && !includeSystem {
			continue
		}
		entries = append(entries, entry{m.Role, m.Parts})
	}
	data, _ := json.Marshal(entries)
	return digest(data)
}

func transcriptIDMatches(messages []core.Message, n int, want string) bool {
	if want == "" || n < 0 || n > len(messages) {
		return false
	}
	prefix := messages[:n]
	return want == transcriptIDEncoded(prefix, false) || want == transcriptIDEncoded(prefix, true)
}
func stableMessages(req core.Request) []core.Message {
	if req.ProviderConversation != nil {
		return req.ProviderConversation.Messages
	}
	return req.Messages
}
func (p *Provider) ExportProviderState() ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state.SessionID == "" {
		return nil, false
	}
	data, err := json.Marshal(p.state)
	return data, err == nil
}
func (p *Provider) ImportProviderState(data []byte) error {
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	var envelope struct {
		Format json.RawMessage `json:"format"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("decode agy ACP state: %w", err)
	}
	if string(envelope.Format) != `"acp"` {
		p.resetImportedState() // Foreign and legacy envelopes intentionally replay.
		return nil
	}
	var state providerState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode agy ACP state: %w", err)
	}
	if !validID(state.SessionID) || state.MessagesSent < 0 {
		return fmt.Errorf("invalid agy ACP state")
	}
	dir := filepath.Clean(state.SessionDir)
	if filepath.Dir(dir) != filepath.Join(p.root, "sessions") || !validID(filepath.Base(dir)) {
		p.resetImportedState()
		return nil
	}
	info, statErr := os.Lstat(dir)
	if statErr != nil || !info.IsDir() {
		p.resetImportedState()
		return nil
	}
	manifest, readErr := os.ReadFile(filepath.Join(dir, "term-llm-state.json"))
	if readErr == nil {
		var local providerState
		if json.Unmarshal(manifest, &local) == nil && local.SessionID == state.SessionID && local.InFlight {
			state.InFlight = true
			state.PendingTranscriptID = local.PendingTranscriptID
		}
	}
	p.stopProcess()
	p.releaseProfile()
	p.mu.Lock()
	p.state = state
	p.mu.Unlock()
	return nil
}
func (p *Provider) newSessionDir() error {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return err
	}
	dir := filepath.Join(p.root, "sessions", hex.EncodeToString(bytes))
	if err := privateDir(dir); err != nil {
		return err
	}
	p.mu.Lock()
	p.state.SessionDir = dir
	p.mu.Unlock()
	return nil
}
func (p *Provider) prepareState(req core.Request) error {
	p.restoreManifest(req.SessionID)
	stable := stableMessages(req)
	p.mu.Lock()
	state := p.state
	parentDir := p.forkParentDir
	parentState := p.forkParentState
	p.mu.Unlock()
	if state.InFlight && state.PendingTranscriptID != "" && transcriptIDMatches(stable, len(stable), state.PendingTranscriptID) {
		return fmt.Errorf("agy ACP previous turn was interrupted; refusing to retry the same prompt automatically; add a new user turn to continue")
	}
	reset := state.InFlight || state.MessagesSent > len(stable)
	if !reset && (state.SessionID != "" || state.ForkFrom != "") && (state.MessagesSent > 0 || state.TranscriptID != "") && !transcriptIDMatches(stable, state.MessagesSent, state.TranscriptID) {
		reset = true
	}
	if !reset && state.ForkFrom != "" && parentDir != "" && !p.parentMatchesManifest(parentDir, parentState) {
		reset = true
	}
	if p.requireFork && state.ForkFrom != "" && reset {
		return fmt.Errorf("%w: agy ACP fork parent boundary changed before fork could open", core.ErrHelperForkUnavailable)
	}
	branch := state.SessionID != "" && state.Owner != "" && state.Owner != req.SessionID
	if branch && !reset && !p.parentMatchesManifest(state.SessionDir, state) {
		reset = true
	}
	owner := req.SessionID
	if p.temporary {
		owner = ""
	}
	p.mu.Lock()
	if reset || branch {
		fork := ""
		if branch && !reset {
			fork = state.SessionID
		}
		p.state = providerState{Format: "acp", Owner: owner, ForkFrom: fork}
		if fork != "" {
			p.state.MessagesSent = state.MessagesSent
			p.state.TranscriptID = state.TranscriptID
			p.forkParentDir = state.SessionDir
			p.forkParentState = state
		} else {
			p.forkParentDir = ""
			p.forkParentState = providerState{}
		}
	} else {
		p.state.Format = "acp"
		p.state.Owner = owner
	}
	needDir := p.state.SessionDir == ""
	p.mu.Unlock()
	if reset || branch {
		p.stopProcess()
		p.releaseProfile()
	}
	if needDir {
		return p.newSessionDir()
	}
	return nil
}
func (p *Provider) finishState(req core.Request, t *turn, stop string) {
	stable := stableMessages(req)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.RetryableNotice = false
	p.state.MessagesSent = len(stable)
	p.state.TranscriptID = transcriptID(stable)
	// User cancellation or unexpected cancellation may drop partial native text.
	// Only a completed inline flush has a known, durable native boundary.
	p.state.InFlight = t.dirtyBoundary || (stop == "cancelled" && !t.inlineCancelled)
	if !p.state.InFlight {
		p.state.PendingTranscriptID = ""
	}
}
func (p *Provider) saveManifest(owner string) error {
	p.mu.Lock()
	data, err := json.Marshal(p.state)
	dir := p.state.SessionDir
	p.mu.Unlock()
	if err != nil {
		return err
	}
	if dir == "" {
		return nil
	}
	return writePrivate(filepath.Join(dir, "term-llm-state.json"), data)
}

// DeleteSession removes only term-llm-owned config/spills and asks agy to delete
// its own conversations. It never walks, opens or interprets agy's app data.
func DeleteSession(ctx context.Context, owner string) error {
	root, err := Root()
	if err != nil {
		return err
	}
	// Validate the launch environment only if a matching manifest needs cleaning.
	return (&Provider{root: root, auxiliary: exec.CommandContext}).deleteSession(ctx, owner)
}

// DeleteSessionWithRoute cleans only the registered route's ACP store. It does
// not bootstrap, seed, or run a process unless there is an owned conversation.
func DeleteSessionWithRoute(ctx context.Context, owner string, route LaunchRoute) error {
	return (&Provider{root: route.Root(), route: route, auxiliary: exec.CommandContext}).deleteSession(ctx, owner)
}

func (p *Provider) deleteSession(ctx context.Context, owner string) error {
	if owner == "" {
		return nil
	}
	sessionsDir := filepath.Join(p.root, "sessions")
	for _, dir := range []string{p.root, sessionsDir} {
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("agy ACP store directory must be a real directory: %s", dir)
		}
	}
	dirs, err := os.ReadDir(sessionsDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, dir := range dirs {
		if !dir.IsDir() || dir.Type()&os.ModeSymlink != 0 || !validID(dir.Name()) {
			continue
		}
		path := filepath.Join(sessionsDir, dir.Name())
		data, err := os.ReadFile(filepath.Join(path, "term-llm-state.json"))
		if err != nil {
			continue
		}
		var state providerState
		if json.Unmarshal(data, &state) != nil || state.Owner != owner {
			continue
		}
		if err := p.removeSessionDir(ctx, path, state.SessionID); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
func (p *Provider) removeSessionDir(ctx context.Context, path, id string) error {
	return p.removeSessionDirWithPolicy(ctx, path, id, false)
}

func (p *Provider) removeSessionDirWithPolicy(ctx context.Context, path, id string, keepOnCleanError bool) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("agy ACP session path must be a real directory: %s", path)
	}
	release, err := filelock.TryLock(filepath.Join(path, "owner.lock"))
	if err != nil {
		return fmt.Errorf("stop the active agy safe-mode profile before deleting: %w", err)
	}
	nativeRelease := func() error { return nil }
	lockPath := ""
	var cleanErr error
	if validID(id) {
		locks := filepath.Join(p.root, "locks")
		if err := privateDir(locks); err != nil {
			_ = release()
			return err
		}
		lockPath = filepath.Join(locks, id+".lock")
		nativeRelease, err = filelock.TryLock(lockPath)
		if err != nil {
			_ = release()
			return fmt.Errorf("stop the active agy safe-mode conversation before deleting: %w", err)
		}
		if err := p.cleanConversations(ctx, []string{id}); err != nil {
			cleanErr = err
			if !keepOnCleanError {
				runtimeoutput.Warn("could not clean agy conversation; removing term-llm state anyway", "error", err)
			}
		}
	}
	// Windows cannot remove open locked files. Release both locks before deleting
	// the profile and remove the native lock alongside it.
	_ = nativeRelease()
	_ = release()
	if cleanErr != nil && keepOnCleanError {
		// Leave the ownerless profile dir on disk so gcOwnerless can retry cleaning
		// the native conversation later instead of leaking it permanently.
		return cleanErr
	}
	if lockPath != "" {
		_ = os.Remove(lockPath)
	}
	return os.RemoveAll(path)
}

func (p *Provider) cleanConversations(ctx context.Context, ids []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, id := range ids {
		if !validID(id) {
			return fmt.Errorf("invalid agy conversation ID")
		}
	}
	cmd, err := p.auxiliaryCommand(ctx, append([]string{"conversations", "clean", "-y"}, ids...)...)
	if err != nil {
		return p.redactError(err)
	}
	cmd.Env = replaceHomeEnv(cmd.Env, filepath.Join(p.root, "home"), runtime.GOOS)
	if err := cmd.Run(); err != nil {
		return p.redactError(fmt.Errorf("agy conversations clean: %w", err))
	}
	return nil
}

func (p *Provider) logicalMessages(req core.Request) []core.Message {
	stable := stableMessages(req)
	if p.state.MessagesSent == 0 {
		return req.Messages
	}
	remaining := stable[p.state.MessagesSent:]
	if len(remaining) == 0 && p.state.RetryableNotice {
		for i := len(stable) - 1; i >= 0; i-- {
			if stable[i].Role == core.RoleUser {
				remaining = stable[i:]
				break
			}
		}
	}
	for len(remaining) > 0 && (remaining[0].Role == core.RoleAssistant || remaining[0].Role == core.RoleTool || remaining[0].Role == core.RoleEvent) {
		remaining = remaining[1:]
	}
	if req.ProviderConversation != nil {
		return core.WithTurnContext(remaining, req.ProviderConversation.TurnContext)
	}
	return remaining
}

func (p *Provider) resetImportedState() {
	p.stopProcess()
	p.releaseProfile()
	p.mu.Lock()
	p.state = providerState{}
	p.skipManifest = true
	p.mu.Unlock()
}

// clearInFlight is only for prompts known not to have run (no prompt written
// or ACP authentication rejection), never an unknown interrupted boundary.
func (p *Provider) clearInFlight(owner string) error {
	p.mu.Lock()
	p.state.InFlight = false
	p.state.PendingTranscriptID = ""
	p.mu.Unlock()
	return p.saveManifest(owner)
}
