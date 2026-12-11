package agyacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func systemAppend(req core.Request) string {
	var text strings.Builder
	for _, m := range stableMessages(req) {
		if m.Role == core.RoleSystem {
			for _, part := range m.Parts {
				if part.Text != "" {
					text.WriteString(part.Text)
					text.WriteString("\n\n")
				}
			}
		}
	}
	workspace := req.WorkingDir
	if workspace == "" {
		workspace = "."
	}
	workspace, _ = filepath.Abs(workspace)
	fmt.Fprintf(&text, "\n<workspace>\nThe user's real workspace is %s. Antigravity's Active Workspaces entry is an isolated term-llm-owned launch directory, not the user's project. Use term-llm's approved tools to work in the real workspace.\n</workspace>\n", workspace)
	return text.String()
}
func sessionMeta(text string) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]string{"append": text}}})
	return data
}
func (p *Provider) ensureProcess(ctx context.Context, req core.Request, text string) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hash := digest([]byte(text))
	if p.process != nil && p.state.SystemPromptHash == hash && processes.activate(p.process) {
		p.acceptSession(hash, p.process.version)
		return nil
	}
	p.stopProcess()
	trace(req, "initialize (neutral git root)")
	proc, err := p.startProcess(ctx)
	if err != nil {
		if p.requireFork && ctx.Err() == nil && !authenticationRequired(err) {
			return fmt.Errorf("%w: %w", core.ErrHelperForkUnavailable, err)
		}
		return err
	}
	if proc.caps.SessionCapabilities.SupportsFork() {
		p.forkCap.Store(1)
	} else {
		p.forkCap.Store(-1)
	}
	p.process = proc
	defer func() {
		if retErr != nil {
			p.stopProcess()
		}
	}()
	watchdog := context.AfterFunc(ctx, func() { _ = proc.stdin.Close(); _ = proc.owned.Close() })
	defer watchdog()
	params := acp.LoadSessionRequest{SessionID: p.state.SessionID, CWD: filepath.Join(p.root, "neutral"), MCPServers: []acp.MCPServer{}, Meta: sessionMeta(text)}
	if p.state.ForkFrom != "" {
		opened, err := p.openFork(ctx, proc, req, params, hash)
		if err != nil {
			return err
		}
		if opened {
			return nil
		}
	}
	if p.state.SessionID != "" {
		exists, err := p.sessionExists(ctx, proc, p.state.SessionID)
		if err != nil {
			return err
		}
		if exists {
			params.SessionID = p.state.SessionID
			trace(req, "session/resume (_meta resent, no replay)")
			response, err := proc.client.ResumeSession(ctx, params)
			if err == nil {
				proc.setConfigOptions(response.ConfigOptions)
				if err := p.lockNative(proc, p.state.SessionID); err != nil {
					return err
				}
				p.acceptSession(hash, proc.version)
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !sessionMissing(err) && !methodUnavailable(err) {
				return err
			}
			loaded, loadErr := proc.client.LoadSession(ctx, params)
			if loadErr == nil {
				proc.setConfigOptions(loaded.ConfigOptions)
				if err := p.lockNative(proc, p.state.SessionID); err != nil {
					return err
				}
				p.acceptSession(hash, proc.version)
				return nil
			}
			if !sessionMissing(loadErr) {
				return loadErr
			}
		}
		proc.releaseNative()
		p.clearNativeState()
		if p.noTools {
			return fmt.Errorf("agy ACP helper session expired and cannot be resumed")
		}
	}
	trace(req, "session/new (_meta appended, harness retained)")
	created, err := proc.client.NewSession(ctx, acp.NewSessionRequest{CWD: params.CWD, MCPServers: params.MCPServers, Meta: params.Meta})
	if err != nil {
		return err
	}
	if !validID(created.SessionID) {
		return fmt.Errorf("agy returned invalid session ID")
	}
	p.mu.Lock()
	p.state.SessionID = created.SessionID
	p.mu.Unlock()
	proc.setConfigOptions(created.ConfigOptions)
	if err := p.lockNative(proc, created.SessionID); err != nil {
		return err
	}
	p.acceptSession(hash, proc.version)
	return nil
}
func (p *Provider) clearNativeState() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.SessionID = ""
	p.state.ForkFrom = ""
	p.state.MessagesSent = 0
	p.state.TranscriptID = ""
	p.forkParentDir = ""
	p.forkParentState = providerState{}
}
func (p *Provider) acceptSession(hash, version string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.SystemPromptHash = hash
	p.state.ToolFingerprint = p.fingerprint
	p.state.AgyVersion = version
	if p.active != nil {
		p.active.sessionID = p.state.SessionID
	}
}
func (p *Provider) sessionExists(ctx context.Context, proc *process, id string) (bool, error) {
	if !proc.caps.SessionCapabilities.SupportsList() {
		return false, fmt.Errorf("agy ACP does not advertise session/list required for resume")
	}
	cursor := ""
	seen := map[string]bool{}
	for {
		var result struct {
			Sessions []struct {
				SessionID string `json:"sessionId"`
			} `json:"sessions"`
			NextCursor string `json:"nextCursor"`
		}
		params := map[string]any{"cwd": filepath.Join(p.root, "neutral")}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := proc.conn.Call(ctx, "session/list", params, &result); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		for _, entry := range result.Sessions {
			if entry.SessionID == id {
				return true, nil
			}
		}
		if result.NextCursor == "" {
			return false, nil
		}
		if seen[result.NextCursor] {
			return false, fmt.Errorf("agy ACP session/list returned a repeated cursor")
		}
		cursor = result.NextCursor
		seen[cursor] = true
	}
}
func methodUnavailable(err error) bool {
	var rpc *acp.RPCError
	return errors.As(err, &rpc) && rpc.Code == -32601
}
func sessionMissing(err error) bool {
	var rpc *acp.RPCError
	if !errors.As(err, &rpc) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(rpc.Message))
	return msg == "session not found" || msg == "conversation not found" || strings.HasPrefix(msg, "session not found:") || strings.HasPrefix(msg, "conversation not found:")
}

var effortLevels = []string{"xhigh", "medium", "high", "low", "max"}

func parseEffort(model string) (string, string) {
	for _, effort := range effortLevels {
		if strings.HasSuffix(model, "-"+effort) {
			return strings.TrimSuffix(model, "-"+effort), effort
		}
	}
	return model, ""
}

// openFork records ownership of a fork opened by ACP before taking its native
// lock. When requireFork is false, missing/unsupported/failed forks or a parent
// that moved on fall back to session/new and replay.
func (p *Provider) openFork(ctx context.Context, proc *process, req core.Request, params acp.LoadSessionRequest, hash string) (bool, error) {
	if !proc.caps.SessionCapabilities.SupportsFork() {
		if p.requireFork {
			return false, fmt.Errorf("%w: agy ACP does not advertise session/fork", core.ErrHelperForkUnavailable)
		}
		p.clearNativeState()
		return false, nil
	}
	p.mu.Lock()
	parentDir, parentState := p.forkParentDir, p.forkParentState
	p.mu.Unlock()
	if parentDir != "" && !p.parentMatchesManifest(parentDir, parentState) {
		p.clearNativeState()
		if p.requireFork {
			return false, fmt.Errorf("%w: agy ACP fork parent boundary changed before fork could open", core.ErrHelperForkUnavailable)
		}
		return false, nil
	}
	params.SessionID = p.state.ForkFrom
	var forked acp.NewSessionResponse
	if err := proc.conn.Call(ctx, "session/fork", params, &forked); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if p.requireFork {
			return false, fmt.Errorf("%w: %w", core.ErrHelperForkUnavailable, err)
		}
		p.clearNativeState()
		return false, nil
	}
	if !validID(forked.SessionID) || forked.SessionID == params.SessionID {
		if p.requireFork {
			return false, fmt.Errorf("%w: agy returned invalid fork ID", core.ErrHelperForkUnavailable)
		}
		p.clearNativeState()
		return false, nil
	}
	// Re-verify the parent manifest after session/fork returns: if the parent
	// started or completed a turn during the RPC, discard the contaminated fork.
	if parentDir != "" && !p.parentMatchesManifest(parentDir, parentState) {
		cleanErr := p.cleanConversations(ctx, []string{forked.SessionID})
		p.clearNativeState()
		if cleanErr != nil && p.temporary {
			// Retain the ownerless record so Close() / gcOwnerless retries cleaning it.
			p.mu.Lock()
			p.state.SessionID = forked.SessionID
			p.mu.Unlock()
			_ = p.saveManifest("")
		}
		if p.requireFork {
			return false, fmt.Errorf("%w: agy ACP fork parent advanced during session/fork", core.ErrHelperForkUnavailable)
		}
		return false, nil
	}
	p.mu.Lock()
	p.state.SessionID = forked.SessionID
	p.state.ForkFrom = ""
	p.forkParentDir = ""
	p.forkParentState = providerState{}
	p.mu.Unlock()
	// Fork opens the session, just like new. Do not wait for session/list to
	// index it or reopen it with resume. Retain ownership even if locking fails.
	if err := p.saveManifest(req.SessionID); err != nil {
		return false, err
	}
	proc.setConfigOptions(forked.ConfigOptions)
	if err := p.lockNative(proc, forked.SessionID); err != nil {
		return false, err
	}
	p.acceptSession(hash, proc.version)
	return true, nil
}
