package serve

import (
	"github.com/term-llm/term-llm/internal/app/serve/sessioninputs"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type (
	SessionInputSelection   = sessioninputs.SessionInputSelection
	SessionInputBinding     = sessioninputs.SessionInputBinding
	SessionInputCoordinator = sessioninputs.SessionInputCoordinator
	SessionInputTicket      = sessioninputs.SessionInputTicket
)

var processSessionInputs = NewSessionInputCoordinator()

func NewSessionInputCoordinator() *SessionInputCoordinator {
	return sessioninputs.NewSessionInputCoordinator()
}
func InputBinding(agent, dir string) SessionInputBinding {
	return sessioninputs.InputBinding(agent, dir)
}
func EqualSessionTools(a, b string) bool { return sessioninputs.EqualSessionTools(a, b) }
func RegisterOwnedSessionInputs(store session.Store, sess *session.Session, pair SessionInputSelection) {
	ProcessSessionInputs().RegisterOwned(store, sess, pair)
}

type serveRuntimeRequest struct {
	settings     *SessionSettings
	agentSkills  *string
	approvalMode *tools.ApprovalMode
	fresh        bool
	// swapCandidate marks the runtime a model swap is installing. Such a
	// runtime deliberately runs a provider the session row does not name yet,
	// so it must not be "corrected" back before its first turn persists.
	swapCandidate                                           bool
	SessionID, Provider, Model, Agent, RuntimeDir, Platform string
	RefreshInputs                                           bool
	Inputs                                                  *SessionInputSelection
}

// Compatibility access never elects a refresh owner. After a session has been
// selected, however, a metadata-warmed runtime must not bypass that selection.
func runtimeHasSelectedInputs(rt *serveRuntime, selection *SessionInputSelection) bool {
	return selection == nil || (rt != nil && rt.inputs.Load() == selection)
}

// ProcessSessionInputs returns the single process-owned input coordinator.
func ProcessSessionInputs() *SessionInputCoordinator { return processSessionInputs }

// SwapProcessSessionInputs temporarily replaces the process coordinator and returns
// an exact-pointer restore function. Callers must serialize swaps with its users.
func SwapProcessSessionInputs(c *SessionInputCoordinator) func() {
	previous := processSessionInputs
	processSessionInputs = c
	return func() { processSessionInputs = previous }
}
