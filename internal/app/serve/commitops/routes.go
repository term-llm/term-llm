package commitops

import (
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
)

// Route dispatches commit requests after the host has resolved the session.
func (s *Component) Route(w http.ResponseWriter, r *http.Request, sessionID, suffix string) bool {
	notAllowed := func(allow string) {
		w.Header().Set("Allow", allow)
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
	single := func(method string, handler func(http.ResponseWriter, *http.Request, string)) {
		if r.Method != method {
			notAllowed(method)
			return
		}
		handler(w, r, sessionID)
	}
	switch {
	case suffix == "commit/publish-plan":
		single(http.MethodGet, s.HandleCommitPublishPlan)
	case suffix == "commit/status":
		single(http.MethodGet, s.HandleCommitStatus)
	case suffix == "commit/stage":
		single(http.MethodPost, s.HandleCommitStage)
	case suffix == "commit-runs":
		single(http.MethodPost, s.HandleCreateCommitRun)
	case suffix == "commit-operations":
		single(http.MethodPost, s.HandleCreateCommitOperation)
	case strings.HasPrefix(suffix, "commit-runs/"):
		rest := strings.TrimPrefix(suffix, "commit-runs/")
		if id, ok := strings.CutSuffix(rest, "/events"); ok {
			if r.Method == http.MethodGet {
				s.HandleCommitRunEvents(w, r, sessionID, id)
			} else {
				notAllowed("GET")
			}
			return true
		}
		switch r.Method {
		case http.MethodGet:
			s.HandleGetCommitRun(w, r, sessionID, rest)
		case http.MethodDelete:
			s.HandleCancelCommitRun(w, r, sessionID, rest)
		default:
			notAllowed("GET, DELETE")
		}
	case strings.HasPrefix(suffix, "commit-operations/"):
		id := strings.TrimPrefix(suffix, "commit-operations/")
		switch r.Method {
		case http.MethodGet:
			s.HandleGetCommitOperation(w, r, sessionID, id)
		case http.MethodDelete:
			s.HandleCancelRecovery(w, sessionID, id)
		default:
			notAllowed("GET, DELETE")
		}
	default:
		return false
	}
	return true
}
