package serve

import (
	"log"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/serve/agentcatalog"
	"github.com/term-llm/term-llm/internal/app/serve/webagents"
	"github.com/term-llm/term-llm/internal/linkeddevices"
)

// handleAgentCatalog serves the Web UI's /agents catalog.
func (s *serveServer) handleAgentCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	// Reconnecting tabs need only the immutable picker snapshot. Loading the
	// catalog parses every agent definition, prompt and include from disk.
	catalog := agentcatalog.Response{Agents: []agentcatalog.Entry{}}
	if !s.cfg.ui || r.URL.Query().Get("view") != "choices" {
		var err error
		catalog, err = agentcatalog.List(s.cfgRef)
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
	}
	if s.cfg.ui {
		choices := s.currentAgentChoices()
		catalog.Selectable = &choices.Names
		catalog.ApprovalActions = choices.ApprovalActions
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, catalog)
}

func (s *serveServer) currentAgentChoices() webagents.ChoiceSnapshot {
	if choices := s.agentChoices.Load(); choices != nil {
		return *choices
	}
	if s.cfg.agentName != "" || s.cfg.agentNames == nil {
		return webagents.ChoiceSnapshot{Names: []string{}}
	}
	return webagents.ChoiceSnapshot{Names: s.cfg.agentNames}
}

func (s *serveServer) installAgentChoices(names []string) {
	if s.cfg.ui && s.cfg.agentName == "" && s.cfgRef != nil {
		s.agentChoices.Initialize(names, s.cfgRef, s.cfg.agentTools, s.cfg.agentToolsSet)
	}
}

func (s *serveServer) agentAvailable(name string) bool {
	if s.cfg.agentName != "" {
		return name == s.cfg.agentName
	}
	return slices.Contains(s.currentAgentChoices().Names, name)
}

func (s *serveServer) appendAgentGlobals(head string) string {
	choices := s.currentAgentChoices()
	return webagents.AppendGlobals(head, s.cfg.agentName, choices.Names, s.cfg.webAgents, choices.ApprovalActions)
}

func webDefaultAgentOverride(opts *Options, flags FlagState) *string {
	if flags.DefaultAgent {
		return &opts.DefaultAgent
	}
	return nil
}

// Agent management is an owner Web UI route. Linked devices can use the
// ordinary catalog but their Web access does not include agent management.
func (s *serveServer) handleOwnerAgentFiles(w http.ResponseWriter, r *http.Request) {
	if _, linked := linkeddevices.DeviceFromRequest(r); linked {
		w.Header().Set("Cache-Control", "private, no-store")
		writeOpenAIError(w, http.StatusForbidden, "permission_error", "agent files require owner access")
		return
	}
	s.handleAgentFiles(w, r)
}

// Invalidate lazily. The edit never cancels a live runtime, and a rebuild at
// the next owning turn reuses the usual session input/preparation transaction.
func (s *serveServer) agentFilesChanged(name string) {
	inputs := ProcessSessionInputs()
	inputs.AgentChanged(name)
	if pin := s.cfg.agentName; agents.IsAgentPath(pin) {
		if root, err := agents.GetUserAgentsDir(); err == nil && sameServePath(pin, filepath.Join(root, name)) {
			inputs.AgentChanged(pin)
		}
	}
	if s.cfg.ui && s.cfg.agentName == "" && s.cfgRef != nil {
		if err := s.agentChoices.Refresh(s.cfgRef, s.cfg.agentTools, s.cfg.agentToolsSet); err != nil {
			log.Printf("[serve] refresh Web UI agents: %v", err)
		}
	}
	s.publishEvent(serveEventInput{Type: serveEventAgentsChanged})
}
