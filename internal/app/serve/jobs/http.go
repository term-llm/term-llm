package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// Host supplies configuration validation and runtime-owned notification delivery.
type Host interface {
	ValidateJobAgent(string) error
	NotifyQueuedAgentWeb(context.Context, string, string, string, core.JobNotificationProvenance) error
	NotifyQueuedAgentTelegram(context.Context, int64, string) error
}

// HTTP serves the jobs-v2 API using the scheduler's existing state owner.
type HTTP struct {
	jobsV2 *Manager
	host   Host
}

func NewHTTP(manager *Manager, host Host) HTTP { return HTTP{jobsV2: manager, host: host} }

func (s *HTTP) Jobs(w http.ResponseWriter, r *http.Request) {
	if s.jobsV2 == nil {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.createJob(w, r)
	case http.MethodGet:
		s.listJobs(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
}

func (s *HTTP) JobByID(w http.ResponseWriter, r *http.Request) {
	if s.jobsV2 == nil {
		http.NotFound(w, r)
		return
	}
	prefix := "/v2/jobs/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	jobID := parts[0]

	if len(parts) == 2 && parts[1] == "trigger" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		run, err := s.jobsV2.TriggerJob(jobID)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusAccepted, run)
		return
	}
	if len(parts) == 2 && parts[1] == "pause" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		updated, err := s.jobsV2.UpdateJob(jobID, Job{Enabled: false})
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, updated)
		return
	}
	if len(parts) == 2 && parts[1] == "resume" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		updated, err := s.jobsV2.UpdateJob(jobID, Job{Enabled: true})
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, updated)
		return
	}

	if len(parts) != 1 {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if inspectorRequested(r) {
			job, err := s.jobsV2.getJob(jobID, inspectorJobColumns, inspectorSummaryColumns)
			writeInspectorRecord(w, "job", inspectJob(job), err)
			return
		}
		job, err := s.jobsV2.GetJob(jobID)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusNotFound, "invalid_request_error", "job not found")
			return
		}
		wire.WriteJSON(w, http.StatusOK, job)
	case http.MethodPatch:
		if err := wire.RequireJSONContentType(r); err != nil {
			wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
			return
		}
		var req JobRequest
		if err := wire.DecodeJSONBody(r, &req); err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		job, err := s.jobsV2.UpdateJobPatch(jobID, req)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, job)
	case http.MethodDelete:
		cancelActive := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("cancel_active")), "true")
		if err := s.jobsV2.DeleteJob(jobID, cancelActive); err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, map[string]any{"id": jobID, "deleted": true})
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	}
}

func (s *HTTP) createJob(w http.ResponseWriter, r *http.Request) {
	if err := wire.RequireJSONContentType(r); err != nil {
		wire.WriteOpenAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", err.Error())
		return
	}
	var req JobRequest
	if err := wire.DecodeJSONBody(r, &req); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	jobReq := req.ToJob(true)
	if jobReq.RunnerType == RunnerLLM {
		jobReq.RunnerConfig = sanitizeJobsV2LLMNotifyOriginForRequest(r, jobReq.RunnerConfig)
	}
	if jobReq.RunnerType == RunnerLLM {
		var llmCfg LLMConfig
		_ = json.Unmarshal(jobReq.RunnerConfig, &llmCfg)
		if strings.TrimSpace(llmCfg.AgentName) != "" {
			if err := s.host.ValidateJobAgent(llmCfg.AgentName); err != nil {
				wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
				return
			}
		}
	}

	job, err := s.jobsV2.CreateJob(jobReq)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	wire.WriteJSON(w, http.StatusCreated, job)
}

func (s *HTTP) listJobs(w http.ResponseWriter, r *http.Request) {
	offset, err := wire.NonNegativeIntQuery(r, "offset", 0)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	limit, err := wire.NonNegativeIntQuery(r, "limit", 50)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	inspector := inspectorRequested(r)
	columns, runColumns := jobColumns, RunSummaryColumns
	if inspector {
		w.Header().Set("Cache-Control", "private, no-store")
		columns, runColumns = inspectorJobColumns, inspectorSummaryColumns
	}
	items, total, err := s.jobsV2.listJobs(limit, offset, columns, runColumns)
	if err != nil {
		if inspector {
			writeInspectorUnavailable(w)
		} else {
			wire.WriteOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	var data any = items
	if inspector {
		data = inspectorJobs(items)
	}
	wire.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
		"total":  total,
		"offset": offset,
		"limit":  limit,
	})
}

func (s *HTTP) Runs(w http.ResponseWriter, r *http.Request) {
	if s.jobsV2 == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	offset, err := wire.NonNegativeIntQuery(r, "offset", 0)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	limit, err := wire.NonNegativeIntQuery(r, "limit", 50)
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	var items []Run
	var total int
	inspector := inspectorRequested(r)
	switch {
	case inspector:
		w.Header().Set("Cache-Control", "private, no-store")
		items, total, err = s.jobsV2.listRuns(jobID, limit, offset, inspectorSummaryColumns)
	case queryBool(r, "summary"):
		items, total, err = s.jobsV2.ListRunSummaries(jobID, limit, offset)
	default:
		items, total, err = s.jobsV2.ListRuns(jobID, limit, offset)
	}
	if err != nil {
		if inspector {
			writeInspectorUnavailable(w)
		} else {
			wire.WriteOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
		}
		return
	}
	var data any = items
	if inspector {
		data = inspectorRuns(items)
	}
	wire.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
		"total":  total,
		"offset": offset,
		"limit":  limit,
	})
}

func (s *HTTP) RunByID(w http.ResponseWriter, r *http.Request) {
	if s.jobsV2 == nil {
		http.NotFound(w, r)
		return
	}
	prefix := "/v2/runs/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	runID := parts[0]
	if len(parts) == 2 && parts[1] == "events" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		offset, err := wire.NonNegativeIntQuery(r, "offset", 0)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		limit, err := wire.NonNegativeIntQuery(r, "limit", 200)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		sinceID, err := wire.NonNegativeIntQuery(r, "since_id", 0)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		items, total, err := s.jobsV2.ListRunEvents(runID, int64(sinceID), limit, offset)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, map[string]any{
			"object":   "list",
			"data":     items,
			"total":    total,
			"offset":   offset,
			"limit":    limit,
			"since_id": sinceID,
		})
		return
	}
	if len(parts) == 2 && parts[1] == "cancel" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		run, err := s.jobsV2.CancelRun(runID)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		wire.WriteJSON(w, http.StatusOK, run)
		return
	}
	if len(parts) != 1 {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		wire.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if inspectorRequested(r) {
		s.inspectRunByID(w, r, runID)
		return
	}
	var run Run
	var err error
	if queryBool(r, "summary") {
		run, err = s.jobsV2.GetRunSummary(runID)
	} else {
		run, err = s.jobsV2.GetRun(runID)
	}
	if err != nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "invalid_request_error", "run not found")
		return
	}
	wire.WriteJSON(w, http.StatusOK, run)
}

func queryBool(r *http.Request, key string) bool {
	value := strings.TrimSpace(r.URL.Query().Get(key))
	return strings.EqualFold(value, "1") || strings.EqualFold(value, "true") || strings.EqualFold(value, "yes")
}
