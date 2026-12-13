import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { Composer } from '../components/Composer';
import { initialProjection } from '../domain/response';
import type { Message, Session } from '../domain/types';
import { AppStore } from './app-store';
import type { ContextPolicy } from './extension-context-policies';
import { activateExtension, extensionHost, type ExtensionHost } from './extension-host';
import { deferred, testConfig, testSession } from './store-test-fixtures';

const policy: ContextPolicy = { idleHours: 5, retainTurns: 2, retainTokens: 2000 };
const wire = { idle_hours: 5, retain_turns: 2, retain_tokens: 2000 };
const current = testSession({ lastResponseId: 'previous' });
let store: AppStore;

beforeEach(() => {
  localStorage.clear();
  history.replaceState(null, '', '/ui/');
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(testConfig);
  store.startupDone.value = true;
  store.endpoints.sessionState = vi.fn(async () => ({}));
  store.endpoints.selectedSession = vi.fn(async () => ({}));
});

afterEach(() => {
  cleanup();
  store.dispose();
  vi.restoreAllMocks();
});

function activate(session: Session = current) {
  store.sessions.value = [session];
  store.activeSessionId.value = session.id;
  store.draftActive.value = false;
}

function capture() {
  const request = vi
    .spyOn(store.api, 'request')
    .mockResolvedValue(new Response('Stop after capturing the POST', { status: 400 }));
  const posts = () =>
    request.mock.calls
      .filter(([path]) => path === '/v1/responses')
      .map(([, init]) => ({
        body: JSON.parse(String(init?.body)),
        headers: new Headers(init?.headers),
      }));
  return { request, posts };
}

function fromComposer() {
  store.prompt.value = 'What changed?';
  render(
    <StoreContext.Provider value={store}>
      <Composer />
    </StoreContext.Provider>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Send message' }));
}

function registered(id = current.id) {
  return store.extensionProjects.peek()?.contextPolicies.forSession(id);
}

describe('extension session context policy', () => {
  it('snapshots valid settings for unseen rows, including zero retention and boundary values', () => {
    const { sessions } = extensionHost(store, 'example');
    const original = { ...policy };
    expect(store.sessions.peek()).toEqual([]);
    expect(sessions.setContextPolicy(current.id, original)).toBeUndefined();
    original.idleHours = 10;
    expect(registered()).toEqual(wire);
    sessions.setContextPolicy(current.id, { idleHours: 1, retainTurns: 0, retainTokens: 8000 });
    expect(registered()).toEqual({ idle_hours: 1, retain_turns: 0, retain_tokens: 8000 });
    sessions.setContextPolicy(current.id, { idleHours: 168, retainTurns: 10, retainTokens: 0 });
    expect(registered()).toEqual({ idle_hours: 168, retain_turns: 10, retain_tokens: 0 });
    expect(store.sessions.peek()).toEqual([]);
    expect(registered('s2')).toBeUndefined();
    expect(sessions.setContextPolicy(current.id, null)).toBeUndefined();
    expect(registered()).toBeUndefined();
  });

  it('throws synchronously on invalid input and never loses the last good policy', () => {
    const { sessions } = extensionHost(store, 'example');
    sessions.setContextPolicy(current.id, policy);
    for (const invalid of [
      undefined,
      'policy',
      [],
      {},
      { idleHours: 5, retainTokens: 2000 },
      ...[0, 169, 1.5, NaN, '5'].map((idleHours) => ({ ...policy, idleHours })),
      ...[-1, 11, Infinity, '0'].map((retainTurns) => ({ ...policy, retainTurns })),
      ...[-1, 8001, 0.1, '0'].map((retainTokens) => ({ ...policy, retainTokens })),
    ]) {
      expect(() => sessions.setContextPolicy(current.id, invalid as ContextPolicy)).toThrow(
        TypeError,
      );
      expect(registered()).toEqual(wire);
    }
    expect(() => sessions.setContextPolicy(' ', policy)).toThrow(TypeError);
  });

  it('uses enabled host order and lets an extension remove only its own opt-in', () => {
    const earlier = extensionHost(store, 'z-first').sessions;
    const later = extensionHost(store, 'a-last').sessions;
    later.setContextPolicy(current.id, { ...policy, idleHours: 6 });
    earlier.setContextPolicy(current.id, policy);
    expect(registered()?.idle_hours).toBe(6);
    earlier.setContextPolicy(current.id, null);
    expect(registered()?.idle_hours).toBe(6);
    earlier.setContextPolicy(current.id, policy);
    later.setContextPolicy(current.id, null);
    expect(registered()).toEqual(wire);
  });

  it('ignores handles from replaced and failed activations and clears on store teardown', async () => {
    const old = extensionHost(store, 'example').sessions;
    old.setContextPolicy(current.id, policy);
    const latest = extensionHost(store, 'example').sessions;
    expect(registered()).toBeUndefined();
    const register = () => latest.setContextPolicy(current.id, policy);
    register();
    old.setContextPolicy(current.id, null);
    expect(registered()).toEqual(wire);

    let failed!: ExtensionHost['sessions'];
    const entry = { id: 'broken', title: '', description: '' };
    await expect(
      activateExtension(store, entry, 'generation', {
        activate(ui) {
          failed = ui.sessions;
          failed.setContextPolicy(current.id, { ...policy, idleHours: 10 });
          throw new Error('activation failed');
        },
      }),
    ).rejects.toThrow('activation failed');
    failed.setContextPolicy(current.id, { ...policy, idleHours: 10 });
    expect(registered()).toEqual(wire);

    store.dispose();
    register();
    expect(registered()).toBeUndefined();
  });

  it('projects only a matching continued composer submission into the real POST body', async () => {
    const { posts } = capture();
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    activate();
    fromComposer();
    await waitFor(() => expect(posts()).toHaveLength(1));
    const [{ body, headers }] = posts();
    expect(headers.get('x-term-llm-session-id')).toBe(current.id);
    expect(body).toMatchObject({
      context_policy: wire,
      previous_response_id: 'previous',
      input: [
        {
          type: 'message',
          role: 'user',
          content: 'What changed?',
          client_message_id: expect.any(String),
        },
      ],
    });
    expect(body.input[0]).not.toHaveProperty('context_policy');
    expect(store.activeSession.peek()).not.toHaveProperty('contextPolicy');
  });

  it.each([
    ['unregistered session', { id: 'other' }],
    ['no previous response', { lastResponseId: null }],
    ['branch', { branchParentSessionId: 'parent' }],
    ['non-Web chat', { origin: 'tui' }],
  ])('omits the field for a composer submission on a %s', async (_label, patch) => {
    const { posts } = capture();
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    activate({ ...current, ...patch });
    store.prompt.value = 'Hello';
    await store.send({ fromComposer: true });
    expect(posts()).toHaveLength(1);
    expect(posts()[0].body).not.toHaveProperty('context_policy');
  });

  it.each([
    ['draft', false, false, { fromComposer: true }],
    ['linked send', true, true, { fromComposer: true }],
    ['programmatic send', true, false, {}],
    ['persistent command', true, false, { persistent: true, inputText: 'Hello' }],
    ['recovered steering', true, false, { fromComposer: true, recoveredSteeringId: 'old' }],
  ] as const)('omits the field for a %s', async (_label, selected, linked, options) => {
    const { posts } = capture();
    if (selected) activate();
    store.linkedDevicesMode.value = linked;
    const id = selected ? current.id : store.composer.runtimeDraftId();
    extensionHost(store, 'example').sessions.setContextPolicy(id, policy);
    store.prompt.value = 'Hello';
    await store.send(options);
    expect(posts()).toHaveLength(1);
    expect(posts()[0].body).not.toHaveProperty('context_policy');
  });

  it('does not attach context policy when the user steers an active response', async () => {
    const { posts } = capture();
    activate({ ...current, activeRun: true, activeResponseId: 'running' });
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    const interrupt = vi
      .spyOn(store.endpoints, 'interrupt')
      .mockResolvedValue({ steering_id: 'steer', status: 'queued' });
    await store.steer('Use the other file');
    expect(interrupt).toHaveBeenCalledOnce();
    expect(interrupt.mock.calls[0][1]).not.toHaveProperty('context_policy');
    expect(posts()).toHaveLength(0);
  });

  it('does not attach context policy to a page-tool output continuation', async () => {
    const { posts } = capture();
    activate();
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    const projection = initialProjection({
      responseId: 'previous',
      sessionId: current.id,
      epoch: 1,
      status: 'completed',
      lastSequence: 0,
      startedRev: 1,
      reconnects: 0,
      pendingToolCalls: [{ callId: 'call', name: 'webmcp__ping', arguments: '{}' }],
    });
    store.runs.value = { [current.id]: projection };
    vi.spyOn(store.webMCP, 'run').mockResolvedValue({ ok: true, output: 'pong' });
    store.endpoints.cancelResponse = vi.fn(async () => ({}));
    store.runEngine.clientTools.recordOffer('previous');
    store.runEngine.clientTools.finished(current.id, projection);
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(posts()[0].body).toMatchObject({
      previous_response_id: 'previous',
      input: [{ type: 'function_call_output', call_id: 'call', output: 'pong' }],
    });
    expect(posts()[0].body).not.toHaveProperty('context_policy');
  });

  it('does not add the idle policy to an explicit model swap', async () => {
    const { posts } = capture();
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    activate({ ...current, activeProvider: 'old', activeModel: 'old-model' });
    store.selectedProvider.value = 'new';
    store.selectedModel.value = 'new-model';
    store.prompt.value = 'Hello';
    await store.send({ fromComposer: true });
    expect(posts()).toHaveLength(1);
    expect(posts()[0].body).toHaveProperty('model_swap');
    expect(posts()[0].body).not.toHaveProperty('context_policy');
  });

  it('does not apply a policy if the continuation cursor changes while preparing the send', async () => {
    const { posts } = capture();
    const attachments = deferred<Record<string, unknown>[]>();
    vi.spyOn(store.composer, 'attachmentInputs').mockReturnValue(attachments.promise);
    activate();
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    store.prompt.value = 'Hello';
    const send = store.send({ fromComposer: true });
    store.sessionStore.patch(current.id, { lastResponseId: 'newer' });
    attachments.resolve([]);
    await send;
    expect(posts()).toHaveLength(1);
    expect(posts()[0].body).not.toHaveProperty('context_policy');
  });

  it('keeps the same policy and request id when the server fence forces a POST retry', async () => {
    const { request, posts } = capture();
    activate();
    const { sessions } = extensionHost(store, 'example');
    sessions.setContextPolicy(current.id, policy);
    store.runEngine.admissionInstance.value = 'old-instance';
    store.endpoints.capabilities = vi.fn(async () => {
      sessions.setContextPolicy(current.id, null);
      return { response_admission: { version: 1, instance_id: 'new-instance' } };
    });
    request.mockResolvedValueOnce(
      Response.json({ error: { type: 'server_instance_changed' } }, { status: 409 }),
    );
    store.prompt.value = 'Hello';
    await store.send({ fromComposer: true });
    expect(posts()).toHaveLength(2);
    const [first, second] = posts();
    expect(registered()).toBeUndefined();
    expect(first.body.context_policy).toEqual(wire);
    expect(second.body).toEqual(first.body);
    expect(second.headers.get('idempotency-key')).toBe(first.headers.get('idempotency-key'));
    expect(second.headers.get('x-term-llm-server-instance')).toBe('new-instance');
  });

  it('reconciles a durable idle marker ahead of the optimistic user and live reply', async () => {
    const old: Message = { id: 'old', role: 'assistant', content: 'Old reply', created: 1 };
    activate({ ...current, messages: [old], transcriptRev: 1, messageBodiesRev: 1 });
    extensionHost(store, 'example').sessions.setContextPolicy(current.id, policy);
    const encoder = new TextEncoder();
    let stream!: ReadableStreamDefaultController<Uint8Array>;
    store.endpoints.createResponse = vi.fn(
      async () =>
        new Response(
          new ReadableStream({
            start(controller) {
              stream = controller;
            },
          }),
          { headers: { 'x-response-id': 'r1', 'x-session-id': current.id } },
        ),
    );
    const frame = (sequence_number: number, type: string, data: Record<string, unknown>) =>
      stream.enqueue(
        encoder.encode(
          `event: ${type}\ndata: ${JSON.stringify({
            ...data,
            type,
            sequence_number,
            response_id: 'r1',
            run_epoch: 1,
          })}\n\n`,
        ),
      );
    store.prompt.value = 'Hello';
    const send = store.send({ fromComposer: true });
    await waitFor(() => expect(store.runs.peek().s1?.run.status).toBe('streaming'));
    frame(1, 'response.created', { response: { id: 'r1', status: 'in_progress' } });
    frame(2, 'response.output_text.delta', { delta: 'New reply' });
    const visible = () => store.visibleMessages.peek().map(({ role, content }) => [role, content]);
    await waitFor(() =>
      expect(visible()).toEqual([
        ['assistant', 'Old reply'],
        ['user', 'Hello'],
        ['assistant', 'New reply'],
      ]),
    );

    const clientMessageId = store.runs.peek().s1.run.clientMessageId;
    const saved = (id: number, role: string, text: string, rest = {}) => ({
      id,
      sequence: id,
      role,
      parts: [{ type: 'text', text }],
      created_at: id,
      ...rest,
    });
    const retained = '[Context Compaction]\n\nHistorical excerpt:\nOld reply';
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: { id: current.id, origin: 'web', mode: 'chat', transcript_rev: 3 },
      selected_transcript: {
        bodies: {
          rev: 3,
          messages: [
            saved(1, 'assistant', 'Old reply'),
            saved(2, 'user', retained),
            saved(3, 'user', 'Hello', { client_message_id: clientMessageId }),
          ],
        },
      },
    }));
    await act(() => store.runEngine.refreshSessionMessages(current.id, 3, 'r1'));
    expect(visible()).toEqual([
      ['assistant', 'Old reply'],
      ['compaction', 'Context compacted'],
      ['user', 'Hello'],
      ['assistant', 'New reply'],
    ]);
    expect(store.visibleMessages.peek()[1].rawContent).toBe(retained);
    frame(3, 'response.completed', { response: { id: 'r1', status: 'completed' }, final_rev: 4 });
    stream.close();
    await send;
  });
});
