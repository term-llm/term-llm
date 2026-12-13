package jobs

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

const inspectorOutputBytes = 64 << 10

// InspectorJob exposes schedule metadata, never raw trigger or runner config.
type InspectorJob struct {
	ID             string               `json:"id"`
	Name           string               `json:"name"`
	Enabled        bool                 `json:"enabled"`
	RunnerType     RunnerType           `json:"runner_type"`
	Agent          string               `json:"agent,omitempty"`
	TriggerType    TriggerType          `json:"trigger_type"`
	CronExpression string               `json:"cron_expression,omitempty"`
	RunAt          string               `json:"run_at,omitempty"`
	Timezone       string               `json:"timezone,omitempty"`
	NextRunAt      *time.Time           `json:"next_run_at,omitempty"`
	LastRun        *InspectorRunSummary `json:"last_run,omitempty"`
}

// InspectorRunSummary contains no output, even on failure.
type InspectorRunSummary struct {
	ID           string     `json:"id"`
	JobID        string     `json:"job_id"`
	Attempt      int        `json:"attempt"`
	Trigger      string     `json:"trigger"`
	ScheduledFor time.Time  `json:"scheduled_for"`
	Status       RunStatus  `json:"status"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	ExitReason   string     `json:"exit_reason,omitempty"`
	Truncated    bool       `json:"truncated"` // truncation during execution/capture
	TurnCount    int        `json:"turn_count,omitempty"`
	InputTokens  int        `json:"input_tokens,omitempty"`
	OutputTokens int        `json:"output_tokens,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// InspectorRun adds only explicitly requested, bounded output for one attempt.
type InspectorRun struct {
	InspectorRunSummary
	Response          string `json:"response,omitempty"`
	Stdout            string `json:"stdout,omitempty"`
	Stderr            string `json:"stderr,omitempty"`
	Error             string `json:"error,omitempty"`
	OutputTruncated   bool   `json:"output_truncated"`
	OutputUnavailable bool   `json:"output_unavailable"`
	SessionID         string `json:"session_id,omitempty"` // local candidate; the Web host checks navigability
}

func inspectJob(job Job) InspectorJob {
	item := InspectorJob{
		ID: job.ID, Name: inspectorMetadata(job.Name), Enabled: job.Enabled,
		RunnerType: job.RunnerType, TriggerType: job.TriggerType,
	}
	if item.Enabled {
		item.NextRunAt = job.NextRunAt
	}
	item.readLegacyConfig(job.RunnerConfig, job.TriggerConfig, job.ScheduleTimezone)
	if job.LastRun != nil && job.LastRun.JobID == job.ID && ValidReadID(job.LastRun.ID) {
		lastRun := inspectRunSummary(*job.LastRun)
		item.LastRun = &lastRun
	}
	return item
}

func (item *InspectorJob) readLegacyConfig(runner, trigger json.RawMessage, scheduleTimezone string) {
	if item.RunnerType == RunnerLLM {
		var config struct {
			AgentName string `json:"agent_name"`
		}
		_ = json.Unmarshal(runner, &config)
		item.Agent = inspectorMetadata(config.AgentName)
	}
	var config TriggerConfig
	_ = json.Unmarshal(trigger, &config)
	item.Timezone = inspectorMetadata(scheduleTimezone)
	switch item.TriggerType {
	case TriggerCron:
		item.CronExpression = inspectorMetadata(config.Expression)
		item.Timezone = inspectorMetadata(EffectiveCronTimezone(config.Timezone, scheduleTimezone))
	case TriggerOnce:
		item.RunAt = inspectorMetadata(config.RunAt)
	}
}

func inspectRunSummary(run Run) InspectorRunSummary {
	item := InspectorRunSummary{
		ID: run.ID, JobID: run.JobID, Attempt: run.Attempt, Trigger: run.Trigger,
		ScheduledFor: run.ScheduledFor, Status: run.Status,
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, ExitCode: run.ExitCode,
		ExitReason: run.ExitReason, Truncated: run.Truncated, TurnCount: run.TurnCount,
		InputTokens: run.InputTokens, OutputTokens: run.OutputTokens, CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt,
	}
	item.boundMetadata()
	return item
}

func (r *InspectorRunSummary) boundMetadata() {
	r.Trigger = inspectorMetadata(r.Trigger)
	r.Status = RunStatus(inspectorMetadata(string(r.Status)))
	r.ExitReason = inspectorMetadata(r.ExitReason)
}

func inspectRun(run Run) InspectorRun {
	item := InspectorRun{
		InspectorRunSummary: inspectRunSummary(run),
		Response:            run.Response, Stdout: run.Stdout, Stderr: run.Stderr, Error: run.Error,
	}
	item.boundOutput()
	return item
}

func (r *InspectorRun) boundOutput() {
	for _, field := range []*string{&r.Response, &r.Stdout, &r.Stderr, &r.Error} {
		value, clipped := inspectorText(*field, inspectorOutputBytes)
		*field = value
		r.OutputTruncated = r.OutputTruncated || clipped
	}
}

func inspectorMetadata(s string) string {
	text, _ := inspectorText(s, 1024)
	return text
}

func inspectorText(s string, limit int) (string, bool) {
	// Repair invalid bytes only within the bounded prefix, then account for any
	// growth from replacement characters. Leave a complete UTF-8 string on wire.
	clipped := len(s) > limit
	s = strings.ToValidUTF8(cutUTF8(s, limit), "\uFFFD")
	return cutUTF8(s, limit), clipped || len(s) > limit
}

func cutUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(s[limit]); back++ {
		limit--
	}
	return s[:limit]
}

// These projections share the v2 row scanners but never materialize arbitrary
// runner data or error text while browsing summaries. Keep the NULL aliases
// for the latest-run subquery, which selects the original summary columns.
const inspectorSummaryColumns = `id, job_id, attempt, trigger, scheduled_for, status,
	NULL AS worker_id, NULL AS session_id, started_at, finished_at, exit_code, NULL AS error,
	exit_reason, truncated, turn_count, input_tokens, output_tokens, created_at, updated_at`

const inspectorJobColumns = `id, name, enabled, runner_type,
	CASE WHEN runner_type = 'llm' AND json_valid(runner_config) THEN
		(SELECT json_group_object('agent_name', substr(value, 1, 1024) ORDER BY id)
		 FROM json_each(runner_config) WHERE lower(key) = 'agent_name' AND type = 'text')
	ELSE '{}' END AS runner_config,
	trigger_type,
	CASE WHEN json_valid(trigger_config) THEN
		(SELECT json_group_object(lower(key), substr(value, 1, 1024) ORDER BY id)
		 FROM json_each(trigger_config) WHERE lower(key) IN ('expression', 'timezone', 'run_at') AND type = 'text')
	ELSE '{}' END AS trigger_config,
	schedule_timezone, '' AS concurrency_policy, 0 AS max_concurrent_runs, NULL AS retry_policy,
	0 AS timeout_seconds, '' AS misfire_policy, NULL AS labels, next_run_at, created_at, updated_at`

func (m *Manager) getInspectorSummary(id string) (Run, error) {
	row := m.db.QueryRow(`SELECT `+inspectorSummaryColumns+` FROM job_runs_v2 WHERE id = ?`, id)
	return scanRunSummaryV2(row)
}
