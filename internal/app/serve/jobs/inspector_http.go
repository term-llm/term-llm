package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
)

// The v2 API keeps its existing default responses. An inspector caller can
// request the smaller projection so large configs/output never cross hosts.
func inspectorRequested(r *http.Request) bool { return r.URL.Query().Get("view") == "inspector" }

func (s *HTTP) inspectRunByID(w http.ResponseWriter, r *http.Request, id string) {
	if queryBool(r, "summary") {
		run, err := s.jobsV2.getInspectorSummary(id)
		writeInspectorRecord(w, "run", inspectRunSummary(run), err)
		return
	}
	run, err := s.jobsV2.getInspectorRun(id)
	writeInspectorRecord(w, "run", inspectRun(run), err)
}

func writeInspectorRecord(w http.ResponseWriter, kind string, item any, err error) {
	w.Header().Set("Cache-Control", "private, no-store")
	switch {
	case err == nil:
		wire.WriteJSON(w, http.StatusOK, item)
	case recordReadError(err) == ErrReadNotFound:
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found", kind+" not found")
	default:
		writeInspectorUnavailable(w)
	}
}

func writeInspectorUnavailable(w http.ResponseWriter) {
	wire.WriteOpenAIError(w, http.StatusServiceUnavailable, "unavailable", "jobs source is unavailable")
}

// Inspect serves the owner-wide Web view after the host checks owner access.
// Only the Web host can validate a local run's session link.
func (s *HTTP) Inspect(w http.ResponseWriter, r *http.Request, sessionID func(context.Context, string) string) {
	query, err := parseInspectorQuery(r.URL.RawQuery)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	source := NewReader(s.jobsV2)
	if source == nil {
		writeInspectorUnavailable(w)
		return
	}
	result, err := source.inspect(r.Context(), query, sessionID)
	switch {
	case errors.Is(err, ErrReadNotFound):
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found", "jobs record not found")
	case err != nil:
		writeInspectorUnavailable(w)
	default:
		wire.WriteJSON(w, http.StatusOK, result)
	}
}

type InspectorJobsPage struct {
	Items []InspectorJob `json:"items"`
	Total int            `json:"total"`
}

type InspectorRunsPage struct {
	Items []InspectorRunSummary `json:"items"`
	Total int                   `json:"total"`
}

func (source *Reader) inspect(ctx context.Context, q inspectorQuery, sessionID func(context.Context, string) string) (any, error) {
	switch q.Op {
	case "list":
		items, total, err := source.inspectJobs(ctx, q.Limit, q.Offset)
		return InspectorJobsPage{Items: items, Total: total}, err
	case "read":
		return source.inspectJob(ctx, q.ID)
	case "runs":
		items, total, err := source.inspectRuns(ctx, q.JobID, q.Limit, q.Offset)
		return InspectorRunsPage{Items: items, Total: total}, err
	case "run":
		run, err := source.inspectRun(ctx, q.ID)
		if err == nil {
			run.SessionID = sessionID(ctx, run.SessionID)
		}
		return run, err
	default:
		return nil, errors.New("unknown jobs operation")
	}
}

type inspectorQuery struct {
	Op, ID, JobID string
	Limit, Offset int
}

func parseInspectorQuery(raw string) (inspectorQuery, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return inspectorQuery{}, errors.New("invalid query")
	}
	q := inspectorQuery{Op: values.Get("op"), ID: values.Get("id"), JobID: values.Get("job_id"), Limit: 50}
	switch q.Op {
	case "read", "run":
		if !ValidReadID(q.ID) || !onlyJobsParams(values, "op", "id") {
			return q, errors.New("expected a valid id")
		}
	case "list", "runs":
		allowed := []string{"op", "limit", "offset"}
		if q.Op == "runs" {
			allowed = append(allowed, "job_id")
			if values.Has("job_id") && !ValidReadID(q.JobID) {
				return q, errors.New("expected a valid job_id")
			}
		}
		if !onlyJobsParams(values, allowed...) {
			return q, errors.New("invalid list parameters")
		}
		if values.Has("limit") {
			q.Limit, err = strconv.Atoi(values.Get("limit"))
			if err != nil || q.Limit < 1 || q.Limit > 200 {
				return q, errors.New("limit must be an integer from 1 to 200")
			}
		}
		if values.Has("offset") {
			q.Offset, err = strconv.Atoi(values.Get("offset"))
			if err != nil || q.Offset < 0 {
				return q, errors.New("offset must be a nonnegative integer")
			}
		}
	default:
		return q, errors.New("unknown jobs operation")
	}
	return q, nil
}

func onlyJobsParams(values url.Values, allowed ...string) bool {
	for key, params := range values {
		if len(params) != 1 {
			return false
		}
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}
