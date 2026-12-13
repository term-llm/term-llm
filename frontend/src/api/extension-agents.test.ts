import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { deferred, testConfig } from '../stores/store-test-fixtures';
import type { AgentCatalogResponse } from './generated/types';
import { APIError } from './client';
import { extensionAgents } from './extension-agents';

let store: AppStore;
const ada = { name: 'ada', source: 'user', description: 'Database reviewer', model: 'test-model' };

beforeEach(() => {
  localStorage.clear();
  store = new AppStore({ ...testConfig, agentNames: ['developer'] });
});
afterEach(() => store.dispose());

describe('extension agent files', () => {
  it('lists summaries independently from lazy directory listings and source reads', async () => {
    const ui = extensionAgents(store);
    const file = { path: 'prompts/voice.md', kind: 'file', size: 3, executable: false };
    const request = vi
      .spyOn(store.api, 'json')
      .mockResolvedValueOnce({ files: [file] })
      .mockResolvedValueOnce({ data: '77u/YQ==', revision: 'voice-rev', executable: false })
      .mockResolvedValueOnce({ data: 'AP8K', revision: 'asset-rev', executable: true });
    store.endpoints.agents = vi.fn(async () => ({ agents: [ada], selectable: [ada.name] }));

    expect(ui.list()).toEqual(['developer']);
    expect(await ui.catalog()).toEqual([ada]);
    expect(request).not.toHaveBeenCalled();
    expect(await ui.files('ada', 'prompts')).toEqual([file]);
    expect(await ui.read('ada', file.path)).toEqual({
      content: '\ufeffa',
      revision: 'voice-rev',
      executable: false,
    });
    expect(await ui.read('ada', 'asset', { encoding: 'bytes' })).toEqual({
      content: Uint8Array.of(0, 255, 10),
      revision: 'asset-rev',
      executable: true,
    });
    expect(
      request.mock.calls.map(([path, init]) => [path, JSON.parse(String(init?.body))]),
    ).toEqual([
      ['/admin/agents/files', { op: 'list', name: 'ada', path: 'prompts' }],
      ['/admin/agents/files', { op: 'read', name: 'ada', path: file.path }],
      ['/admin/agents/files', { op: 'read', name: 'ada', path: 'asset' }],
    ]);
  });

  it('requires byte encoding to read non-UTF-8 files', async () => {
    vi.spyOn(store.api, 'json').mockResolvedValue({
      data: '/w==',
      revision: 'binary',
      executable: false,
    });
    const ui = extensionAgents(store);
    await expect(ui.read('ada', 'asset')).rejects.toThrow();
    await expect(ui.read('ada', 'asset', { encoding: 'bytes' })).resolves.toMatchObject({
      content: Uint8Array.of(255),
    });
  });

  it.each([12, new ArrayBuffer(1)])(
    'rejects invalid content without sending a write (%s)',
    async (invalid) => {
      const request = vi.spyOn(store.api, 'json');
      // JavaScript callers can send types outside the declared extension API.
      const content = invalid as unknown as Uint8Array;
      await expect(
        extensionAgents(store).update('ada', { 'voice.md': { content } }),
      ).rejects.toThrow('string or Uint8Array');
      expect(request).not.toHaveBeenCalled();
    },
  );

  it('returns committed revisions only after refreshing existing extension hosts', async () => {
    const ui = extensionAgents(store);
    const peer = extensionAgents(store);
    const receipt = { name: 'ada', revisions: { 'agent.yaml': 'yaml-rev' } };
    const request = vi.spyOn(store.api, 'json').mockResolvedValue(receipt);
    const initial = deferred<AgentCatalogResponse>();
    const snapshot = deferred<AgentCatalogResponse>();
    store.endpoints.agents = vi
      .fn()
      .mockReturnValueOnce(initial.promise)
      .mockReturnValueOnce(snapshot.promise);
    const starting = store.runtime.refreshAgents();
    expect(store.endpoints.agents).toHaveBeenCalledWith(undefined, 'choices');
    store.setAgentChoice({ kind: 'agent', name: 'developer' });

    const saving = ui.create('ada', {
      'agent.yaml': 'name: ada\n',
      'prompts/voice.md': 'é',
      empty: '',
      script: { content: Uint8Array.of(0, 255, 10), executable: true },
    });
    await vi.waitFor(() => expect(store.endpoints.agents).toHaveBeenCalledTimes(2));
    expect(JSON.parse(String(request.mock.calls[0]?.[1]?.body))).toEqual({
      op: 'create',
      name: 'ada',
      files: {
        'agent.yaml': { data: 'bmFtZTogYWRhCg==' },
        'prompts/voice.md': { data: 'w6k=' },
        empty: { data: '' },
        script: { data: 'AP8K', executable: true },
      },
    });
    const settled = vi.fn();
    void saving.then(settled);
    expect(ui.list()).not.toContain('ada');
    expect(settled).not.toHaveBeenCalled();
    snapshot.resolve({ agents: [ada], selectable: ['ada', 'developer'] });
    await expect(saving).resolves.toEqual(receipt);
    expect(peer.list()).toEqual(['ada', 'developer']);
    expect(store.effectiveAgent.value).toBe('developer');
    expect(localStorage.getItem(store.keys.selectedAgent)).toBe('developer');
    initial.resolve({ agents: [], selectable: ['developer'] });
    await starting;
    expect(ui.list()).toEqual(['ada', 'developer']);
  });

  it('sends sparse changes and preconditions without retrying a conflict', async () => {
    const conflict = new APIError('revision conflict', 409);
    const request = vi.spyOn(store.api, 'json').mockRejectedValue(conflict);
    store.endpoints.agents = vi.fn();
    const ui = extensionAgents(store);
    await expect(
      ui.update(
        'ada',
        {
          'prompts/voice.md': null,
          script: { content: 'abc', executable: false },
        },
        { ifMatch: { 'prompts/voice.md': 'revision', script: null } },
      ),
    ).rejects.toBe(conflict);
    expect(request).toHaveBeenCalledOnce();
    expect(JSON.parse(String(request.mock.calls[0]?.[1]?.body))).toEqual({
      op: 'update',
      name: 'ada',
      files: { 'prompts/voice.md': null, script: { data: 'YWJj', executable: false } },
      if_match: { 'prompts/voice.md': 'revision', script: null },
    });
    expect(store.endpoints.agents).not.toHaveBeenCalled();
  });

  it('does not report a committed save as failed when registry refresh fails', async () => {
    const receipt = { name: 'ada', revisions: { 'removed.md': null } };
    const request = vi.spyOn(store.api, 'json').mockResolvedValue(receipt);
    store.endpoints.agents = vi.fn().mockRejectedValue(new Error('catalog unavailable'));
    await expect(extensionAgents(store).update('ada', { 'removed.md': null })).resolves.toEqual(
      receipt,
    );
    expect(request).toHaveBeenCalledOnce();
  });
});
