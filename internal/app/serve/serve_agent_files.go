package serve

import (
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"net/http"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/serve/agentcatalog"
)

const maxAgentFilesRequest = 50 << 20

// The web route applies owner authentication. As with extension database
// calls, require a JSON POST rather than accepting a cross-origin form post.
func (s *serveServer) handleAgentFiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !extensionMutation(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentFilesRequest)
	defer r.Body.Close()
	var req agentcatalog.FilesRequest
	if err := json.UnmarshalRead(r.Body, &req, json.RejectUnknownMembers(true)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request", "agent files request is too large")
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}

	result, err := req.Apply(s.cfgRef)
	if err != nil {
		writeOpenAIError(w, agentFilesErrorStatus(err), "agent_files", err.Error())
		return
	}
	if saved, ok := result.(agents.AgentFilesSaved); ok {
		s.agentFilesChanged(saved.Name)
	}
	// Revisions are keyed by literal filenames, not steering protocol fields.
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, result)
}

func agentFilesErrorStatus(err error) int {
	switch {
	case errors.Is(err, agents.ErrInvalidAgentFile):
		return http.StatusBadRequest
	case errors.Is(err, agents.ErrAgentFileConflict):
		return http.StatusConflict
	case errors.Is(err, agents.ErrAgentFilesReadOnly):
		return http.StatusForbidden
	case errors.Is(err, agents.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}
