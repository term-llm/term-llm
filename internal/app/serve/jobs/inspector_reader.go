package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// Even a fully escaped 64 KiB prefix for each of the four output fields fits
// (6 JSON bytes per source byte). The page budget also fits projected metadata
// for 200 records; on older servers this bounds raw configs and error strings.
const inspectorRunBudget = 2 << 20
const inspectorPageBudget = 12 << 20

const inspectorView = "view=inspector"

func (s *Reader) inspectJobs(ctx context.Context, limit, offset int) ([]InspectorJob, int, error) {
	if s.Local() {
		jobs, total, err := s.local.listJobs(limit, offset, inspectorJobColumns, inspectorSummaryColumns)
		return inspectorJobs(jobs), total, err
	}
	jobs, total, err := readRemotePage[remoteInspectorJob](ctx, s, "/v2/jobs?"+inspectorView+"&"+pageQuery(limit, offset), inspectorPageBudget, limit)
	items := make([]InspectorJob, 0, len(jobs))
	for _, job := range jobs {
		if !ValidReadID(job.ID) || job.RunnerType == "" || job.TriggerType == "" {
			return nil, 0, errors.New("invalid jobs record")
		}
		items = append(items, job.projection())
	}
	return items, total, err
}

func (s *Reader) inspectJob(ctx context.Context, id string) (InspectorJob, error) {
	if s.Local() {
		job, err := s.local.getJob(id, inspectorJobColumns, inspectorSummaryColumns)
		return inspectJob(job), recordReadError(err)
	}
	var job remoteInspectorJob
	err := s.getJSON(ctx, "/v2/jobs/"+url.PathEscape(id)+"?"+inspectorView, inspectorPageBudget, &job)
	if err != nil {
		return InspectorJob{}, recordReadError(err)
	}
	if job.ID != id || job.RunnerType == "" || job.TriggerType == "" {
		return InspectorJob{}, errors.New("invalid jobs record")
	}
	return job.projection(), nil
}

// Older v2 servers ignore view=inspector, so extract the same allowlist from
// their native job JSON. Never forward the legacy fields to the browser.
type remoteInspectorJob struct {
	InspectorJob
	RunnerConfig     json.RawMessage `json:"runner_config"`
	TriggerConfig    json.RawMessage `json:"trigger_config"`
	ScheduleTimezone string          `json:"schedule_timezone"`
}

func (job remoteInspectorJob) projection() InspectorJob {
	item := job.InspectorJob
	if !item.Enabled {
		item.NextRunAt = nil
	}
	item.Name = inspectorMetadata(item.Name)
	item.Agent = inspectorMetadata(item.Agent)
	item.Timezone = inspectorMetadata(item.Timezone)
	item.CronExpression = inspectorMetadata(item.CronExpression)
	item.RunAt = inspectorMetadata(item.RunAt)
	if len(job.RunnerConfig) != 0 || len(job.TriggerConfig) != 0 {
		item.readLegacyConfig(job.RunnerConfig, job.TriggerConfig, job.ScheduleTimezone)
	}
	if item.LastRun != nil {
		if item.LastRun.matches("", item.ID) {
			item.LastRun.boundMetadata()
		} else {
			item.LastRun = nil
		}
	}
	return item
}

func (s *Reader) inspectRuns(ctx context.Context, jobID string, limit, offset int) ([]InspectorRunSummary, int, error) {
	if s.Local() {
		runs, total, err := s.local.listRuns(jobID, limit, offset, inspectorSummaryColumns)
		return inspectorRuns(runs), total, err
	}
	path := "/v2/runs?summary=true&" + inspectorView + "&" + pageQuery(limit, offset)
	if jobID != "" {
		path += "&job_id=" + url.QueryEscape(jobID)
	}
	items, total, err := readRemotePage[InspectorRunSummary](ctx, s, path, inspectorPageBudget, limit)
	for i := range items {
		if !items[i].matches("", jobID) {
			return nil, 0, errors.New("invalid jobs run summary")
		}
		items[i].boundMetadata()
	}
	return items, total, err
}

func (s *Reader) inspectRun(ctx context.Context, id string) (InspectorRun, error) {
	if s.Local() {
		run, err := s.local.getInspectorRun(id)
		item := inspectRun(run)
		item.SessionID = run.SessionID
		return item, recordReadError(err)
	}
	path := "/v2/runs/" + url.PathEscape(id) + "?" + inspectorView
	var item InspectorRun
	err := s.getJSON(ctx, path, inspectorRunBudget, &item)
	if err == nil {
		if !item.matches(id, "") {
			return InspectorRun{}, errors.New("invalid jobs run record")
		}
		item.SessionID = "" // A remote identity may collide with an unrelated local session.
		item.boundMetadata()
		item.boundOutput()
		return item, nil
	}
	if !errors.Is(err, errReadTooLarge) && !errors.Is(err, readStatusError(http.StatusRequestEntityTooLarge)) {
		return InspectorRun{}, recordReadError(err)
	}
	// Large legacy responses may be dominated by output or thinking. Recover
	// the independently fetched summary, never a partially decoded detail.
	var summary InspectorRunSummary
	if err := s.getJSON(ctx, path+"&summary=true", inspectorPageBudget, &summary); err != nil {
		return InspectorRun{}, recordReadError(err)
	}
	if !summary.matches(id, "") {
		return InspectorRun{}, errors.New("invalid jobs run summary")
	}
	summary.boundMetadata()
	return InspectorRun{InspectorRunSummary: summary, OutputUnavailable: true}, nil
}

func (r InspectorRunSummary) matches(id, jobID string) bool {
	return ValidReadID(r.ID) && ValidReadID(r.JobID) && r.Status != "" &&
		(id == "" || r.ID == id) && (jobID == "" || r.JobID == jobID)
}

func inspectorJobs(jobs []Job) []InspectorJob {
	items := make([]InspectorJob, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, inspectJob(job))
	}
	return items
}

func inspectorRuns(runs []Run) []InspectorRunSummary {
	items := make([]InspectorRunSummary, 0, len(runs))
	for _, run := range runs {
		items = append(items, inspectRunSummary(run))
	}
	return items
}

// Read only bounded byte prefixes; don't pull thinking or arbitrarily large
// output into Go when the inspector needs just a small preview.
func (m *Manager) getInspectorRun(id string) (Run, error) {
	const preview = inspectorOutputBytes + 1
	row := m.db.QueryRow(`SELECT id, job_id, attempt, trigger, scheduled_for, status, worker_id, session_id, started_at, finished_at, exit_code,
		substr(CAST(error AS BLOB), 1, ?1), substr(CAST(stdout AS BLOB), 1, ?1), substr(CAST(stderr AS BLOB), 1, ?1), NULL,
		substr(CAST(response AS BLOB), 1, ?1), exit_reason, truncated, turn_count, input_tokens, output_tokens, created_at, updated_at
		FROM job_runs_v2 WHERE id = ?2`, preview, id)
	return scanRunV2(row)
}
