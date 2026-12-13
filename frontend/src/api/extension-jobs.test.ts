import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { testConfig } from '../stores/store-test-fixtures';
import { APIError } from './client';
import { extensionJobs } from './extension-jobs';

let store: AppStore;
beforeEach(() => {
  localStorage.clear();
  store = new AppStore({ ...testConfig, prefix: '/mounted' });
});
afterEach(() => {
  store.dispose();
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

describe('extension jobs', () => {
  it('exposes a frozen inspector without a database grant and fetches output only on demand', async () => {
    document.body.innerHTML = '<main id="root"></main><div id="extension-mount"></div>';
    const attempt = { id: 'run_b', job_id: 'job_a', status: 'failed', exit_code: 9 };
    const schedule = { id: 'job_a', runner_type: 'program', last_run: attempt };
    const jobs = { items: [schedule], total: 2 };
    const runs = { items: [attempt], total: 1 };
    const detail = {
      ...attempt,
      error: 'fixture output',
      output_truncated: false,
      output_unavailable: false,
      session_id: 'chat-1',
    };
    const request = vi
      .spyOn(store.api, 'json')
      .mockResolvedValueOnce(jobs)
      .mockResolvedValueOnce(schedule)
      .mockResolvedValueOnce(runs)
      .mockResolvedValueOnce(detail);

    const ui = extensionHost(store, 'inspector');
    expect(ui.db).toBeUndefined();
    expect(Object.keys(ui.jobs)).toEqual(['list', 'read', 'runs', 'run']);
    expect(Object.isFrozen(ui.jobs)).toBe(true);
    expect(request).not.toHaveBeenCalled();
    const run = { id: 'run_b', jobId: 'job_a', status: 'failed', exitCode: 9 };
    const job = { id: 'job_a', runnerType: 'program', lastRun: run };
    expect(await ui.jobs.list({ limit: 1, offset: 0 })).toEqual({ items: [job], total: 2 });
    expect(await ui.jobs.read('job_a')).toEqual(job);
    expect(await ui.jobs.runs({ jobId: 'job_a', limit: 10 })).toEqual({ items: [run], total: 1 });
    expect(request).toHaveBeenCalledTimes(3);
    expect(await ui.jobs.run('run_b')).toEqual({
      ...run,
      error: 'fixture output',
      outputTruncated: false,
      outputUnavailable: false,
      sessionId: 'chat-1',
    });
    expect(request.mock.calls.map(([path]) => path)).toEqual([
      '/admin/jobs?op=list&limit=1&offset=0',
      '/admin/jobs?op=read&id=job_a',
      '/admin/jobs?op=runs&limit=10&job_id=job_a',
      '/admin/jobs?op=run&id=run_b',
    ]);
    for (const [, init, controls] of request.mock.calls) {
      expect(init).toEqual({
        method: 'GET',
        cache: 'no-store',
        redirect: 'error',
        signal: store.serverEventCoordinator.signal,
      });
      expect(controls).toEqual({ policy: 'safe-read', auth: 'session', retries: 0 });
    }
  });

  it('uses the mounted Web endpoint, encodes selectors, and surfaces failure statuses', async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(Response.json({ items: [], total: 0 }))
      .mockResolvedValueOnce(Response.json({ items: [], total: 0 }))
      .mockResolvedValueOnce(
        Response.json({ error: { type: 'not_found', message: 'not found' } }, { status: 404 }),
      )
      .mockResolvedValueOnce(
        Response.json({ error: { type: 'unavailable', message: 'unavailable' } }, { status: 503 }),
      );
    vi.stubGlobal('fetch', fetch);
    const api = extensionJobs(store);
    expect(await api.list()).toEqual({ items: [], total: 0 });
    expect(await api.runs()).toEqual({ items: [], total: 0 });
    await expect(api.run('a&op=read')).rejects.toMatchObject<Partial<APIError>>({
      status: 404,
      type: 'not_found',
    });
    await expect(api.list()).rejects.toMatchObject<Partial<APIError>>({
      status: 503,
      type: 'unavailable',
    });
    expect(fetch.mock.calls.map(([path]) => String(path))).toEqual([
      '/mounted/admin/jobs?op=list',
      '/mounted/admin/jobs?op=runs',
      '/mounted/admin/jobs?op=run&id=a%26op%3Dread',
      '/mounted/admin/jobs?op=list',
    ]);
  });
});
