package extinstall

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
)

// Middleware wraps a handler; serve passes its auth and CORS wrappers.
type Middleware func(http.HandlerFunc) http.HandlerFunc

// wrappers holds serve's middleware. Calling it as m.auth(m.cors(h)) keeps
// the route golden test (hubhost) able to read each route's wrapper chain.
type wrappers struct{ auth, cors Middleware }

// Register adds the install routes behind serve's auth and CORS wrappers, the
// same protection as /admin/extensions/config.
func (s *Service) Register(mux *http.ServeMux, auth, cors Middleware) {
	m := wrappers{auth, cors}
	mux.HandleFunc("/admin/extensions/install/preview", m.auth(m.cors(s.handlePreview)))
	mux.HandleFunc("/admin/extensions/update/preview", m.auth(m.cors(s.handleUpdatePreview)))
	mux.HandleFunc("/admin/extensions/install/review", m.auth(m.cors(s.handleReview)))
	mux.HandleFunc("/admin/extensions/install/apply", m.auth(m.cors(s.handleApply)))
	mux.HandleFunc("/admin/extensions/install/discard", m.auth(m.cors(s.handleDiscard)))
	mux.HandleFunc("/admin/extensions/rollback", m.auth(m.cors(s.handleChange(s.Rollback))))
	mux.HandleFunc("/admin/extensions/remove", m.auth(m.cors(s.handleChange(s.Remove))))
}

// request checks the method and content type and decodes body.
func request(w http.ResponseWriter, r *http.Request, body any) bool {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return false
	}
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request", err.Error())
		return false
	}
	if err := wire.DecodeJSONBody(r, body); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return false
	}
	return true
}

func respond(w http.ResponseWriter, result func() any, err error) {
	var applyErr *ApplyError
	var busy *BusyError
	switch {
	case err == nil:
		wire.WriteJSON(w, http.StatusOK, result())
	case errors.As(err, &applyErr):
		wire.WriteOpenAIError(w, http.StatusConflict, applyErr.Kind, applyErr.Message)
	case errors.As(err, &busy):
		wire.WriteOpenAIError(w, http.StatusConflict, "extension_busy", busy.Message)
	case errors.Is(err, ErrPlanGone):
		wire.WriteOpenAIError(w, http.StatusGone, "extension_plan_expired", err.Error())
	default:
		wire.WriteOpenAIError(w, http.StatusBadRequest, "extension_install", err.Error())
	}
}

func (s *Service) handlePreview(w http.ResponseWriter, r *http.Request) {
	var body struct{ Source, Name string }
	if request(w, r, &body) {
		view, err := s.PreviewInstall(r.Context(), body.Source, body.Name)
		respond(w, func() any { return view }, err)
	}
}

func (s *Service) handleUpdatePreview(w http.ResponseWriter, r *http.Request) {
	var body struct{ ID, Ref string }
	if request(w, r, &body) {
		view, err := s.PreviewUpdate(r.Context(), body.ID, body.Ref)
		respond(w, func() any { return view }, err)
	}
}

func (s *Service) handleReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PlanID string `json:"plan_id"`
	}
	if request(w, r, &body) {
		view, err := s.Review(r.Context(), body.PlanID)
		respond(w, func() any { return view }, err)
	}
}

func (s *Service) handleApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PlanID     string `json:"plan_id"`
		AcceptRisk bool   `json:"accept_risk"`
		AllowJS    bool   `json:"allow_js"`
	}
	if request(w, r, &body) {
		err := s.Apply(body.PlanID, body.AcceptRisk, body.AllowJS)
		respond(w, s.Host.StatusJSON, err)
	}
}

func (s *Service) handleDiscard(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PlanID string `json:"plan_id"`
	}
	if request(w, r, &body) {
		s.Discard(body.PlanID)
		respond(w, func() any { return map[string]bool{"ok": true} }, nil)
	}
}

// handleChange runs a rollback or remove. The response carries the rescanned
// status, plus any warning, so the list in Settings stays accurate.
func (s *Service) handleChange(change func(id string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct{ ID string }
		if request(w, r, &body) {
			warning, err := change(body.ID)
			respond(w, func() any { return withWarning(s.Host.StatusJSON(), warning) }, err)
		}
	}
}

// withWarning adds a "warning" key to a status object.
func withWarning(status any, warning string) any {
	if warning == "" {
		return status
	}
	b, err := json.Marshal(status)
	var fields map[string]json.RawMessage
	if err == nil && json.Unmarshal(b, &fields) == nil {
		fields["warning"], _ = json.Marshal(warning)
		return fields
	}
	return status
}
