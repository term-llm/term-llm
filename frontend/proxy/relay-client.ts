import type { ProxyClientValues, ProxyRoute } from '../src/api/proxy-client';
import { check, el, field, input } from './dom';
import { type ProviderGroup } from './provider-groups';
import { credentialHeaders, RelayFieldError, validHeaderValue } from './relay-fields';

export function relayRoute(group: ProviderGroup): ProxyRoute | undefined {
  return group.family === 'relay' ? group.routes[0] : undefined;
}

export function relaySlotFields(
  route: ProxyRoute,
  saved?: ProxyClientValues,
  title = 'Per-client headers',
) {
  const names = route.client_values ?? [];
  if (!names.length) return undefined;
  const fields = el('fieldset', el('legend', title));
  fields.className = 'relay-fieldset';
  const controls = names.map((name) => {
    const value = Object.hasOwn(saved ?? {}, name) ? saved?.[name] : undefined;
    const control = input(value);
    const [emptyLabel, empty] = check(`Send an empty value for ${name}`, value === '');
    const sync = () => {
      emptyLabel.hidden = control.value !== '';
    };
    control.addEventListener('input', sync);
    sync();
    fields.append(field(name, control), emptyLabel);
    return { name, control, empty, value, sync };
  });
  return {
    fields,
    changed: () =>
      controls.some(
        ({ control, value, empty }) =>
          (control.value || (empty.checked ? '' : undefined)) !== value,
      ),
    read: (): ProxyClientValues =>
      Object.fromEntries(
        controls.map(({ name, control, empty }) => {
          const value = control.value;
          if (!value && !empty.checked)
            throw new RelayFieldError(
              `Enter a value for ${name}, or explicitly select an empty value.`,
            );
          if (!validHeaderValue(value, 1024) || /\$[({]/.test(value))
            throw new RelayFieldError(
              `Enter a valid ${name} value (maximum 1 KiB, no shell expansions).`,
            );
          return [name, value];
        }),
      ),
    reset: () =>
      controls.forEach(({ control, empty, value, sync }) => {
        control.value = value ?? '';
        empty.checked = value === '';
        sync();
      }),
  };
}

/** Connection instructions carry no client token or upstream secret. */
export function relayHandoff(
  route: ProxyRoute,
  origin: string,
  values?: ProxyClientValues,
): HTMLElement {
  const managed = Object.entries(route.set_headers).map(([name, rule]) => {
    const lower = name.toLowerCase();
    const hidden =
      rule.secret !== undefined ||
      credentialHeaders.has(lower) ||
      lower === route.caller_auth.header.toLowerCase();
    return el('li', el('code', name), hidden ? ' (value hidden)' : `: ${rule.value ?? ''}`);
  });
  for (const name of route.client_values ?? []) {
    if (values && Object.hasOwn(values, name))
      managed.push(el('li', el('code', name), `: ${values[name] || '(empty)'}`));
  }
  const details = el(
    'div',
    el('p', el('strong', 'Base URL: '), el('code', `${origin}${route.local_prefix}`)),
    el(
      'p',
      el('strong', 'Send the client token in: '),
      el('code', `${route.caller_auth.header}: ${route.caller_auth.prefix}<token>`),
      route.caller_auth.prefix ? '' : ' (no prefix)',
    ),
    ...(managed.length
      ? [
          el('p', 'The proxy sets these upstream headers; do not send values for them yourself.'),
          el('ul', ...managed),
        ]
      : []),
  );
  details.className = 'relay-handoff wrap-anywhere';
  return details;
}
