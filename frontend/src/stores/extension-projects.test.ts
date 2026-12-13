import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { sanitizeSession } from '../domain/transcript';
import { AppStore } from './app-store';
import { extensionHost } from './extension-host';
import { deferred, testConfig } from './store-test-fixtures';

let store: AppStore;
const project = { id: 'p1', name: 'One' };
const options = { projectId: project.id, agent: 'reviewer' };
const created = { id: 's2', number: 23, project_id: project.id, agent: 'reviewer' };

function setup(config = { ...testConfig, agentNames: ['developer', 'reviewer'] }) {
  store = new AppStore(config);
  store.projectsEnabled.value = true;
  store.projects.value = [project];
  store.endpoints.createBlankSession = vi.fn(async () => ({ session: created }));
  store.endpoints.selectedSession = vi.fn(async () => ({ selected_session: created }));
  store.endpoints.sessionState = vi.fn(async () => ({}));
  store.endpoints.skills = vi.fn(async () => ({ skills: [] }));
  store.endpoints.tree = vi.fn(async () => ({}));
  return extensionHost(store, 'example');
}

beforeEach(() => {
  localStorage.clear();
  history.replaceState(null, '', '/ui/');
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
});
afterEach(() => store.dispose());

describe('extension session actions', () => {
  it('creates a durable bookmark without taking over a draft, then opens it before sidebar sync', async () => {
    const ui = setup();
    expect(ui.agents.list()).toEqual(['developer', 'reviewer']);
    expect(Object.isFrozen(ui.agents.list())).toBe(true);
    store.newChat(false, project.id);
    store.setAgentChoice({ kind: 'agent', name: 'developer' });
    store.prompt.value = 'Work in progress';
    store.sidebarOpen.value = true;
    const id = await ui.sessions.create(options);
    expect(id).toBe('s2');
    expect(store.endpoints.createBlankSession).toHaveBeenCalledExactlyOnceWith({
      project_id: 'p1',
      agent: 'reviewer',
    });
    expect(location.pathname).toBe('/ui/');
    expect(store.prompt.value).toBe('Work in progress');
    expect(store.sessions.value).toEqual([]);
    expect(store.sidebarOpen.value).toBe(true);
    expect(await ui.sessions.open(id)).toBe('opened');
    expect(store.sidebarOpen.value).toBe(false);
    expect(store.activeSession.value).toMatchObject({ id, projectId: 'p1', agent: 'reviewer' });
    expect(location.pathname).toBe('/ui/chat/23');
    expect(store.prompt.value).toBe('');
    store.newChat(false, project.id);
    expect(store.prompt.value).toBe('Work in progress');
    expect(store.effectiveAgent.value).toBe('developer');
  });

  it.each([
    [true, { no_project: true }],
    [false, { use_default_workspace: true }],
  ])('can create outside projects (project mode enabled: %s)', async (enabled, workspace) => {
    const { sessions } = setup();
    store.newChat(false, project.id);
    store.setAgentChoice({ kind: 'agent', name: 'developer' });
    store.prompt.value = 'Unsent';
    store.projectsEnabled.value = enabled;
    const create = vi.mocked(store.endpoints.createBlankSession);
    create.mockResolvedValueOnce({ session: { id: 's2', agent: 'reviewer' } });
    await expect(sessions.create({ agent: 'reviewer' })).resolves.toBe('s2');
    expect(create).toHaveBeenCalledExactlyOnceWith({ agent: 'reviewer', ...workspace });
    expect(store.prompt.value).toBe('Unsent');
    expect(store.effectiveAgent.value).toBe('developer');
    expect(store.activeProjectId.value).toBe(project.id);
    await expect(sessions.create({ agent: 'reviewer' })).rejects.toThrow(/s2.*binding/);
  });

  it('rejects unavailable projects and agents instead of silently changing the binding', async () => {
    const { sessions } = setup();
    await expect(sessions.create({ ...options, agent: 'unknown' })).rejects.toThrow('Agent');
    for (const entry of [
      { ...project, archived: true },
      { ...project, available: false },
      { id: 'other', name: 'Other' },
    ]) {
      store.projects.value = [entry];
      await expect(sessions.create(options)).rejects.toThrow('Project');
    }
    store.projects.value = [project];
    store.projectsEnabled.value = false;
    await expect(sessions.create(options)).rejects.toThrow('Project');
    expect(store.endpoints.createBlankSession).not.toHaveBeenCalled();
  });

  it('does not retry an uncertain creation or navigate on a mismatched binding', async () => {
    const { sessions } = setup();
    const create = vi.mocked(store.endpoints.createBlankSession);
    create.mockRejectedValueOnce(new Error('offline'));
    await expect(sessions.create(options)).rejects.toThrow('offline');
    expect(create).toHaveBeenCalledTimes(1);
    create.mockResolvedValueOnce({ session: { ...created, agent: 'other' } });
    await expect(sessions.create(options)).rejects.toThrow(/s2.*binding/);
    expect(store.endpoints.selectedSession).not.toHaveBeenCalled();
  });

  it('does not offer selectable agents on a pinned host', async () => {
    const ui = setup({ ...testConfig, agentName: 'fixed', agentNames: [] });
    expect(ui.agents.list()).toEqual([]);
    await expect(ui.sessions.create(options)).rejects.toThrow('Agent');
    expect(store.endpoints.createBlankSession).not.toHaveBeenCalled();
  });

  it('distinguishes missing bookmarks from lookup errors and never creates on a miss', async () => {
    const { sessions } = setup();
    store.prompt.value = 'Unsent';
    store.endpoints.selectedSession = vi
      .fn()
      .mockResolvedValueOnce({ selected_session: null })
      .mockRejectedValueOnce(new Error('offline'));
    expect(await sessions.open('  gone  ')).toBe('missing');
    expect(store.endpoints.selectedSession).toHaveBeenCalledWith('gone');
    expect(location.pathname).toBe('/ui/');
    await expect(sessions.open('s2')).rejects.toThrow('offline');
    expect(store.prompt.value).toBe('Unsent');
    expect(store.endpoints.createBlankSession).not.toHaveBeenCalled();
  });

  it('never lets an older lookup displace newer extension or native navigation', async () => {
    const ui = setup();
    const other = extensionHost(store, 'second');
    const slow = deferred<Record<string, unknown>>();
    const latest = deferred<Record<string, unknown>>();
    vi.mocked(store.endpoints.selectedSession)
      .mockReturnValueOnce(slow.promise)
      .mockReturnValueOnce(latest.promise);
    const first = ui.sessions.open('old');
    const second = other.sessions.open('s2');
    // The old result arrives first, before native navigation advanced its epoch.
    slow.resolve({ selected_session: { id: 'old' } });
    expect(await first).toBe('superseded');
    latest.resolve({ selected_session: created });
    expect(await second).toBe('opened');
    expect(store.activeSessionId.value).toBe('s2');
    const next = ui.sessions.open('s2');
    store.newChat();
    expect(await next).toBe('superseded');
    expect(store.draftActive.value).toBe(true);
  });
});

describe('extension titles', () => {
  it('ignores missing snapshots and never refreshes non-Web, non-chat or child sessions', async () => {
    const { sessions } = setup();
    const watch = vi.fn();
    const stop = sessions.watchTitle('s2', watch);
    expect(await sessions.refreshTitle(null)).toBe(false);
    for (const field of [{ origin: 'cli' }, { mode: 'ask' }, { parent_session_id: 'parent' }]) {
      store.sessions.value = [
        sanitizeSession({
          ...created,
          short_title: 'Existing',
          title_generated: true,
          attention_response_id: 'r',
          attention_outcome: 'completed',
          ...field,
        }),
      ];
      expect(watch.mock.lastCall![0]).toMatchObject({ title: 'Existing', responseId: '' });
    }
    stop();
  });

  it('isolates broken extension watchers from native store changes', async () => {
    const { sessions } = setup();
    const report = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    try {
      const stop = sessions.watchTitle('s2', (row) => {
        if (row) throw new Error('broken watcher');
      });
      store.sessions.value = [sanitizeSession(created)];
      await Promise.resolve();
      expect(report).toHaveBeenCalledWith(expect.any(Error));
      stop();
    } finally {
      report.mockRestore();
    }
  });

  it('tracks generated titles and remote names from status alone, not prompt previews', async () => {
    const { sessions } = setup();
    store.sessions.value = [sanitizeSession(created)];
    const watch = vi.fn();
    const stop = sessions.watchTitle('s2', watch);
    const refresh = () => (store as unknown as { refreshStatus(): Promise<void> }).refreshStatus();
    for (const [title, name, generated, expected] of [
      ['Train times', '', true, 'Train times'],
      ['Mine', 'Mine', false, 'Mine'],
      ['Prompt preview', '', false, ''],
    ] as const) {
      store.endpoints.sessionStatus = vi.fn(async () => ({
        sessions: [{ id: 's2', short_title: title, name, title_generated: generated }],
      }));
      await refresh();
      expect(watch.mock.lastCall![0].title).toBe(expected);
    }
    stop();
  });

  it('passes a bounded context and independent cadence, without changing the snapshot', async () => {
    const { sessions } = setup();
    const request = vi.spyOn(store.api, 'json').mockResolvedValue({ updated: false });
    const snapshot = Object.freeze({
      id: 's2',
      ...options,
      title: 'Existing title',
      responseId: 'resp_2',
    });
    expect(
      await sessions.refreshTitle(snapshot, { lookbackHours: 5, maxTurns: 10, minNewTurns: 2 }),
    ).toBe(false);
    expect(request).toHaveBeenCalledOnce();
    expect(JSON.parse(String(request.mock.calls[0][1]?.body))).toEqual({
      response_id: 'resp_2',
      agent: 'reviewer',
      project_id: 'p1',
      lookback_hours: 5,
      max_turns: 10,
      min_new_turns: 2,
    });
  });

  it('publishes saved titles and completed response identities without exposing previews, drafts or transcripts', async () => {
    const { sessions } = setup();
    const watch = vi.fn();
    const stop = sessions.watchTitle('s2', watch);
    expect(watch).toHaveBeenCalledWith(null);
    const row = {
      ...created,
      short_title: 'First message preview',
      attention_response_id: 'resp_1',
      attention_outcome: 'completed',
    };
    store.sessions.value = [sanitizeSession(row)];
    expect(watch).toHaveBeenLastCalledWith({ id: 's2', ...options, title: '', responseId: '' });
    store.sessions.value = [
      sanitizeSession({ ...row, short_title: 'Museum hours', title_generated: true }),
    ];
    const snapshot = watch.mock.lastCall![0];
    expect(snapshot).toEqual({ id: 's2', ...options, title: 'Museum hours', responseId: 'resp_1' });
    expect(Object.isFrozen(snapshot)).toBe(true);
    store.sessionStore.patch('s2', { pinned: true });
    expect(watch).toHaveBeenCalledTimes(3);
    const request = vi.spyOn(store.api, 'json').mockResolvedValue({ updated: true });
    expect(await sessions.refreshTitle(snapshot)).toBe(true);
    expect(request).toHaveBeenCalledExactlyOnceWith(
      '/v1/sessions/s2/title/refresh',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ response_id: 'resp_1', agent: 'reviewer', project_id: 'p1' }),
      }),
      { policy: 'mutation', auth: 'session' },
    );
    store.sessionStore.patch('s2', { activeRun: true });
    expect(watch.mock.lastCall![0].responseId).toBe('');
    store.sessionStore.patch('s2', { activeRun: false, attentionOutcome: 'failed' });
    expect(watch.mock.lastCall![0].responseId).toBe('');
    store.sessionStore.patch('s2', { name: 'Personal', attentionOutcome: 'completed' });
    expect(watch).toHaveBeenLastCalledWith({
      id: 's2',
      ...options,
      title: 'Personal',
      responseId: '',
    });
    expect(await sessions.refreshTitle(watch.mock.lastCall![0])).toBe(false);
    expect(request).toHaveBeenCalledTimes(1);
    store.sessionStore.patch('s2', { archived: true });
    expect(watch).toHaveBeenLastCalledWith(null);
    stop();
    store.sessionStore.patch('s2', { archived: false });
    expect(watch).toHaveBeenLastCalledWith(null);
  });
});
