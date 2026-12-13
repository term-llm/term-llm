import type { AppStore } from '../stores/app-store';
import type {
  ExtensionJob,
  ExtensionJobRun,
  ExtensionJobRunsPage,
  ExtensionJobRunSummary,
  ExtensionJobsPage,
} from './generated/types';

interface PageOptions {
  limit?: number;
  offset?: number;
}

interface RunOptions extends PageOptions {
  jobId?: string;
}

// Keep the v2 scheduler wire vocabulary in the client. Extensions use the same
// camelCase names for arguments, schedules, nested lastRun and run details.
function summary(run: ExtensionJobRunSummary) {
  return {
    id: run.id,
    jobId: run.job_id,
    attempt: run.attempt,
    trigger: run.trigger,
    scheduledFor: run.scheduled_for,
    status: run.status,
    startedAt: run.started_at,
    finishedAt: run.finished_at,
    exitCode: run.exit_code,
    exitReason: run.exit_reason,
    truncated: run.truncated,
    turnCount: run.turn_count,
    inputTokens: run.input_tokens,
    outputTokens: run.output_tokens,
    createdAt: run.created_at,
    updatedAt: run.updated_at,
  };
}

function schedule(job: ExtensionJob) {
  return {
    id: job.id,
    name: job.name,
    enabled: job.enabled,
    runnerType: job.runner_type,
    agent: job.agent,
    triggerType: job.trigger_type,
    cronExpression: job.cron_expression,
    runAt: job.run_at,
    timezone: job.timezone,
    nextRunAt: job.next_run_at,
    lastRun: job.last_run && summary(job.last_run),
  };
}

function detail(run: ExtensionJobRun) {
  return {
    ...summary(run),
    response: run.response,
    stdout: run.stdout,
    stderr: run.stderr,
    error: run.error,
    outputTruncated: run.output_truncated,
    outputUnavailable: run.output_unavailable,
    sessionId: run.session_id,
  };
}

/** Owner-wide, read-only job inspection. Fetch output explicitly with run(). */
export type ExtensionJobs = ReturnType<typeof extensionJobs>;

function pageQuery({ limit, offset }: PageOptions) {
  return { limit: limit?.toString(), offset: offset?.toString() };
}

export function extensionJobs(store: AppStore) {
  function request<T>(op: string, args: Record<string, string | undefined> = {}): Promise<T> {
    const query = new URLSearchParams({ op });
    for (const [name, value] of Object.entries(args)) {
      if (value !== undefined) query.set(name, value);
    }
    return store.api.json<T>(
      `/admin/jobs?${query}`,
      {
        method: 'GET',
        redirect: 'error',
        cache: 'no-store',
        signal: store.serverEventCoordinator.signal,
      },
      { policy: 'safe-read', auth: 'session', retries: 0 },
    );
  }

  return Object.freeze({
    async list(options: PageOptions = {}) {
      const { items, total } = await request<ExtensionJobsPage>('list', pageQuery(options));
      return { items: (items ?? []).map(schedule), total };
    },
    async read(id: string) {
      return schedule(await request<ExtensionJob>('read', { id }));
    },
    async runs({ jobId, ...options }: RunOptions = {}) {
      const { items, total } = await request<ExtensionJobRunsPage>('runs', {
        ...pageQuery(options),
        job_id: jobId,
      });
      return { items: (items ?? []).map(summary), total };
    },
    async run(id: string) {
      return detail(await request<ExtensionJobRun>('run', { id }));
    },
  });
}
