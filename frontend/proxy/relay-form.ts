import type { ProxyClient, ProxyHeaderRule, ProxyRoute, ProxyState } from '../src/api/proxy-client';
import {
  actions,
  button,
  check,
  clearPassword,
  el,
  field,
  input,
  select,
  type UIContext,
} from './dom';
import { requireProviderName, slugPattern } from './provider-name';
import {
  credentialHeaders,
  headerToken,
  RelayFieldError,
  relaySubmit,
  validHeaderName,
  validHeaderValue,
} from './relay-fields';

const lines = (text: string) =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);

// Inspect the supplied path before URL normalizes dot segments and backslashes.
function safeUpstreamPath(path: string): boolean {
  for (let depth = 0; depth < 4; depth++) {
    if (
      !validHeaderValue(path, 8192) ||
      /[\t\\]/.test(path) ||
      path.split('/').some((part) => part === '.' || part === '..')
    )
      return false;
    if (depth === 0 && /%(?![\da-f]{2})/i.test(path)) return false;
    const decoded = path.replace(/%([\da-f]{2})/gi, (_, byte: string) =>
      String.fromCharCode(parseInt(byte, 16)),
    );
    if (decoded === path) return true;
    path = decoded;
  }
  return false;
}

function validRelayUpstream(value: string): boolean {
  const parts = /^https:\/\/([^/?#]+)([^?#]*)$/.exec(value);
  if (!parts || /[@\\\s]/.test(parts[1]) || !safeUpstreamPath(parts[2])) return false;
  try {
    const url = new URL(value);
    return !!url.hostname && url.port !== '0';
  } catch {
    return false;
  }
}

function relayAllow(value: string): string[] {
  const entries = lines(value);
  if (!entries.length) throw new RelayFieldError('Enter at least one allow entry.');
  if (entries.length > 128) throw new RelayFieldError('Enter at most 128 allow entries.');
  const seen = new Set<string>();
  for (const entry of entries) {
    const [method, pattern, ...extra] = entry.split(' ');
    const path = pattern?.startsWith('=') ? pattern.slice(1) : pattern?.replace(/\/\*$/, '/');
    if (method === 'TRACE' || method === 'CONNECT')
      throw new RelayFieldError(`${method} is not allowed on relays.`);
    if (
      !headerToken.test(method) ||
      method !== method.toUpperCase() ||
      method.includes('*') ||
      extra.length ||
      !path?.startsWith('/') ||
      /[%?#* ]/.test(path) ||
      path.includes('//') ||
      !safeUpstreamPath(path) ||
      seen.has(entry)
    ) {
      throw new RelayFieldError(
        'Enter unique allow entries: METHOD /prefix, METHOD =/exact, or METHOD /prefix/*. Use an uppercase method and an unescaped path.',
      );
    }
    seen.add(entry);
  }
  return entries;
}

function group(title: string, ...children: (Node | string)[]): HTMLFieldSetElement {
  const section = el('fieldset', el('legend', title), ...children);
  return section;
}

function grid(...children: Node[]): HTMLElement {
  const box = el('div', ...children);
  box.className = 'route-form-grid';
  return box;
}

function tokenFields(route?: ProxyRoute) {
  const header = input(route?.caller_auth.header || 'Authorization');
  const prefix = input(route?.caller_auth.prefix ?? 'Bearer ');
  const choices: [string, string][] = [
    ['Authorization', 'Authorization (Bearer)'],
    ['Api-Key', 'Api-Key'],
    ['X-Api-Key', 'X-Api-Key'],
    ['custom', 'Custom'],
  ];
  const known = choices
    .slice(0, -1)
    .find(([name]) => header.value.toLowerCase() === name.toLowerCase());
  const choice = select(choices, known?.[0] ?? 'custom');
  const custom = field('Custom client token header', header);
  custom.hidden = choice.value !== 'custom';
  choice.addEventListener('change', () => {
    custom.hidden = choice.value !== 'custom';
    header.value = custom.hidden ? choice.value : '';
    prefix.value = choice.value === 'Authorization' ? 'Bearer ' : '';
    if (!custom.hidden) header.focus();
  });
  return {
    header,
    prefix,
    fields: group(
      'Client authentication',
      grid(
        field('Client token header', choice),
        field(
          'Client token prefix',
          prefix,
          'Include any trailing space, such as after Bearer. Leave blank for a bare token.',
        ),
        custom,
      ),
    ),
  };
}

function fixedHeaders(saved: [string, ProxyHeaderRule][]) {
  const rows = el('div');
  const controls: { header: HTMLInputElement; value: HTMLInputElement }[] = [];
  function add(name = '', value = '', focus = false) {
    const row = { header: input(name), value: input(value) };
    controls.push(row);
    const remove = button('Remove', () => {
      controls.splice(controls.indexOf(row), 1);
      node.remove();
      addButton.focus();
    });
    const node = grid(
      field('Fixed header name', row.header),
      field('Fixed header value', row.value),
      actions(remove),
    );
    rows.append(node);
    if (focus) row.header.focus();
  }
  const addButton = button('Add fixed header', () => add('', '', true));
  for (const [name, rule] of saved) add(name, rule.value);
  return {
    controls,
    fields: group(
      'Fixed headers',
      el('p', 'The proxy sets these literal values for all clients. Do not enter keys here.'),
      rows,
      addButton,
    ),
  };
}

function upstreamKey(
  state: ProxyState,
  saved: [string, ProxyHeaderRule] | undefined,
  editing: boolean,
) {
  const [name, rule] = saved ?? ['Authorization', { prefix: 'Bearer ' }];
  const header = input(name);
  const prefix = input(rule.prefix ?? '');
  const password = input('', 'password');
  const source = select(
    [
      ...(editing ? [] : [['new', 'Enter a new API key'] as [string, string]]),
      ['existing', 'Use a stored secret'],
      ['none', 'No upstream key'],
    ],
    editing ? (saved ? 'existing' : 'none') : 'new',
  );
  const choices = state.secrets.map(({ name }): [string, string] => [name, name]);
  if (rule.secret && !choices.some(([name]) => name === rule.secret))
    choices.push([rule.secret, `${rule.secret} (unavailable)`]);
  const secret = select([['', 'Choose a secret'], ...choices], rule.secret ?? '');
  const secretField = field(
    'Stored secret',
    secret,
    editing ? 'Add or rotate write-only keys on the Secrets page.' : '',
  );
  const passwordField = field('Upstream key value', password, 'Stored as a write-only secret.');
  const headerFields = grid(
    field('Upstream key header', header),
    field('Upstream key prefix', prefix),
  );
  function sync() {
    headerFields.hidden = source.value === 'none';
    secretField.hidden = source.value !== 'existing';
    passwordField.hidden = source.value !== 'new';
    if (passwordField.hidden) clearPassword(password);
  }
  source.addEventListener('change', sync);
  sync();
  return {
    source,
    header,
    prefix,
    password,
    secret,
    fields: group(
      'Upstream authentication',
      field('Upstream key source', source),
      headerFields,
      secretField,
      passwordField,
    ),
  };
}

export function relayForm(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  close: () => void,
  route?: ProxyRoute,
): HTMLFormElement {
  const name = input(route?.provider);
  name.readOnly = !!route;
  name.maxLength = 64;
  name.pattern = slugPattern;
  const label = input();
  const upstream = input(route?.upstream);
  upstream.placeholder = 'https://forum.example.com';
  const mount = input(route?.local_prefix);
  mount.placeholder = '/forum/';
  const [enabledLabel, enabled] = check('Relay enabled', route?.enabled ?? true);
  const token = tokenFields(route);
  const headers = Object.entries(route?.set_headers ?? {});
  const [primary, ...preserved] = headers.filter(([, rule]) => rule.secret !== undefined);
  const key = upstreamKey(state, primary, !!route);
  if (preserved.length)
    key.fields.append(
      el(
        'p',
        `Additional secret-backed headers from configuration are kept: ${preserved.map(([name]) => name).join(', ')}.`,
      ),
    );
  const fixed = fixedHeaders(headers.filter(([, rule]) => rule.value !== undefined));
  const slots = el('textarea');
  slots.rows = 3;
  slots.value = route?.client_values?.join('\n') ?? '';
  slots.placeholder = 'Api-Username';
  const allow = el('textarea');
  allow.rows = 4;
  allow.value = route?.allow?.join('\n') ?? '';
  allow.placeholder = 'GET /t/*\nPOST =/posts.json';
  const limit = input(route?.rate_limit_per_minute?.toString(), 'number');
  limit.min = '1';
  limit.max = '100000';
  const form = el(
    'form',
    grid(
      field('Relay name', name, 'The provider name is fixed after creation.'),
      ...(route ? [] : [field('Label (optional)', label)]),
    ),
    grid(
      field(
        'Upstream base URL',
        upstream,
        'One HTTPS host, optionally with a base path. No user info, query or fragment.',
      ),
      field('Local prefix', mount, 'Clients use this path on the proxy. Must end with /.'),
    ),
    ...(route ? [enabledLabel] : []),
    token.fields,
    key.fields,
    fixed.fields,
    group(
      'Per-client headers',
      field(
        'Per-client header names',
        slots,
        'One per line, up to 8. Set each value when approving a client. The proxy discards client-supplied values for managed headers.',
      ),
    ),
    group(
      'Request policy',
      field(
        'Allow entries',
        allow,
        'One per line: METHOD /prefix, METHOD =/exact, or METHOD /prefix/*. TRACE and CONNECT are not allowed. Unmatched requests are blocked.',
      ),
      field(
        'Rate limit per client per minute',
        limit,
        'Optional, 1–100000 requests. Leave blank for no proxy limit.',
      ),
      el(
        'p',
        'Path rules cannot see request bodies (for example, GraphQL or RPC actions). Endpoints that mint credentials can let clients keep access after you revoke their proxy token.',
      ),
    ),
  );
  if (route)
    form.append(
      el(
        'p',
        'Changing the upstream, managed headers, allow entries, or token header or prefix can require clients to be approved again.',
      ),
    );
  if (!route)
    name.addEventListener('input', () => {
      mount.placeholder = `/${name.value.trim() || 'forum'}/`;
    });
  function requireHeader(header: string) {
    if (!validHeaderName(header))
      throw new RelayFieldError('Enter a valid, non-reserved HTTP header name.');
  }
  const save = relaySubmit(
    form,
    context,
    async () => {
      const id = name.value.trim();
      if (!route) {
        try {
          requireProviderName(id, state);
        } catch (error) {
          if (!(error instanceof Error)) throw error;
          throw new RelayFieldError(error.message);
        }
      }
      if (!validRelayUpstream(upstream.value.trim()))
        throw new RelayFieldError(
          'Enter an HTTPS upstream URL with a safe base path and no user info, query or fragment.',
        );
      const local = mount.value.trim() || (!route ? `/${id}/` : '');
      if (
        local === '/' ||
        !local.startsWith('/') ||
        !local.endsWith('/') ||
        /[%?#\\\s]/.test(local) ||
        local.includes('//') ||
        !safeUpstreamPath(local)
      )
        throw new RelayFieldError('Enter a non-root local prefix ending in /, such as /forum/.');
      const callerAuth = { header: token.header.value.trim(), prefix: token.prefix.value };
      requireHeader(callerAuth.header);
      if (!validHeaderValue(callerAuth.prefix, Infinity))
        throw new RelayFieldError('Enter a valid client token prefix.');
      const allowed = relayAllow(allow.value);
      const slotNames = lines(slots.value);
      const rate = limit.value ? Number(limit.value) : undefined;
      if (
        limit.validity.badInput ||
        (rate !== undefined && (!Number.isInteger(rate) || rate < 1 || rate > 100000))
      )
        throw new RelayFieldError('Enter a whole-number rate limit between 1 and 100000.');
      let value: string | undefined;
      let secret: string | undefined;
      const substitutions = new Map<string, ProxyHeaderRule>(preserved);
      const managed = new Set(preserved.map(([header]) => header.toLowerCase()));
      function setHeader(header: string, rule: ProxyHeaderRule) {
        requireHeader(header);
        const lower = header.toLowerCase();
        if (managed.has(lower))
          throw new RelayFieldError(`Header ${header} is already configured.`);
        managed.add(lower);
        substitutions.set(header, rule);
      }
      if (key.source.value !== 'none') {
        if (key.source.value === 'new') {
          value = key.password.value;
          if (
            !value.trim() ||
            !validHeaderValue(value + key.prefix.value, 16384) ||
            /\$[({]/.test(value)
          )
            throw new RelayFieldError(
              'Enter a nonempty single-line API key without shell expansions (maximum 16 KiB with prefix).',
            );
        } else {
          secret = key.secret.value;
          if (!secret) throw new RelayFieldError('Choose a stored secret.');
        }
        if (!validHeaderValue(key.prefix.value, 16384))
          throw new RelayFieldError('Enter a valid upstream key prefix.');
        setHeader(key.header.value.trim(), {
          secret: secret ?? id,
          ...(key.prefix.value ? { prefix: key.prefix.value } : {}),
        });
      }
      for (const { header, value } of fixed.controls) {
        const name = header.value.trim();
        // Preserve existing literal configuration but do not encourage putting new keys in it.
        if (
          (credentialHeaders.has(name.toLowerCase()) ||
            name.toLowerCase() === callerAuth.header.toLowerCase()) &&
          route?.set_headers[name]?.value !== value.value
        )
          throw new RelayFieldError(
            `Use a stored secret instead of a new literal value for ${name}.`,
          );
        if (!validHeaderValue(value.value, 16384))
          throw new RelayFieldError(`Enter a valid literal value for ${name} (maximum 16 KiB).`);
        setHeader(name, { value: value.value });
      }
      if (slotNames.length > 8)
        throw new RelayFieldError('Enter no more than 8 per-client header names.');
      const reserved = new Set([...managed, ...credentialHeaders, callerAuth.header.toLowerCase()]);
      for (const slot of slotNames) {
        requireHeader(slot);
        const lower = slot.toLowerCase();
        if (reserved.has(lower))
          throw new RelayFieldError(`Per-client header ${slot} is a duplicate or already managed.`);
        reserved.add(lower);
      }
      const connection = {
        upstream: upstream.value.trim(),
        local_prefix: local,
        enabled: enabled.checked,
        caller_auth: callerAuth,
        set_headers: Object.fromEntries(substitutions),
        allow: allowed,
        client_values: slotNames.length ? slotNames : undefined,
        rate_limit_per_minute: rate,
      };
      if (route) {
        await api.config(
          state,
          state.routes.map((candidate) =>
            candidate.name === route.name ? { ...route, ...connection } : candidate,
          ),
        );
      } else {
        await api.createProvider(state.revision, {
          name: id,
          label: label.value.trim() || id,
          family: 'relay',
          route: connection,
          ...(value !== undefined ? { value } : {}),
          ...(secret ? { secret } : {}),
        });
        clearPassword(key.password);
      }
      await context.refresh(`route:${route?.name ?? id}`);
      context.announce(`${route ? 'Saved' : 'Created'} relay ${id}. No upstream request was made.`);
    },
    route ? 'Save relay' : 'Create relay',
  );
  // Curated validation/errors appear together below the fields rather than in browser bubbles.
  form.noValidate = true;
  form.append(
    actions(
      save,
      button('Cancel', () => {
        clearPassword(key.password);
        close();
      }),
    ),
  );
  return form;
}
