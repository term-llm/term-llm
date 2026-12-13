import { fireEvent, getByLabelText, getByRole, waitFor, within } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { ProxyClient, type ProxyState } from '../src/api/proxy-client';
import { mountProxy } from './app';

let dispose: (() => void) | undefined;
afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  window.history.replaceState(null, '', '/');
});

interface HeaderWrite {
  revision: number;
  strip_request_headers: string[];
}

async function setup(overrides: Partial<ProxyState> = {}) {
  window.history.replaceState(null, '', '/_proxy/?tab=admin');
  const snapshot: ProxyState = {
    defaults: null,
    providers: [],
    auth: 'bearer',
    mode: 'ui',
    revision: 7,
    csrf: 'state-csrf',
    routes: [],
    secrets: [],
    callers: [],
    admin_keys: [],
    strip_request_headers: [],
    ...overrides,
  };
  const readState = vi.fn(async () => Response.json(snapshot));
  const saveRules = vi.fn(async (body: HeaderWrite) => {
    snapshot.strip_request_headers = body.strip_request_headers;
    return Response.json({ revision: ++snapshot.revision });
  });
  const issueKey = vi.fn(async () =>
    Response.json(
      {
        key: { id: 'example-key', name: 'Build CI', created: 1700000000000 },
        token: 'sk-tlpadm-synthetic-show-once',
      },
      { status: 201 },
    ),
  );
  const reload = vi.fn(async () => new Response(null, { status: 204 }));
  const fetcher = vi.fn<typeof fetch>(async (url, init) => {
    if (url === '/_proxy/api/auth/status') return Response.json({ auth: snapshot.auth });
    if (url === '/_proxy/api/state') return readState();
    if (url === '/_proxy/api/strip-request-headers' && init?.method === 'PUT')
      return saveRules(JSON.parse(String(init.body)));
    if (url === '/_proxy/api/admin-keys' && init?.method === 'POST') return issueKey();
    if (url === '/_proxy/api/reload' && init?.method === 'POST') return reload();
    throw new Error(`Unexpected request: ${url}`);
  });
  const root = document.createElement('div');
  document.body.append(root);
  dispose = mountProxy(root, new ProxyClient(fetcher));
  const heading = () => getByRole(root, 'heading', { name: 'Request headers' });
  await waitFor(() => expect(heading()).toBeVisible());
  const card = () => within(heading().parentElement!);
  const textarea = () =>
    card().getByRole<HTMLTextAreaElement>('textbox', { name: 'Headers to remove' });
  const edit = (value: string) => fireEvent.input(textarea(), { target: { value } });
  const click = (name: string) => fireEvent.click(getByRole(root, 'button', { name }));
  const status = () => root.querySelector(':scope > [role=status]');
  const issueToken = () => {
    fireEvent.input(getByLabelText(root, 'API key name'), { target: { value: 'Build CI' } });
    click('Create API key');
  };
  return {
    root,
    snapshot,
    heading,
    textarea,
    edit,
    click,
    status,
    card,
    fetcher,
    saveRules,
    readState,
    reload,
    issueKey,
    issueToken,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

const save = 'Save header rules';
const discard = 'Discard changes';
const google = 'Google IAP';
const savedMessage = 'Header rules saved. Applies to new requests.';
const googleDraft =
  'X-Goog-Authenticated-User-Email\nX-Goog-Authenticated-User-Id\nX-Goog-IAP-JWT-Assertion';

it('starts empty, shows labelled help, and offers accessible draft-only quick adds and discard', async () => {
  const { card, textarea, click, edit, fetcher } = await setup();
  expect(textarea()).toHaveValue('');
  expect(textarea()).not.toHaveAttribute('placeholder');
  expect(textarea()).toHaveAttribute('spellcheck', 'false');
  expect(textarea()).toHaveAccessibleDescription(/Use X-Edge-Trace/);
  expect(card().getByRole('button', { name: save })).toBeDisabled();
  expect(card().getByRole('button', { name: discard })).toBeDisabled();
  const presets = within(card().getByRole('group', { name: 'Add a preset' }));
  for (const name of ['Cloudflare Tunnel', 'Tailscale Serve', 'AWS ALB sign-in', google]) {
    expect(presets.getByRole('button', { name })).toHaveAttribute('type', 'button');
  }
  const feedback = card().getByRole('status');
  click(google);
  expect(textarea()).toHaveValue(googleDraft);
  expect(feedback).toHaveTextContent('Added 3 Google IAP rules. Review and save to apply.');
  click(google);
  expect(textarea()).toHaveValue(googleDraft);
  expect(feedback).toHaveTextContent('Already covered. No changes.');
  const noRoom = Array.from({ length: 30 }, (_, i) => `X-Manual-${i}`).join('\n');
  edit(noRoom);
  click(google);
  expect(textarea()).toHaveValue(noRoom);
  expect(feedback).toHaveTextContent(
    'Remove 1 entry to add Google IAP without exceeding 32 rules.',
  );
  click(discard);
  expect(textarea()).toHaveValue('');
  expect(textarea()).toHaveFocus();
  expect(feedback).toHaveTextContent('Changes discarded.');
  expect(card().getByRole('button', { name: save })).toBeDisabled();
  expect(card().getByRole('button', { name: discard })).toBeDisabled();
  expect(fetcher).toHaveBeenCalledTimes(2); // auth and initial state only
});

it('warns when broadening an older Cloudflare list and leaves saved rules alone', async () => {
  const { card, textarea, click, saveRules } = await setup({
    strip_request_headers: ['CF-Ray', 'CF-Access-*', 'True-Client-IP'],
  });
  const original = 'CF-Ray\nCF-Access-*\nTrue-Client-IP';
  expect(textarea()).toHaveValue(original);
  click('Cloudflare Tunnel');
  expect(textarea()).toHaveValue(`${original}\nCF-*\nX-CF-*`);
  const feedback = card().getByRole('status');
  expect(feedback).toHaveTextContent('Added 2 Cloudflare Tunnel rules.');
  expect(feedback).toHaveTextContent('CF-* also removes Cloudflare AI Gateway headers.');
  click('Cloudflare Tunnel');
  expect(feedback).toHaveTextContent('Already covered. No changes.');
  expect(feedback).toHaveTextContent('Cloudflare AI Gateway');
  click(discard);
  expect(textarea()).toHaveValue(original);
  expect(feedback).not.toHaveTextContent('Cloudflare AI Gateway');
  expect(saveRules).not.toHaveBeenCalled();
});

it('saves only the edited rules, reconciles from state with focus, and clears with an empty list', async () => {
  const { root, card, textarea, heading, click, edit, status, saveRules } = await setup();
  const original = heading();
  click(google);
  edit(textarea().value.replace('X-Goog-Authenticated-User-Id', ' \tX-Manual-ID\t\n\n'));
  click(save);
  await waitFor(() => expect(status()).toHaveTextContent(savedMessage));
  expect(saveRules).toHaveBeenCalledExactlyOnceWith({
    revision: 7,
    strip_request_headers: [
      'X-Goog-Authenticated-User-Email',
      'X-Manual-ID',
      'X-Goog-IAP-JWT-Assertion',
    ],
  });
  const saved = 'X-Goog-Authenticated-User-Email\nX-Manual-ID\nX-Goog-IAP-JWT-Assertion';
  expect(original).not.toBeInTheDocument();
  expect(heading()).toHaveFocus();
  expect(textarea()).toHaveValue(saved);

  // A normal Admin refresh reads the same list, not a saved preset selection.
  const afterSave = heading();
  click('Refresh state');
  await waitFor(() => expect(afterSave).not.toBeInTheDocument());
  edit(`${saved}\n \t\n`);
  expect(card().getByRole('button', { name: save })).toBeDisabled();
  expect(card().getByRole('button', { name: discard })).toBeEnabled();
  edit(' \t\n');
  click(save);
  await waitFor(() => expect(status()).toHaveTextContent(savedMessage));
  expect(saveRules).toHaveBeenLastCalledWith({ revision: 8, strip_request_headers: [] });
  expect(getByRole(root, 'textbox', { name: 'Headers to remove' })).toHaveValue('');
});

it.each([
  [400, 'strip_request_headers entry 2: use a name or a single trailing *'],
  [409, 'Configuration changed in another tab; refresh before saving'],
] as const)('keeps the draft and focuses the error on %s', async (code, error) => {
  const { snapshot, card, textarea, readState, click, edit, status, saveRules } = await setup({
    strip_request_headers: ['X-Current'],
  });
  saveRules.mockResolvedValueOnce(Response.json({ error }, { status: code }));
  const draft = 'X-Manual\n\nX-Edge: secret-like-value';
  edit(draft);
  click(save);
  await waitFor(() => expect(status()).toHaveTextContent(error));
  expect(status()).toHaveFocus();
  expect(status()).not.toHaveTextContent('secret-like-value');
  expect(textarea()).toHaveValue(draft);
  expect(readState).toHaveBeenCalledOnce();
  if (code === 409) {
    expect(card().getByRole('button', { name: save })).toBeDisabled();
    snapshot.strip_request_headers = ['X-Updated-In-Another-Tab'];
    click('Refresh state');
    await waitFor(() => expect(textarea()).toHaveValue('X-Updated-In-Another-Tab'));
    expect(saveRules).toHaveBeenCalledOnce();
  } else {
    expect(card().getByRole('button', { name: save })).toBeEnabled();
    click(discard);
    expect(textarea()).toHaveValue('X-Current');
  }
});

it('disables the editor in flight and distinguishes a failed state refresh after a successful save', async () => {
  const { card, textarea, click, edit, status, readState, saveRules } = await setup();
  const response = deferred<Response>();
  saveRules.mockReturnValueOnce(response.promise);
  readState.mockRejectedValueOnce(new Error('network unavailable'));
  edit('X-Edited');
  click(save);
  expect(textarea()).toBeDisabled();
  for (const name of [save, discard, google])
    expect(card().getByRole('button', { name })).toBeDisabled();
  fireEvent.submit(textarea().form!);
  expect(saveRules).toHaveBeenCalledOnce();
  response.resolve(Response.json({ revision: 8 }));
  await waitFor(() =>
    expect(status()).toHaveTextContent(`${savedMessage} Could not refresh state.`),
  );
  expect(status()).toHaveFocus();
  expect(textarea()).toBeEnabled();
  expect(textarea()).toHaveValue('X-Edited');
  edit('X-Edited-Again');
  expect(card().getByRole('button', { name: save })).toBeDisabled();
  expect(saveRules).toHaveBeenCalledOnce();
});

it('does not save while a one-time key is pending or on screen', async () => {
  const { root, textarea, issueKey, issueToken, click, edit, status, saveRules } = await setup();
  const response = deferred<Response>();
  issueKey.mockReturnValueOnce(response.promise);
  edit('X-Edited');
  issueToken();
  click(save);
  expect(status()).toHaveTextContent(
    'Save or dismiss the one-time API key token before saving header rules.',
  );
  expect(saveRules).not.toHaveBeenCalled();
  response.resolve(Response.json({ key: { name: 'Build CI' }, token: 'synthetic-token' }));
  const token = await waitFor(() => getByLabelText(root, 'API key token'));
  click(save);
  expect(saveRules).not.toHaveBeenCalled();
  expect(token).toHaveValue('synthetic-token');
  expect(textarea()).toHaveValue('X-Edited');
});

it('does not refresh away a one-time key issued during a header rules save', async () => {
  const { root, issueToken, click, edit, status, readState, saveRules } = await setup();
  const response = deferred<Response>();
  saveRules.mockReturnValueOnce(response.promise);
  edit('X-Edited');
  click(save);
  issueToken();
  const token = await waitFor(() => getByLabelText(root, 'API key token'));
  await waitFor(() => expect(readState).toHaveBeenCalledTimes(2)); // initial load and key reconciliation
  response.resolve(Response.json({ revision: 8 }));
  await waitFor(() => expect(status()).toHaveTextContent(`${savedMessage} Save or dismiss`));
  expect(token).toHaveValue('sk-tlpadm-synthetic-show-once');
  expect(token).toBeVisible();
  expect(readState).toHaveBeenCalledTimes(2);
});

it('shows active file rules without an editor and keeps them when reload fails', async () => {
  const { card, click, reload, status, snapshot } = await setup({
    mode: 'file',
    strip_request_headers: ['X-First', 'X-Second-*'],
  });
  const visibleRules = () => card().getByText('X-First X-Second-*');
  expect(visibleRules()).toBeVisible();
  expect(card().queryByRole('textbox')).toBeNull();
  expect(card().queryByRole('button')).toBeNull();
  expect(card().getByText(/in your proxy YAML/)).toHaveTextContent(
    'Edit strip_request_headers in your proxy YAML, then choose Reload file.',
  );
  expect(card().getByRole('link', { name: /example rules/ })).toHaveAttribute(
    'href',
    'https://term-llm.com/guides/credential-proxy/#removing-incoming-request-headers',
  );
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  reload.mockResolvedValueOnce(new Response(null, { status: 400 }));
  click('Reload file');
  await waitFor(() => expect(status()).toHaveTextContent('Invalid input'));
  expect(visibleRules()).toBeVisible();
  snapshot.strip_request_headers = [];
  click('Reload file');
  await waitFor(() => expect(card().getByText('No additional headers removed.')).toBeVisible());
});
