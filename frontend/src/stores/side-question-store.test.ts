import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { readDrafts } from '../platform/storage';
import { AppStore } from './app-store';
import { deferred, testConfig, testSession } from './store-test-fixtures';

const question = 'Check this';
const plain = { question, response: 'Answer' };
const queued = {
  ...plain,
  receipt: { action: 'notify', status: 'queued', text: 'Guidance', steering_id: 'guide' },
};
const started = {
  ...plain,
  receipt: { action: 'start', status: 'started', text: 'New chat', session_id: 's2' },
};
const done = () => new Response('data: {"type":"done","result":{"response":"Answer"}}\n\n');
let store: AppStore;
const route = location.href;

beforeEach(() => {
  localStorage.clear();
  store = new AppStore(testConfig);
  store.sessions.value = [testSession()];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.prompt.value = 'Main draft';
  store.modal.value = 'side';
  store.endpoints.sideQuestionState = vi.fn(async () => ({ history: [plain] }));
  store.endpoints.sessionState = vi.fn(async () => ({}));
  vi.spyOn(store, 'refreshSidebar').mockResolvedValue(undefined);
});

afterEach(() => {
  store.dispose();
  history.replaceState(null, '', route);
  vi.restoreAllMocks();
  vi.useRealTimers();
});

it('pins notify to the armed run but samples the current run for plain questions', async () => {
  const request = vi.spyOn(store.api, 'request').mockImplementation(async () => done());
  await store.askSideQuestion(question);
  store.sessions.value = [testSession({ activeRun: true, activeResponseId: 'new' })];
  await store.askSideQuestion(question, 'notify', 'old');
  expect(store.sideQuestion.value.error).toMatch(/not confirmed/);
  await store.sideQuestions.ask(question);
  store.endpoints.sideQuestionState = vi.fn(async () => ({ history: [started] }));
  await store.askSideQuestion(question, 'start');
  expect(request.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([
    { question },
    { question, action: 'notify', expected_response_id: 'old' },
    { question, expected_response_id: 'new' },
    { question, action: 'start' },
  ]);
  expect(store.refreshSidebar).toHaveBeenCalledTimes(1);
  expect(store.activeSessionId.value).toBe('s1');
  expect(store.prompt.value).toBe('Main draft');
});

it('reconciles guidance from main state and polls history only until the server settles it', async () => {
  vi.useFakeTimers();
  store.endpoints.startSideQuestion = vi.fn(async () => done());
  store.endpoints.sessionState = vi
    .fn()
    .mockResolvedValueOnce({ pending_steering: [{ id: 'guide', text: 'Guidance' }] })
    .mockResolvedValue({ pending_steering: [] });
  store.endpoints.sideQuestionState = vi
    .fn()
    .mockResolvedValueOnce({ history: [plain, queued] })
    .mockRejectedValueOnce(new Error('temporary'))
    .mockResolvedValue({
      history: [plain, { ...queued, receipt: { ...queued.receipt, status: 'removed' } }],
    });
  await store.askSideQuestion(question, 'notify', 'r1');
  expect(store.steering.value).toMatchObject([{ id: 'guide', content: 'Guidance' }]);
  store.setSideQuestionDraft('Follow-up');
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.sideQuestion.value.history).toEqual([plain, queued]);
  await vi.advanceTimersByTimeAsync(60000);
  expect(store.sideQuestion.value.history[1].receipt?.status).toBe('removed');
  expect(store.sideQuestion.value.draft).toBe('Follow-up');
  expect(store.steering.value).toEqual([]);
  expect(store.endpoints.sideQuestionState).toHaveBeenCalledTimes(3);
  expect(store.endpoints.startSideQuestion).toHaveBeenCalledTimes(1);
});

it.each(['close', 'ask', 'dispose'])('ignores a stale receipt poll after %s', async (operation) => {
  vi.useFakeTimers();
  const pending = deferred<Record<string, unknown>>();
  store.endpoints.sideQuestionState = vi
    .fn()
    .mockResolvedValueOnce({ history: [queued] })
    .mockReturnValueOnce(pending.promise)
    .mockResolvedValue({ history: [queued, plain] });
  store.openSideQuestion();
  await vi.dynamicImportSettled();
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.endpoints.sideQuestionState).toHaveBeenCalledTimes(2);
  if (operation === 'ask') {
    const post = deferred<Response>();
    store.endpoints.startSideQuestion = vi.fn(() => post.promise);
    const asking = store.askSideQuestion(question);
    pending.resolve({ history: [] });
    await pending.promise;
    expect(store.sideQuestion.value.running).toBe(true);
    expect(store.sideQuestion.value.history).toEqual([queued]);
    post.resolve(done());
    await asking;
    store.dispose();
  } else {
    if (operation === 'close') store.closeSideQuestion();
    else store.dispose();
    pending.resolve({ history: [] });
  }
  await vi.advanceTimersByTimeAsync(60000);
  expect(store.sideQuestion.value.history[0]).toEqual(queued);
  expect(store.endpoints.sideQuestionState).toHaveBeenCalledTimes(operation === 'ask' ? 3 : 2);
});

it.each([
  [new Response('{"error":{"message":"Run changed"}}', { status: 409 }), 'Run changed'],
  [new Response('data: {"type":"done","error":"Action rejected"}\n\n'), 'Action rejected'],
  [new Response('data: {"type":"text_delta","text":"Partial"}\n\n'), 'before completion'],
] as const)('reports an action failure without retrying: %s', async (response, message) => {
  store.endpoints.startSideQuestion = vi.fn(async () => response);
  store.endpoints.cancelSideQuestion = vi.fn();
  await store.askSideQuestion(question, 'notify', 'old');
  expect(store.sideQuestion.value.error).toContain(message);
  expect(store.sideQuestion.value.question).toBe(question);
  expect(store.sideQuestion.value.running).toBe(false);
  expect(store.endpoints.startSideQuestion).toHaveBeenCalledExactlyOnceWith(
    's1',
    question,
    'notify',
    'old',
    expect.any(AbortSignal),
  );
  expect(store.endpoints.cancelSideQuestion).not.toHaveBeenCalled();
  expect(store.prompt.value).toBe('Main draft');
});

it('resolves linked sessions without starting a new chat on miss and saves the main draft on navigation', async () => {
  store.endpoints.selectedSession = vi
    .fn()
    .mockResolvedValueOnce({ selected_session: null })
    .mockResolvedValue({ selected_session: testSession({ id: 's2' }) });
  store.endpoints.skills = vi.fn(async () => ({ skills: [] }));
  store.endpoints.tree = vi.fn(async () => ({}));
  await store.openSideSession('missing');
  expect(store.activeSessionId.value).toBe('s1');
  expect(store.prompt.value).toBe('Main draft');
  await store.openSideSession('s2');
  expect(store.activeSessionId.value).toBe('s2');
  expect(store.modal.value).toBe('');
  expect(readDrafts(localStorage, store.keys.draftMessages)).toContainEqual(
    expect.objectContaining({ sessionId: 's1', content: 'Main draft' }),
  );
});

it.each(['notify', undefined] as const)(
  'uses the SSE receipt without flashing the raw action result (%s)',
  async (action) => {
    const pending = deferred<Record<string, unknown>>();
    const result = { response: 'raw action summary', receipt: queued.receipt };
    store.endpoints.startSideQuestion = vi.fn(
      async () => new Response(`data: ${JSON.stringify({ type: 'done', result })}\n\n`),
    );
    store.endpoints.sideQuestionState = vi.fn(() => pending.promise);
    const responses: string[] = [];
    const stop = store.sideQuestion.subscribe((state) => responses.push(state.response));
    const asking = store.askSideQuestion(question, action, 'r1');
    await vi.waitFor(() => expect(store.endpoints.sideQuestionState).toHaveBeenCalled());
    expect(store.sideQuestion.value.history.at(-1)?.receipt).toEqual(queued.receipt);
    pending.reject(new Error('history unavailable'));
    await asking;
    stop();
    expect(responses).not.toContain(result.response);
    expect(store.sideQuestion.value.history.at(-1)?.receipt).toEqual(queued.receipt);
    expect(store.sideQuestion.value.running).toBe(false);
  },
);

it('keeps a synthetic answer that was not appended to history', async () => {
  store.endpoints.startSideQuestion = vi.fn(
    async () =>
      new Response('data: {"type":"done","result":{"synthetic":true,"response":"Fallback"}}\n\n'),
  );
  store.endpoints.sideQuestionState = vi.fn(async () => ({ history: [] }));
  await store.askSideQuestion(question);
  expect(store.sideQuestion.value).toMatchObject({
    question,
    response: 'Fallback',
    running: false,
    history: [],
  });
});

it('aborts an unacknowledged action without sending a blind cancellation', async () => {
  const pending = deferred<Response>();
  const post = vi.spyOn(store.endpoints, 'startSideQuestion').mockReturnValue(pending.promise);
  const cancel = vi.spyOn(store.endpoints, 'cancelSideQuestion');
  const asking = store.askSideQuestion(question, 'start');
  await vi.waitFor(() => expect(post).toHaveBeenCalled());
  store.cancelSideQuestion();
  expect(post.mock.calls[0][4]?.aborted).toBe(true);
  expect(cancel).not.toHaveBeenCalled();
  pending.resolve(done());
  await asking;
  expect(store.sideQuestion.value.history).toEqual([]);
});

it('fences cancellation to the recovered generation', async () => {
  store.endpoints.sideQuestionState = vi.fn(async () => ({
    running: true,
    generation: 11,
    question,
  }));
  const cancel = vi.spyOn(store.endpoints, 'cancelSideQuestion').mockResolvedValue(new Response());
  store.openSideQuestion();
  await vi.waitFor(() => expect(store.sideQuestion.value.running).toBe(true));
  store.cancelSideQuestion();
  expect(cancel).toHaveBeenCalledExactlyOnceWith('s1', 11);
});

it.each([undefined, 'start'] as const)(
  'recovers an accepted action after a dropped SSE frame (%s)',
  async (action) => {
    const receipt = { ...started.receipt, generation: 7 };
    store.endpoints.startSideQuestion = vi.fn(
      async () =>
        new Response('data: {"type":"usage"}\n\n', { headers: { 'x-side-generation': '7' } }),
    );
    store.endpoints.sideQuestionState = vi.fn(async () => ({ history: [{ ...started, receipt }] }));
    await store.askSideQuestion(question, action);
    expect(store.sideQuestion.value).toMatchObject({
      running: false,
      question: '',
      error: '',
      history: [{ receipt }],
    });
    expect(store.endpoints.startSideQuestion).toHaveBeenCalledTimes(1);
    expect(store.refreshSidebar).toHaveBeenCalledTimes(1);
  },
);

it('does not mistake an earlier identical request for a lost action', async () => {
  store.endpoints.startSideQuestion = vi.fn(
    async () => new Response('', { headers: { 'x-side-generation': '8' } }),
  );
  store.endpoints.sideQuestionState = vi.fn(async () => ({
    history: [{ ...started, receipt: { ...started.receipt, generation: 7 } }],
  }));
  await store.askSideQuestion(question, 'start');
  expect(store.sideQuestion.value.error).toContain('before completion');
});

it('stops polling when another client clears history', async () => {
  vi.useFakeTimers();
  store.endpoints.sideQuestionState = vi
    .fn()
    .mockResolvedValueOnce({ history: [queued] })
    .mockResolvedValue({ history: [] });
  store.openSideQuestion();
  await vi.dynamicImportSettled();
  await vi.advanceTimersByTimeAsync(30000);
  expect(store.endpoints.sideQuestionState).toHaveBeenCalledTimes(2);
  expect(store.sideQuestion.value.history).toEqual([]);
});

it('reconciles a cancellation that reached the server after dispatch', async () => {
  const receipt = { ...started.receipt, generation: 9 };
  store.endpoints.sideQuestionState = vi
    .fn()
    .mockResolvedValueOnce({ generation: 9, running: true, question })
    .mockResolvedValue({ history: [{ ...started, receipt }] });
  store.endpoints.cancelSideQuestion = vi.fn(async () => new Response());
  store.openSideQuestion();
  await vi.waitFor(() => expect(store.sideQuestion.value.running).toBe(true));
  store.cancelSideQuestion();
  store.setSideQuestionDraft('Keep typing');
  await vi.waitFor(() => expect(store.sideQuestion.value.history.at(-1)?.receipt).toEqual(receipt));
  expect(store.sideQuestion.value.draft).toBe('Keep typing');
  expect(store.refreshSidebar).toHaveBeenCalledTimes(1);
});
