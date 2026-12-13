---
title: "Job runner"
weight: 7
description: "Run the jobs server, define scheduled work, and manage job definitions and runs from the CLI or API."
featured: true
kicker: "Operations"
source_readme_heading: "Job Runner (Serve)"
next:
  label: MCP servers
  url: /guides/mcp-servers/
---
Start the scheduler for recurring, delayed, or manual jobs:

```bash
term-llm serve jobs --port 8080
```

### Jobs V2 API

Definitions:

- `POST /v2/jobs` - create job definition
- `GET /v2/jobs` - list job definitions
- `GET /v2/jobs/:id` - get definition
- `PATCH /v2/jobs/:id` - update definition
- `DELETE /v2/jobs/:id` - delete definition
- `POST /v2/jobs/:id/trigger` - trigger manual run
- `POST /v2/jobs/:id/pause` - disable schedule
- `POST /v2/jobs/:id/resume` - re-enable schedule

Runs:

- `GET /v2/runs` - list runs (optional `job_id`)
- `GET /v2/runs/:id` - get run details
- `GET /v2/runs/:id/events` - get run event timeline
- `POST /v2/runs/:id/cancel` - cancel run

### Jobs CLI

```bash
# Set TOKEN to the bearer token configured for or printed by the jobs server.
export TERM_LLM_JOBS_SERVER=http://127.0.0.1:8080
export TERM_LLM_JOBS_TOKEN="$TOKEN"
term-llm jobs list
term-llm jobs list --all # include completed once-off / finished agent jobs
term-llm jobs active    # active runs across jobs

# Create/update from JSON or YAML
term-llm jobs create --file job.yaml
term-llm jobs update nightly-summary --file update.yaml

# Queue and control execution
term-llm jobs trigger nightly-summary
term-llm jobs pause nightly-summary
term-llm jobs resume nightly-summary
term-llm jobs delete nightly-summary --cancel-active

# Interrogate runs/events
term-llm jobs runs nightly-summary --limit 100
term-llm jobs run get run_abc123
term-llm jobs run events run_abc123
term-llm jobs run cancel run_abc123
```

`jobs runs` (default 50) and `jobs run events` (default 200) accept `--limit` and `--offset`. Set `TERM_LLM_JOBS_SERVER` to the API base: include `/ui` or your custom `--base-path` for `serve web jobs`, but no prefix for `serve jobs`.

`queue_agent` and `wait_for_jobs` use the combined server's API and token automatically, preserving `notify_when_done` for the originating Web session. Otherwise they use `TERM_LLM_JOBS_SERVER` and `TERM_LLM_JOBS_TOKEN`.

### Trigger Types

- `manual`: run only when manually triggered
- `once`: delayed one-off run via `trigger_config.run_at` (RFC3339)
- `cron`: recurring schedule via `trigger_config.expression` + `trigger_config.timezone`

### LLM job persistence and progressive state

Each LLM run persists a chat by default. Set `persist_session: false` to opt out.

Required `runner_config.cwd` is the proposed workspace and shell default (`exec.Cmd.Dir`), not inherited process state or file authority. For unattended non-yolo access, confirm the matching workspace on the persisted root session or remember its exact canonical path in an interactive session first. Otherwise access fails closed. Explicit `read_dir`/`write_dir` and Guardian review do not replace confirmation. Yolo bypasses it without persisting authority.

```json
{
  "runner_type": "llm",
  "runner_config": {
    "agent_name": "developer",
    "instructions": "Do the thing",
    "cwd": "/srv/app",
    "persist_session": false
  }
}
```

You can also provide your own `session_id` when an integration wants a stable external key:

```json
{
  "runner_type": "llm",
  "runner_config": {
    "agent_name": "developer",
    "instructions": "Investigate the failing deploy and summarize it.",
    "cwd": "/srv/app",
    "session_id": "deploy-investigation-2026-03-14"
  }
}
```

### Inspecting partial progressive output

Progressive `update_progress` and `finalize_progress` envelopes are saved while running. Inspect metadata and the latest envelope with `term-llm jobs run get <run-id>` or `GET /v2/runs/:id`. The top-level `session_id` appears on finalization; during a run, decode `response` as JSON for its `session_id`.

If persistence is enabled, use that ID with `term-llm sessions show --json <session-id>` or inspect the sessions DB for the full transcript and tool history. Without `--json`, the CLI previews long messages and omits structured parts.

### Retention

Jobs v2 prunes terminal runs and events after 30 days and keeps at most 1,000 terminal runs per job (oldest dropped first).

### Example: Daily Midnight (Cron)

```json
{
  "name": "nightly-summary",
  "enabled": true,
  "runner_type": "llm",
  "runner_config": {
    "agent_name": "developer",
    "instructions": "Summarize today's changes and write a short report.",
    "cwd": "/srv/app"
  },
  "trigger_type": "cron",
  "trigger_config": {
    "expression": "0 0 * * *",
    "timezone": "America/Los_Angeles"
  },
  "timeout_seconds": 900
}
```

### Example: One-Off Delayed Job

```json
{
  "name": "run-once-at-midnight",
  "enabled": true,
  "runner_type": "program",
  "runner_config": {
    "command": "echo",
    "args": ["hello from delayed run"]
  },
  "trigger_type": "once",
  "trigger_config": {
    "run_at": "2030-01-01T00:00:00Z"
  },
  "timeout_seconds": 60
}
```

Replace the example `run_at` with your intended future RFC3339 timestamp. LLM examples also require an appropriately authorized workspace and configured provider before scheduling.
