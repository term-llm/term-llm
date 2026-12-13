import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readInjectedConfig } from '../app/config';
import { AppStore } from '../stores/app-store';
import { activateExtension, type ExtensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { deferred } from '../stores/store-test-fixtures';
import { extensionDB } from './extension-db';

const id = 'task-board';
const generation = 'activation-snapshot';
const rows = { rows: [{ task: 'one', rank: 2, completed_at: null }], truncated: false };
const entry = { id, title: 'Task board', description: '', js: 'entry.js' };
const openAIError = (status: number, message: string, type: string) =>
  Response.json({ error: { message, type } }, { status });

let store: AppStore;
const transport = vi.fn<typeof fetch>();

beforeEach(() => {
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(
    readInjectedConfig({
      TERM_LLM_UI_PREFIX: '/hub/node/tasks/ui',
      TERM_LLM_UI_VERSION: 'ui-version',
      TERM_LLM_HUB: { nodeId: 'tasks' },
    } as Window),
  );
  store.token.value = 'auth-token';
  extensionRuntime.errors.value = [];
  transport.mockReset().mockImplementation(async () => Response.json(rows));
  vi.stubGlobal('fetch', transport);
});

afterEach(() => {
  store.dispose();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('extension database capability', () => {
  it('is only on opted-in hosts, is frozen, and posts the activation binding with auth', async () => {
    const activate = vi.fn<(ui: ExtensionHost) => void>();
    await activateExtension(store, entry, generation, { activate });
    expect(Object.hasOwn(activate.mock.calls[0][0], 'db')).toBe(false);

    await activateExtension(store, { ...entry, database: true }, generation, { activate });
    const host = activate.mock.calls[1][0];
    expect(Object.isFrozen(host)).toBe(true);
    expect(Object.isFrozen(host.db)).toBe(true);
    expect(transport).not.toHaveBeenCalled();

    extensionRuntime.generation.value = 'new-global-generation';
    const params = { team: 'infra', rank: 2, done: false, owner: null };
    expect(await host.db!.query('list_tasks', params)).toEqual(rows);
    const [url, init] = transport.mock.calls[0];
    expect(url).toBe('/hub/node/tasks/ui/admin/extensions/db');
    expect(init).toMatchObject({ method: 'POST', credentials: 'same-origin', redirect: 'error' });
    const headers = new Headers(init?.headers);
    expect(headers.get('Authorization')).toBe('Bearer auth-token');
    expect(headers.get('X-Term-LLM-UI-Version')).toBe('ui-version');
    expect(headers.get('Content-Type')).toBe('application/json');
    expect(JSON.parse(String(init?.body))).toEqual({
      id,
      generation,
      kind: 'query',
      name: 'list_tasks',
      params,
    });

    transport.mockResolvedValueOnce(Response.json({ changes: 2 }));
    expect(await host.db!.execute('clear_done')).toEqual({ changes: 2 });
    expect(JSON.parse(String(transport.mock.calls[1][1]?.body))).toEqual({
      id,
      generation,
      kind: 'execute',
      name: 'clear_done',
      params: {},
    });
  });

  it.each([
    null,
    [],
    { bad: [] },
    { bad: {} },
    { bad: NaN },
    { bad: Infinity },
    { bad: undefined },
    new Date(),
  ])('rejects invalid params before issuing a request (%o)', async (params) => {
    const { db } = extensionDB(store, id, generation);
    await expect(
      db.execute('create', params as Parameters<typeof db.execute>[1]),
    ).rejects.toBeInstanceOf(TypeError);
    expect(transport).not.toHaveBeenCalled();
  });

  it('does not retry or locally invalidate after rejected or uncertain writes', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    db.watch('list_tasks', {}, onResult);
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledOnce());

    transport.mockResolvedValueOnce(openAIError(503, 'database is busy', 'database_busy'));
    await expect(db.execute('insert')).rejects.toMatchObject({
      status: 503,
      message: 'database is busy',
      type: 'database_busy',
    });
    transport.mockRejectedValueOnce(new TypeError('network failed after dispatch'));
    await expect(db.execute('insert')).rejects.toThrow('network failed after dispatch');
    expect(transport).toHaveBeenCalledTimes(3);
    expect(transport.mock.calls[1][1]).toMatchObject({ __termLLMRetrySafe: false });
    expect(onResult).toHaveBeenCalledOnce();
    expect(extensionRuntime.errors.peek()).toContain(
      'task-board database: APIError: database is busy',
    );
  });

  it('surfaces the conflict in Settings and retires a stale watch without adopting a new generation', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    const onError = vi.fn();
    transport.mockResolvedValueOnce(
      openAIError(
        409,
        'extension not active in this generation; reload the UI',
        'extension_database',
      ),
    );
    db.watch('list_tasks', undefined, onResult, onError);
    await vi.waitFor(() =>
      expect(onError).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({
          status: 409,
          message: expect.stringContaining('reload the UI'),
          type: 'extension_database',
        }),
      ),
    );
    expect(onResult).not.toHaveBeenCalled();
    expect(extensionRuntime.errors.peek()).toEqual([
      expect.stringContaining(
        'task-board database: APIError: extension not active in this generation',
      ),
    ]);
    store.serverEventCoordinator.extensionDBChanged?.(id);
    await Promise.resolve();
    expect(transport).toHaveBeenCalledOnce();
  });
});

describe('extension database watches', () => {
  it('shares one immutable page across subscribers and releases it on last unsubscribe', async () => {
    const { db } = extensionDB(store, id, generation);
    const first = vi.fn();
    const second = vi.fn();
    const late = vi.fn();
    const a = db.watch('list', { a: 1, b: '2' }, first);
    const b = db.watch('list', { b: '2', a: 1 }, second);
    await vi.waitFor(() => expect(second).toHaveBeenCalledOnce());
    const page = first.mock.calls[0][0] as typeof rows;
    expect(page).toEqual(rows);
    expect(Object.isFrozen(page.rows[0])).toBe(true);
    expect(second.mock.calls[0][0]).toBe(page);
    const c = db.watch('list', { a: 1, b: '2' }, late);
    expect(late).not.toHaveBeenCalled();
    await Promise.resolve();
    expect(late.mock.calls[0][0]).toBe(page);
    expect(transport).toHaveBeenCalledOnce();
    a();
    a();
    c();
    store.serverEventCoordinator.extensionDBChanged?.(id);
    await vi.waitFor(() => expect(second).toHaveBeenCalledTimes(2));
    expect(first).toHaveBeenCalledOnce();
    expect(late).toHaveBeenCalledOnce();
    b();
    const d = db.watch('list', { a: 1, b: '2' }, first);
    await vi.waitFor(() => expect(first).toHaveBeenCalledTimes(2));
    expect(transport).toHaveBeenCalledTimes(3);
    d();
  });

  it('deduplicates write echoes, limits bursts to fixed windows and recovers across gaps', async () => {
    vi.useFakeTimers();
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const onResult = vi.fn();
    let revision = 'open:0';
    const scope = 'rosters:abc';
    transport.mockImplementation(async (_url, init) => {
      const { kind } = JSON.parse(String(init?.body)) as { kind: string };
      if (kind === 'revision') return Response.json({ revision });
      if (kind === 'execute') return Response.json({ changes: 1, revision, scope });
      return Response.json({ ...rows, revision, scope });
    });
    const tick = (ms: number) => vi.advanceTimersByTimeAsync(ms);
    const stop = db.watch('list', {}, onResult);
    await tick(0);
    expect(onResult).toHaveBeenCalledExactlyOnceWith(rows);
    revision = 'open:1';
    expect(await db.execute('save')).toEqual({ changes: 1 });
    await tick(100);
    expect(onResult).toHaveBeenCalledTimes(2);
    event(id, revision, scope); // delayed echo after the SQL read completed
    event(id, 'open:0', scope); // stale replay
    await tick(120);
    expect(transport).toHaveBeenCalledTimes(3);
    for (let i = 2; i <= 11; i++) {
      revision = `open:${i}`;
      event(id, revision, scope);
      await tick(9);
    }
    expect(onResult).toHaveBeenCalledTimes(2);
    await tick(10); // measured from the first event, not the last
    expect(onResult).toHaveBeenCalledTimes(3);
    event();
    event();
    await tick(250);
    expect(transport).toHaveBeenCalledTimes(5); // only one lightweight probe
    expect(onResult).toHaveBeenCalledTimes(3);
    revision = 'open:13';
    event(id, revision, 'other'); // lost :12 may have matched
    await tick(100);
    expect(onResult).toHaveBeenCalledTimes(4);
    revision = 'restart:0';
    event();
    await tick(220);
    expect(onResult).toHaveBeenCalledTimes(5);
    event(id, 'restart:1', scope);
    stop();
    await tick(200);
    expect(onResult).toHaveBeenCalledTimes(5);
    expect(transport).toHaveBeenCalledTimes(8);
  });

  it('narrows by group and key only when both ends opt in', async () => {
    vi.useFakeTimers();
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const scopes = ['rosters:a', 'rosters:b', 'rosters', 'other', undefined];
    let serial = 0;
    transport.mockImplementation(async (_url, init) => {
      const { params } = JSON.parse(String(init?.body)) as { params: { index: number } };
      return Response.json({ ...rows, revision: `db:${serial}`, scope: scopes[params.index] });
    });
    const hits = scopes.map(() => 0);
    scopes.forEach((_, index) => db.watch('list', { index }, () => hits[index]++));
    await vi.advanceTimersByTimeAsync(0);
    expect(hits).toEqual([1, 1, 1, 1, 1]);
    event(id, `db:${++serial}`, 'rosters:a');
    await vi.advanceTimersByTimeAsync(100);
    expect(hits).toEqual([2, 1, 2, 1, 2]);
    event(id, `db:${++serial}`, 'rosters');
    await vi.advanceTimersByTimeAsync(100);
    expect(hits).toEqual([3, 2, 3, 1, 3]);
    event(id, `db:${++serial}`);
    await vi.advanceTimersByTimeAsync(100);
    expect(hits).toEqual([4, 3, 4, 2, 4]);
  });

  it('refreshes when the tab becomes visible even without a replayed DB event', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    store.serverEventCoordinator.mode = 'unsupported';
    const refreshSidebar = vi.spyOn(store, 'refreshSidebar').mockResolvedValue(undefined);
    const refreshStatus = vi.spyOn(store, 'refreshStatus').mockResolvedValue(undefined);
    const refreshAgents = vi.spyOn(store, 'refreshHubAgents').mockResolvedValue(undefined);
    try {
      (store as unknown as { installLifecycle(): void }).installLifecycle();
      transport.mockResolvedValueOnce(Response.json({ ...rows, revision: 'db:0' }));
      db.watch('list_tasks', undefined, onResult);
      await vi.waitFor(() => expect(onResult).toHaveBeenCalledOnce());
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
      expect(transport).toHaveBeenCalledOnce();

      transport.mockResolvedValueOnce(Response.json({ revision: 'db:3' }));
      visibility.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
      expect(transport).toHaveBeenCalledTimes(3);
      expect(JSON.parse(String(transport.mock.calls[1][1]?.body)).kind).toBe('revision');
    } finally {
      visibility.mockRestore();
      refreshSidebar.mockRestore();
      refreshStatus.mockRestore();
      refreshAgents.mockRestore();
    }
  });

  it('delivers ordered results during continuous invalidation and coalesces follow-up reads', async () => {
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const initial = deferred<Response>();
    const latest = { ...rows, truncated: true };
    transport.mockImplementationOnce(() => initial.promise);
    const onResult = vi.fn();
    const params = { team: 'original' };
    const stop = db.watch('list_tasks', params, onResult);
    expect(typeof stop).toBe('function');
    params.team = 'changed';
    await Promise.resolve();
    expect(transport).toHaveBeenCalledOnce();
    event('other-extension');
    event(id);
    event(id);
    transport.mockResolvedValueOnce(Response.json({ changes: 1 }));
    await db.execute('add_task');
    expect(transport).toHaveBeenCalledTimes(2);

    transport.mockResolvedValueOnce(Response.json(latest));
    initial.resolve(Response.json(rows));
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
    expect(onResult).toHaveBeenNthCalledWith(1, rows);
    expect(onResult).toHaveBeenNthCalledWith(2, latest);
    expect(transport).toHaveBeenCalledTimes(3);
    expect(JSON.parse(String(transport.mock.calls[2][1]?.body)).params).toEqual({
      team: 'original',
    });
    event('other-extension');
    await Promise.resolve();
    expect(transport).toHaveBeenCalledTimes(3);

    event(); // reconnect / authoritative recovery, including visibility
    event();
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(3));
    expect(transport).toHaveBeenCalledTimes(5);
    stop();
    stop();
    event();
    await Promise.resolve();
    expect(transport).toHaveBeenCalledTimes(5);
  });

  it('continues refreshing after transport errors and isolates failed callbacks', async () => {
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const onResult = vi.fn().mockRejectedValueOnce(new Error('result renderer failed'));
    const onError = vi.fn(() => {
      throw new Error('error renderer failed');
    });
    transport.mockResolvedValueOnce(openAIError(400, 'unknown operation', 'invalid_request_error'));
    db.watch('bad_name', {}, onResult, onError);
    await vi.waitFor(() =>
      expect(onError).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ message: 'unknown operation' }),
      ),
    );
    expect(onResult).not.toHaveBeenCalled();
    expect(extensionRuntime.errors.peek()).toContain(
      'task-board database: Error: error renderer failed',
    );
    event(id);
    await vi.waitFor(() =>
      expect(extensionRuntime.errors.peek()).toContain(
        'task-board database: Error: result renderer failed',
      ),
    );
    event(id);
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
  });

  it('reports watch failures without onError', async () => {
    const { db } = extensionDB(store, id, generation);
    transport.mockResolvedValueOnce(openAIError(400, 'unknown operation', 'invalid_request_error'));
    db.watch('bad_name', undefined, vi.fn());
    await vi.waitFor(() =>
      expect(extensionRuntime.errors.peek()).toContain(
        'task-board database: APIError: unknown operation',
      ),
    );
  });

  it.each(['unsubscribe', 'store dispose', 'activation failure'])(
    'aborts and ignores late reads on %s',
    async (cleanup) => {
      const pending = deferred<Response>();
      const onResult = vi.fn();
      const onError = vi.fn();
      transport.mockImplementationOnce(() => pending.promise);
      let stop!: () => void;
      let db!: NonNullable<ExtensionHost['db']>;
      const activate = async (host: ExtensionHost) => {
        db = host.db!;
        stop = db.watch('list_tasks', undefined, onResult, onError);
        await Promise.resolve(); // wait for the first request to be dispatched
        if (cleanup === 'activation failure') throw new Error('activation failed');
      };
      const activation = activateExtension(store, { ...entry, database: true }, generation, {
        activate,
      });
      if (cleanup === 'activation failure')
        await expect(activation).rejects.toThrow('activation failed');
      else await activation;
      expect(transport).toHaveBeenCalledOnce();
      const signal = transport.mock.calls[0][1]?.signal;
      if (cleanup === 'unsubscribe') stop();
      else if (cleanup === 'store dispose') store.dispose();
      expect(signal?.aborted).toBe(true);

      pending.resolve(Response.json(rows));
      store.serverEventCoordinator.extensionDBChanged?.(id);
      await vi.waitFor(() => expect(store.networkState.peek()).toBe('online'));
      expect(transport).toHaveBeenCalledOnce();
      expect(onResult).not.toHaveBeenCalled();
      expect(onError).not.toHaveBeenCalled();
      if (cleanup !== 'unsubscribe')
        await expect(db.execute('add_task')).rejects.toMatchObject({ name: 'AbortError' });
    },
  );
});
