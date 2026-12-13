package serve

import (
	"context"
	"log"
	"net/http"
	"sync"

	"github.com/term-llm/term-llm/internal/app/serve/commitops"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type commitComponent struct {
	once      sync.Once
	component *commitops.Component
}

type commitHostAdapter struct{ server *serveServer }

func (h commitHostAdapter) Store() session.Store { return h.server.store }
func (h commitHostAdapter) ResolveCheckout(ctx context.Context, sess session.Session) (string, string, error) {
	binding, err := h.server.resolvePersistedProjectWorkspace(ctx, sess)
	return binding.RuntimeDir, binding.RepoRoot, err
}
func (h commitHostAdapter) ActiveResponseBlocker(sessionID, checkout string) string {
	s := h.server
	if s.sessionMgr != nil {
		if rt, ok := s.sessionMgr.Get(sessionID); ok && rt != nil && rt.hasActiveRun() {
			return sessionID
		}
		if checkout != "" {
			s.sessionMgr.mu.Lock()
			runtimes := make(map[string]*serveRuntime, len(s.sessionMgr.sessions))
			for id, rt := range s.sessionMgr.sessions {
				runtimes[id] = rt
			}
			s.sessionMgr.mu.Unlock()
			for id, rt := range runtimes {
				if id == sessionID || rt == nil || !rt.hasActiveRun() {
					continue
				}
				if _, dir, err := s.commitFeature().SessionCheckout(context.Background(), id); err == nil && commitops.CanonicalCheckout(dir) == checkout {
					return id
				}
			}
		}
	}
	return ""
}
func (h commitHostAdapter) ActiveSkillSessions() []string {
	return h.server.activeCommitSkillSessions()
}
func (h commitHostAdapter) ChildRunner(ctx context.Context, sessionID string) (runpkg.ChildRunner, error) {
	s := h.server
	var runtime *serveRuntime
	if s.sessionMgr != nil {
		var runtimeErr error
		runtime, _, runtimeErr = s.runtimeForRequest(ctx, sessionID)
		if runtimeErr != nil {
			log.Printf("[serve] commit runtime unavailable for %s; using durable parent model: %v", sessionID, runtimeErr)
		}
	}
	return s.serveSkillChildRunner(ctx, sessionID, runtime)
}
func (h commitHostAdapter) MessageAgent() string {
	if h.server.cfgRef != nil {
		return h.server.cfgRef.Commit.EffectiveMessageAgent()
	}
	return "commit-message"
}
func (h commitHostAdapter) RecoveryTestCommand(root string) []string {
	if h.server.cfgRef == nil {
		return nil
	}
	return h.server.cfgRef.Commit.RecoveryTestCommand(root)
}
func (h commitHostAdapter) AdmitWork(w http.ResponseWriter, r *http.Request) (context.Context, func(), bool) {
	return admitServeWork(w, r)
}

// commitFeature constructs the component on first use. Stop must call it too:
// shutdown marks the component stopping so commit requests admitted afterwards
// are refused, which a skip-if-unconstructed path would lose.
func (s *serveServer) commitFeature() *commitops.Component {
	c := &s.commitComponent
	c.once.Do(func() { c.component = commitops.New(commitHostAdapter{s}, CommitRootCoordinator{}) })
	return c.component
}
