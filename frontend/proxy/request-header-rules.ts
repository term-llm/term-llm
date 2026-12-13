import { ProxyAPIError, type ProxyClient, type ProxyState } from '../src/api/proxy-client';
import { actions, button, el, field, keyedCard, type UIContext } from './dom';
import {
  addRequestHeaderPreset,
  requestHeaderEntries,
  requestHeaderPresets,
} from './request-header-presets';

const focusKey = 'request-headers';
const savedMessage = 'Header rules saved. Applies to new requests.';
const tokenRefreshMessage = `${savedMessage} Save or dismiss the one-time API key token to refresh state.`;

export function requestHeaderRulesView(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
): HTMLElement {
  const rules = state.strip_request_headers ?? [];
  const view = keyedCard(
    focusKey,
    'Request headers',
    el(
      'p',
      'Remove incoming headers from all provider and relay requests, except native tunnels. The proxy adds its own configured headers afterwards.',
    ),
  );
  if (state.mode === 'file') {
    const guide = el('a', 'See example rules in the deployment guide');
    guide.href = 'https://term-llm.com/guides/credential-proxy/#removing-incoming-request-headers';
    guide.target = '_blank';
    guide.rel = 'noopener noreferrer';
    view.append(
      rules.length ? el('pre', rules.join('\n')) : el('p', 'No additional headers removed.'),
      el(
        'p',
        'Edit ',
        el('code', 'strip_request_headers'),
        ' in your proxy YAML, then choose Reload file. ',
        guide,
        '.',
      ),
    );
    return view;
  }

  let saved = rules.join('\n');
  let saving = false;
  let needsRefresh = false;
  const draft = el('textarea');
  draft.setAttribute('spellcheck', 'false');
  draft.setAttribute('autocapitalize', 'off');
  draft.setAttribute('autocorrect', 'off');
  draft.value = saved;
  const presetHint = 'Add names to the list, then review and save.';
  const presetStatus = el('small', presetHint);
  presetStatus.role = 'status';
  const presets = el(
    'div',
    el('h3', 'Add a preset'),
    actions(
      ...requestHeaderPresets.map(({ name, rules, warning }) => {
        const add = button(name, () => {
          const result = addRequestHeaderPreset(draft.value, rules);
          if (result.overBy) {
            const entries = result.overBy === 1 ? 'entry' : 'entries';
            presetStatus.textContent = `Remove ${result.overBy} ${entries} to add ${name} without exceeding 32 rules.`;
          } else if (result.added) {
            draft.value = result.draft;
            const noun = result.added === 1 ? 'rule' : 'rules';
            const hint = warning ? `${warning} Review before saving.` : 'Review and save to apply.';
            presetStatus.textContent = `Added ${result.added} ${name} ${noun}. ${hint}`;
            updateEditor();
          } else {
            presetStatus.textContent = `Already covered. No changes.${warning ? ` ${warning}` : ''}`;
          }
        });
        const plus = el('span', '+ ');
        plus.setAttribute('aria-hidden', 'true');
        add.prepend(plus);
        return add;
      }),
    ),
    presetStatus,
  );
  presets.role = 'group';
  presets.setAttribute('aria-label', 'Add a preset');

  const save = button('Save header rules');
  save.type = 'submit';
  save.className = 'primary';
  const discard = button('Discard changes', () => {
    draft.value = saved;
    presetStatus.textContent = 'Changes discarded.';
    updateEditor();
    draft.focus();
  });
  function updateEditor() {
    // Show a full preset for review without making long custom lists take over the page.
    draft.rows = Math.max(4, Math.min(12, draft.value.split('\n').length));
    save.disabled = needsRefresh || requestHeaderEntries(draft.value).join('\n') === saved;
    discard.disabled = draft.value === saved;
  }
  draft.addEventListener('input', () => {
    if (presetStatus.textContent !== presetHint) presetStatus.textContent = presetHint;
    updateEditor();
  });
  const form = el(
    'form',
    presets,
    field(
      'Headers to remove',
      draft,
      'One per line. Case and blank lines are ignored. Use X-Edge-Trace or a prefix like X-Internal-*. Broad prefixes can break requests. Leave empty to clear.',
    ),
    actions(save, discard),
  );
  updateEditor();
  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    if (saving || save.disabled) return;
    if (context.hasProtectedToken?.()) {
      context.announce('Save or dismiss the one-time API key token before saving header rules.');
      return;
    }
    presetStatus.textContent = presetHint;
    saving = true;
    try {
      await context.run(async () => {
        const entries = requestHeaderEntries(draft.value);
        try {
          await api.updateStripRequestHeaders(state.revision, entries);
        } catch (error) {
          if (error instanceof ProxyAPIError && error.status === 409) needsRefresh = true;
          throw error;
        }
        saved = entries.join('\n');
        needsRefresh = true;
        if (context.hasProtectedToken?.()) {
          context.announce(tokenRefreshMessage);
          return;
        }
        try {
          const latest = await context.refresh(focusKey);
          if (!latest && form.isConnected) throw new Error('State refresh superseded.');
        } catch (error) {
          if (context.hasProtectedToken?.()) {
            context.announce(tokenRefreshMessage);
            return;
          }
          if (error instanceof ProxyAPIError && error.status === 401)
            throw new ProxyAPIError(401, `${savedMessage} Sign in again to refresh state.`);
          throw new Error(
            `${savedMessage} Could not refresh state. Use Refresh state before saving again.`,
            { cause: error },
          );
        }
        context.announce(context.hasProtectedToken?.() ? tokenRefreshMessage : savedMessage);
      }, form);
    } finally {
      saving = false;
      updateEditor();
    }
  });
  view.append(form);
  return view;
}
