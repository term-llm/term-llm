import type { ProxyClient, ProxyRelayPreview, ProxyState } from '../src/api/proxy-client';
import { clientLabel, duplicateSuffixes, sortCallers } from './client-list';
import { actions, badge, el, field, input, select, type UIContext } from './dom';
import { headerToken, RelayFieldError, relaySubmit } from './relay-fields';

const reasons: Record<NonNullable<ProxyRelayPreview['reason']>, string> = {
  query_rejected: 'The query is malformed or contains a managed credential parameter.',
  client_revoked: 'This client token was revoked.',
  needs_approval: 'This client needs approval for the current relay settings.',
  route_disabled: 'This relay is disabled.',
  policy_denied: 'No allow entry matches this method and path.',
};

export function relayPreview(
  provider: string,
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
): HTMLElement {
  const panel = el(
    'section',
    el('h3', 'Dry run'),
    el(
      'p',
      'Check what a request would do without contacting the upstream or using rate-limit capacity.',
    ),
  );
  panel.className = 'provider-section';
  if (!state.callers.length) {
    panel.append(el('p', 'Create a client before running a preview.'));
    return panel;
  }
  const labels = duplicateSuffixes(state.callers);
  const client = select([
    ['', 'Choose a client'],
    ...sortCallers(state.callers).map((caller): [string, string] => [
      caller.id,
      `${clientLabel(caller, labels)}${caller.revoked ? ' (revoked)' : ''}`,
    ]),
  ]);
  const method = input('GET');
  method.maxLength = 64;
  const path = input('/');
  const controls = el(
    'div',
    field('Client', client),
    field('HTTP method', method),
    field(
      'Path relative to the relay mount',
      path,
      'For example, /t/123?sort=date. Do not include the local prefix.',
    ),
  );
  controls.className = 'route-form-grid';
  const form = el('form', controls);
  const result = el('div');
  result.setAttribute('aria-live', 'polite');
  form.addEventListener('input', () => result.replaceChildren());
  const run = relaySubmit(
    form,
    context,
    async () => {
      result.replaceChildren();
      if (!client.value) throw new RelayFieldError('Choose a client to preview.');
      const verb = method.value.trim().toUpperCase();
      if (
        !headerToken.test(verb) ||
        verb.length > 64 ||
        !path.value.startsWith('/') ||
        path.value.includes('#')
      )
        throw new RelayFieldError(
          'Enter a valid HTTP method and a slash-rooted path without a fragment.',
        );
      const out = await api.previewRelay(provider, client.value, verb, path.value);
      result.append(
        el(
          'p',
          badge(out.allowed ? 'Allowed' : 'Denied', out.allowed ? 'ok' : 'bad'),
          ...(out.reason ? [' ', reasons[out.reason]] : []),
        ),
      );
      result.append(el('p', 'Matched entry: ', el('code', out.matched_entry ?? 'None')));
      if (out.upstream_url) result.append(el('p', 'Upstream URL: ', el('code', out.upstream_url)));
      const headers = Object.entries(out.managed_headers);
      result.append(
        el('p', el('strong', 'Managed headers')),
        headers.length
          ? el('pre', headers.map(([name, value]) => `${name}: ${value}`).join('\n'))
          : el('p', 'None'),
      );
    },
    'Preview request',
  );
  form.append(actions(run), result);
  panel.append(form);
  return panel;
}
