import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { activateExtension, extensionHost, type ExtensionHost } from '../stores/extension-host';
import { testConfig } from '../stores/store-test-fixtures';

let store: AppStore;
const key = { agent: 'ada', path: 'fragments/projects/notes.md' };
const meta = { path: key.path, size: 3, source: 'manual', updatedAt: '2026-12-13', pinned: true };

beforeEach(() => {
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(testConfig);
  store.services.setToken('fixture-owner');
});

afterEach(() => {
  store.dispose();
  vi.unstubAllGlobals();
  document.body.replaceChildren();
});

describe('activated extension memory API', () => {
  it('exposes all operations without a database grant and uses authenticated JSON', async () => {
    const list = { items: [meta], nextCursor: key.path };
    const result = { items: [{ path: key.path, excerpt: 'é\n', score: 1.5 }] };
    const note = {
      ...meta,
      content: 'é\n',
      editable: true,
      revision: 'r1',
      sources: [{ sessionId: 'chat-1', turnStart: 2, turnEnd: 5 }],
      sourcesTruncated: true,
    };
    const created = { path: key.path, revision: 'r2' };
    const updated = { path: key.path, revision: 'r3' };
    const deleted = { path: key.path };
    const fetch = vi.fn<typeof globalThis.fetch>();
    for (const body of [list, result, note, created, updated, deleted]) {
      fetch.mockResolvedValueOnce(Response.json(body));
    }
    vi.stubGlobal('fetch', fetch);
    const activate = vi.fn<(ui: ExtensionHost) => void>();
    await activateExtension(
      store,
      { id: 'inspect', title: 'Inspector', description: '' },
      'fixture-generation',
      { activate },
    );
    const ui = activate.mock.calls[0]?.[0];
    expect(ui).toBeDefined();
    if (!ui) throw new Error('extension did not activate');
    expect(ui.db).toBeUndefined();
    expect(Object.isFrozen(ui.memory)).toBe(true);
    expect(fetch).not.toHaveBeenCalled();

    const page = { agent: key.agent, prefix: 'fragments/', cursor: key.path, limit: 5 };
    const query = { agent: key.agent, query: 'notes', limit: 2 };
    await expect(ui.memory.list(page)).resolves.toEqual(list);
    await expect(ui.memory.search(query)).resolves.toEqual(result);
    const read = await ui.memory.read(key);
    expect(read).toEqual(note);
    if (!read.editable) throw new Error('fixture fragment was read-only');
    await expect(ui.memory.create({ ...key, content: read.content })).resolves.toEqual(created);
    const update = { ...key, content: 'draft\n', ifMatch: read.revision };
    await expect(ui.memory.update({ ...read, ...update })).resolves.toEqual(updated);
    const remove = { ...key, ifMatch: updated.revision };
    await expect(ui.memory.delete(remove)).resolves.toEqual(deleted);
    expect(fetch.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([
      { ...page, op: 'list' },
      { ...query, op: 'search' },
      { ...key, op: 'read' },
      { ...key, content: 'é\n', op: 'create' },
      { ...update, op: 'update' },
      { ...remove, op: 'delete' },
    ]);
    for (const [url, init] of fetch.mock.calls) {
      expect(url).toBe('/ui/admin/memory');
      expect(init).toMatchObject({ method: 'POST', redirect: 'error', credentials: 'same-origin' });
      expect(new Headers(init?.headers).get('Content-Type')).toBe('application/json');
      expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer fixture-owner');
    }
  });

  it('preserves server conflicts and does not retry an uncertain deletion', async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(
        Response.json(
          { error: { type: 'conflict', message: 'Reload your note.' } },
          { status: 409 },
        ),
      )
      .mockRejectedValueOnce(new TypeError('connection lost'));
    vi.stubGlobal('fetch', fetch);
    const { memory } = extensionHost(store, 'inspect');
    await expect(memory.update({ ...key, content: 'draft', ifMatch: 'old' })).rejects.toMatchObject(
      {
        name: 'APIError',
        message: 'Reload your note.',
        type: 'conflict',
        status: 409,
      },
    );
    await expect(memory.delete({ ...key, ifMatch: 'new' })).rejects.toThrow('connection lost');
    expect(fetch).toHaveBeenCalledTimes(2);
  });
});
