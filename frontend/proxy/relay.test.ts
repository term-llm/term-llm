import { afterEach, expect, it, vi } from 'vitest';
import {
  fireEvent,
  getByLabelText,
  getByRole,
  getByText,
  queryByRole,
  waitFor,
} from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyAdminRoute,
  type ProxyCaller,
  type ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import { routesView } from './routes';
import { callersView } from './security';

const route: ProxyAdminRoute = {
  name: 'forum-route',
  provider: 'forum',
  upstream: 'https://forum.example.test/api',
  local_prefix: '/discuss/',
  enabled: true,
  allow_insecure_http: false,
  profile: '',
  serves: [],
  caller_auth: { header: 'Api-Key', prefix: 'Token ' },
  set_headers: { 'Api-Key': { secret: 'private-secret-ref' }, 'X-Tenant': { value: 'example' } },
  allow: ['GET /t/*'],
  client_values: ['Api-Username', 'X-Team'],
  rate_limit_per_minute: 30,
};
const alice: ProxyCaller = {
  id: 'c_alice',
  name: 'Alice',
  created: 1,
  grants: [],
  created_by: '',
  external_id: '',
  revoked: false,
};
const granted: ProxyCaller = {
  ...alice,
  grants: [route.name],
  client_values: { [route.name]: { 'Api-Username': 'alice', 'X-Team': 'ops' } },
};
const state: ProxyState = {
  mode: 'ui',
  auth: 'bearer',
  revision: 4,
  csrf: 'test',
  defaults: null,
  admin_keys: [],
  routes: [route],
  secrets: [{ name: 'private-secret-ref', source: 'stored', routes: [route.name] }],
  callers: [alice],
  providers: [
    {
      id: 'forum',
      label: 'Discourse',
      family: 'relay',
      routes: [route.name],
      status: 'green',
      reason: '',
      testable: true,
    },
  ],
};

function setup(snapshot = state, view = routesView) {
  const api = new ProxyClient(vi.fn());
  const context: UIContext = {
    run: async (action) => {
      await action();
      return true;
    },
    refresh: vi.fn().mockResolvedValue(undefined),
    announce: vi.fn(),
    toast: vi.fn(),
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
  const root = view(snapshot, api, context);
  document.body.append(root);
  return { root, api, context };
}

function fill(root: HTMLElement, label: string, value: string) {
  fireEvent.input(getByLabelText(root, label, { exact: true }), { target: { value } });
}
function click(root: HTMLElement, name: string) {
  fireEvent.click(getByRole(root, 'button', { name }));
}
function submit(root: HTMLElement, name: string) {
  fireEvent.submit(getByRole(root, 'button', { name }).closest('form')!);
}
function openTab(root: HTMLElement, name: string) {
  fireEvent.click(getByRole(root, 'tab', { name }));
  return getByRole(root, 'tabpanel', { name });
}

afterEach(() => document.body.replaceChildren());

it('sets up a relay from the picker, validates before saving, and displays curated errors inline', async () => {
  const { root, api, context } = setup();
  const create = vi
    .spyOn(api, 'createProvider')
    .mockRejectedValueOnce(new ProxyAPIError(400, 'route prefix is reserved'))
    .mockResolvedValue({ revision: 5 });
  click(root, 'Add provider');
  const section = getByRole(root, 'region', { name: 'Relay' });
  expect(section).toHaveTextContent('the proxy swaps it for your key on the way to one fixed host');
  click(section, 'Relay to an HTTPS API');
  fill(root, 'Relay name', 'forum-test');
  expect(getByLabelText(root, 'Client token prefix')).toHaveValue('Bearer ');
  for (const upstream of [
    'http://example.test',
    'srv://example.test',
    'https://user@example.test',
    'https://example.test?',
    'https://example.test:0',
    'https://example.test/%252e%252e/escape',
  ]) {
    fill(root, 'Upstream base URL', upstream);
    submit(root, 'Create relay');
    await waitFor(() =>
      expect(getByRole(root, 'alert')).toHaveTextContent('Enter an HTTPS upstream URL'),
    );
  }
  fill(root, 'Upstream base URL', 'https://example.test:8443/api');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('at least one allow entry'),
  );
  fill(root, 'Allow entries', 'TRACE /*');
  submit(root, 'Create relay');
  await waitFor(() => expect(getByRole(root, 'alert')).toHaveTextContent('TRACE is not allowed'));
  fill(root, 'Allow entries', 'GET /t/*\nPOST =/posts.json');
  fill(root, 'Rate limit per client per minute', '100001');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('whole-number rate limit'),
  );
  fill(root, 'Rate limit per client per minute', '30');
  fireEvent.change(getByLabelText(root, 'Client token header', { exact: true }), {
    target: { value: 'Api-Key' },
  });
  fill(root, 'Upstream key header', 'Api-Key');
  fill(root, 'Upstream key prefix', '');
  fill(root, 'Upstream key value', 'one-time-input');
  click(root, 'Add fixed header');
  fill(root, 'Fixed header name', 'X-Tenant');
  fill(root, 'Fixed header value', 'example');
  fill(root, 'Per-client header names', 'api-key');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('duplicate or already managed'),
  );
  expect(create).not.toHaveBeenCalled();
  fill(root, 'Per-client header names', 'Api-Username');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('route prefix is reserved'),
  );
  submit(root, 'Create relay');
  expect(create).toHaveBeenLastCalledWith(4, {
    family: 'relay',
    name: 'forum-test',
    label: 'forum-test',
    value: 'one-time-input',
    route: {
      local_prefix: '/forum-test/',
      upstream: 'https://example.test:8443/api',
      enabled: true,
      caller_auth: { header: 'Api-Key', prefix: '' },
      set_headers: { 'Api-Key': { secret: 'forum-test' }, 'X-Tenant': { value: 'example' } },
      allow: ['GET /t/*', 'POST =/posts.json'],
      client_values: ['Api-Username'],
      rate_limit_per_minute: 30,
    },
  });
  await waitFor(() => expect(context.refresh).toHaveBeenCalledWith('route:forum-test'));
  expect(getByLabelText(root, 'Upstream key value')).toHaveValue('');
});

it('groups relays and offers relay-only connection settings and masked dry run', async () => {
  const { root, api, context } = setup();
  expect(
    getByRole(getByRole(root, 'list', { name: 'Relay' }), 'button', { name: /forum/ }),
  ).toHaveAttribute('aria-current', 'true');
  expect(queryByRole(root, 'tab', { name: 'Client config' })).toBeNull();
  expect(queryByRole(root, 'button', { name: 'Test connection' })).toBeNull();
  const settings = openTab(root, 'Settings');
  expect(getByRole(settings, 'button', { name: 'Delete provider forum' })).toBeVisible();
  const connection = openTab(root, 'Connection');
  click(connection, 'Edit forum-route');
  expect(getByLabelText(connection, 'Stored secret')).toHaveValue('private-secret-ref');
  expect(getByLabelText(connection, 'Upstream key prefix')).toHaveValue('');
  const config = vi.spyOn(api, 'config').mockResolvedValue();
  fill(connection, 'Rate limit per client per minute', '42');
  submit(connection, 'Save relay');
  expect(config).toHaveBeenCalledWith(state, [{ ...route, rate_limit_per_minute: 42 }]);
  await waitFor(() =>
    expect(context.announce).toHaveBeenCalledWith(
      'Saved relay forum. No upstream request was made.',
    ),
  );
  click(connection, 'Cancel');
  const preview = vi
    .spyOn(api, 'previewRelay')
    .mockResolvedValueOnce({
      allowed: false,
      reason: 'needs_approval',
      managed_headers: { 'Api-Key': '[redacted]' },
    })
    .mockResolvedValue({
      allowed: true,
      matched_entry: 'GET /t/*',
      upstream_url: 'https://forum.example.test/api/t/123?sort=date',
      managed_headers: { 'Api-Key': '[redacted]' },
    });
  fireEvent.change(getByLabelText(connection, 'Client', { exact: true }), {
    target: { value: alice.id },
  });
  fill(connection, 'Path relative to the relay mount', '/t/123?sort=date');
  submit(connection, 'Preview request');
  expect(preview).toHaveBeenCalledWith('forum', 'c_alice', 'GET', '/t/123?sort=date');
  await waitFor(() => expect(connection).toHaveTextContent('This client needs approval'));
  submit(connection, 'Preview request');
  await waitFor(() =>
    expect(connection).toHaveTextContent('https://forum.example.test/api/t/123?sort=date'),
  );
  expect(connection).toHaveTextContent('Api-Key: [redacted]');
  expect(connection).toHaveTextContent('Matched entry: GET /t/*');
});

it('requires all relay slots and sends provider-scoped approval values', async () => {
  const { root, api } = setup();
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  const summary = getByText(root, 'Approve Alice', { selector: 'summary' });
  const section = summary.closest('details')!;
  section.open = true;
  fill(section, 'Api-Username', 'alice');
  submit(section, 'Approve');
  await waitFor(() =>
    expect(getByRole(section, 'alert')).toHaveTextContent('Enter a value for X-Team'),
  );
  expect(approve).not.toHaveBeenCalled();
  fill(section, 'X-Team', 'ops');
  submit(section, 'Approve');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [{ id: 'forum', approved: true, client_values: { 'Api-Username': 'alice', 'X-Team': 'ops' } }],
    4,
  );
});

it('re-approves an existing relay client without issuing a token and shows existing-token instructions', () => {
  const { root, api } = setup({ ...state, callers: [granted] });
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  const create = vi.spyOn(api, 'createProviderCaller');
  const row = getByRole(root, 'form', { name: 'Update Alice’s relay values' });
  expect(getByLabelText(row, 'Api-Username')).toHaveValue('alice');
  fill(row, 'Api-Username', 'alice-new');
  submit(row, 'Save values & re-approve');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [
      {
        id: 'forum',
        approved: true,
        client_values: { 'Api-Username': 'alice-new', 'X-Team': 'ops' },
      },
    ],
    4,
  );
  expect(create).not.toHaveBeenCalled();
  expect(root.querySelector('.relay-handoff')).toHaveTextContent('Api-Key: Token <token>');
  expect(queryByRole(root, 'heading', { name: 'Copy this token now' })).toBeNull();
});

it.each(['Providers', 'Clients'])(
  'shows relay connection details with the one-time token from %s',
  async (page) => {
    const { root, api } = setup(
      { ...state, callers: [] },
      page === 'Clients' ? callersView : routesView,
    );
    const create = vi
      .spyOn(api, 'createProviderCaller')
      .mockResolvedValue({ token: 'tlp_client-token', caller: granted });
    if (page === 'Clients') fireEvent.click(getByRole(root, 'checkbox', { name: 'forum' }));
    fill(root, 'Client name', 'Alice');
    fill(root, 'Api-Username', 'alice');
    fill(root, 'X-Team', 'ops');
    submit(root, 'Create client');
    expect(create).toHaveBeenCalledWith('Alice', ['forum'], 4, granted.client_values);
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Copy this token now' })).toBeVisible(),
    );
    expect(root.querySelector('.caller-token')).toHaveValue('tlp_client-token');
    const handoff = root.querySelector('.relay-handoff');
    expect(handoff).toHaveTextContent(`${location.origin}/discuss/`);
    expect(handoff).toHaveTextContent('Api-Key: Token <token>');
    expect(handoff).toHaveTextContent('Api-Key (value hidden)');
    expect(handoff).toHaveTextContent('Api-Username: alice');
    expect(handoff).toHaveTextContent('X-Tenant: example');
    expect(handoff).not.toHaveTextContent('private-secret-ref');
    expect(root).not.toHaveTextContent('TERM_LLM_PROXY_TOKEN');
    expect(queryByRole(root, 'button', { name: 'Copy YAML' })).toBeNull();
  },
);

it('re-approves changed values from Clients and supports an explicitly empty slot', async () => {
  const { root, api } = setup({ ...state, callers: [granted] }, callersView);
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  fireEvent.click(root.querySelector('.client-toggle')!);
  const editor = root.querySelector<HTMLElement>('.client-detail form')!;
  fill(editor, 'X-Team', '');
  submit(editor, 'Save approvals');
  await waitFor(() =>
    expect(getByRole(editor, 'alert')).toHaveTextContent('Enter a value for X-Team'),
  );
  expect(approve).not.toHaveBeenCalled();
  fireEvent.click(getByRole(editor, 'checkbox', { name: 'Send an empty value for X-Team' }));
  submit(editor, 'Save approvals');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [{ id: 'forum', approved: true, client_values: { 'Api-Username': 'alice', 'X-Team': '' } }],
    4,
  );
});
