package serve

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type sideSessionPlan struct {
	source  *session.Session
	create  createWebSessionRequest
	binding serveWorkspaceBinding
}

// Validate before asking the helper for a prompt, then re-resolve at admission.
func (s *serveServer) planSideSession(ctx context.Context, parentID, id string) (*sideSessionPlan, error) {
	if s.store == nil || s.sessionMgr == nil || !s.cfg.ui || linkedRuntimePrincipal(ctx).DeviceID != "" {
		return nil, errors.New("starting a web session is unavailable")
	}
	source, err := s.store.Get(ctx, parentID)
	if err != nil {
		return nil, fmt.Errorf("load source session: %w", err)
	}
	if source == nil || source.Origin != session.OriginWeb || source.IsSubagent || sessionIsDelegatedChild(source) {
		return nil, errors.New("a top-level web session is required")
	}
	agent, err := s.resolveLiveNewSessionAgent(source, source.Agent)
	if err != nil {
		return nil, err
	}
	if agent != "" && (!agents.IsSafeLookupName(agent) || !s.agentAvailable(agent)) {
		return nil, errors.New("source agent is unavailable")
	}
	create := createWebSessionRequest{Agent: agent}
	s.inheritLiveNewSessionRuntime(&create, source)
	binding, err := s.resolveWorkspace(ctx, serveWorkspaceRequest{
		SessionID: id, ProjectID: source.ProjectID, WorktreeDir: source.WorktreeDir,
		FirstPartyUI: true, FreshConversation: true, AllowNoProject: s.projectsEnabled && source.ProjectID == "",
	})
	if err != nil {
		return nil, err
	}
	return &sideSessionPlan{source, create, binding}, nil
}

// startSideNewSession accepts a first turn, not a branch or a delegated run.
// The caller authorizes the action and supplies the requesting user's context.
func (s *serveServer) startSideNewSession(ctx context.Context, parentID, title, prompt string) (string, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("a first message is required")
	}
	id := session.NewID()
	plan, err := s.planSideSession(ctx, parentID, id)
	if err != nil {
		return "", err
	}
	source, create, binding := plan.source, plan.create, plan.binding
	// Reserve an unbound shell before UI preparation so the runner enforces
	// inherited model policy and restores the user's selected MCP servers.
	// Leave Agent unset until sync: the runner must resolve a fresh agent,
	// not tolerate a missing one as it can when resuming a historical row.
	// Unlike createWebSession, publish only after first-turn admission.
	shell := &session.Session{
		ID: id, CreatedAt: time.Now(), Origin: session.OriginWeb, Mode: session.ModeChat, Name: strings.TrimSpace(title),
		ModelPolicy: source.ModelPolicy, MCP: source.MCP, Search: source.Search,
		ProviderKey: create.Provider, Model: create.Model,
	}
	if err = s.store.Create(ctx, shell); err == nil {
		err = s.admitSideNewSession(ctx, id, source, create, binding, prompt)
	} else {
		err = fmt.Errorf("reserve web session: %w", err)
	}
	if err != nil {
		if cleanupErr := s.discardSideNewSession(ctx, shell); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("discard unaccepted web session: %w", cleanupErr))
		}
		return "", err
	}
	s.publishEvent(serveEventInput{Type: serveEventSessionCreated, SessionID: id})
	return id, nil
}

// Never transfer grants or a session-local yolo override. A source that is
// stricter than the launch default (including a suspended Guardian) wins.
func (s *serveServer) sideNewSessionApproval(parentID string) tools.ApprovalMode {
	mode := s.approvalDefault
	if parent, ok := s.sessionMgr.Get(parentID); ok {
		// An active main run holds parent.mu. Its manager is immutable; use
		// the same override lock as handleSessionApprovalMode, not the run lock.
		parent.approvalModeMu.Lock()
		defer parent.approvalModeMu.Unlock()
		effective := parent.requestedApprovalMode()
		if parent.toolMgr != nil && parent.toolMgr.ApprovalMgr != nil {
			effective = parent.toolMgr.ApprovalMgr.ApprovalMode()
		}
		mode = min(mode, effective)
	}
	return mode
}

func (s *serveServer) admitSideNewSession(ctx context.Context, id string, source *session.Session, create createWebSessionRequest, binding serveWorkspaceBinding, prompt string) error {
	mode := s.sideNewSessionApproval(source.ID)
	rt, err := s.prepareUIRuntime(ctx, serveRuntimeRequest{
		SessionID: id, Agent: create.Agent, Provider: create.Provider, Model: create.Model,
		RefreshInputs: true, fresh: true, approvalMode: &mode,
	}, binding)
	if err != nil {
		return fmt.Errorf("prepare new web session: %w", err)
	}
	if err := s.syncPersistedSessionRuntime(ctx, id, rt, create.Model, create.ReasoningEffort, create.ReasoningMode, true, "", !s.projectsEnabled); err != nil {
		return fmt.Errorf("save new session settings: %w", err)
	}
	req, err := s.sideNewSessionRequest(rt, source)
	if err != nil {
		return err
	}
	msg := core.UserText(prompt)
	msg.ClientMessageID = session.NewID()
	s.authors.Stamp(ctx, s.store, &msg)
	messages := []core.Message{msg}
	if err := ctx.Err(); err != nil {
		return err
	}
	// No parentContext: like a normal web turn this survives disconnection and
	// participates in independent cancellation, reload, and shutdown.
	_, err = s.startResponseRun(rt, true, false, messages, req, id, startResponseRunOptions{
		uiSession: true, startsActiveTurn: true, resetResponseIDsOnSuccess: true,
		notificationTurn: s.notifications.TurnAdmission(s, ctx, messages, ""),
		runtimeSetup:     serveRuntimeSetupFromContext(ctx),
	})
	return err
}

func (s *serveServer) sideNewSessionRequest(rt *serveRuntime, source *session.Session) (core.Request, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	row := rt.sessionMeta
	if row == nil || rt.retiredInputs.Load() {
		return core.Request{}, errServeSessionBusy
	}
	// Rebuild from the current agent, never from a copied registry. Refuse a
	// changed tool selection rather than silently enabling additional tools.
	if !EqualSessionTools(source.Tools, rt.toolsSetting) || source.MCP != rt.mcpSetting || (!source.Search && rt.search) {
		return core.Request{}, errors.New("new session tool settings differ from the source")
	}
	req := responsesCreateRequest{Model: row.Model, ReasoningEffort: row.ReasoningEffort, Reasoning: &responsesReasoningRequest{Mode: row.ReasoningMode}}
	return s.buildResponsesLLMRequest(req, rt, row.ID, true), nil
}

func (s *serveServer) discardSideNewSession(ctx context.Context, shell *session.Session) error {
	id := shell.ID
	m := s.sessionMgr
	rt, release, err := m.lockIdleMetadataMutation(id)
	if err != nil && !errors.Is(err, errServeSessionManagerClosed) {
		return err
	}
	if err == nil {
		defer m.retireRuntime(rt)
		defer release()
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
	}
	ProcessSessionInputs().Invalidate(s.store, id)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Create can fail reading the assigned number after INSERT committed.
	row, err := s.store.Get(cleanup, id)
	if err != nil || row == nil || !row.CreatedAt.Equal(shell.CreatedAt) {
		return err
	}
	return s.store.Delete(cleanup, id)
}
