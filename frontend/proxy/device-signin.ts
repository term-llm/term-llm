import { ProxyAPIError } from '../src/api/proxy-client';
import { clipboardButton, selectCopyField } from './clipboard';
import type {
  ProxyDeviceSignIn,
  ProxyDeviceProvider,
  ProxyClient,
  ProxyRoute,
  ProxyState,
} from '../src/api/proxy-client';
import { actions, button, disclosure, el, field, input, submit, type UIContext } from './dom';
import { requireProviderName, slugPattern } from './provider-name';
import { confirmConnection } from './provider-check';

const chatGPTDeviceURL = 'https://auth.openai.com/codex/device';
const gitHubDeviceURL = 'https://github.com/login/device';

const deviceLabels: Record<ProxyDeviceProvider, [label: string, issuer: string]> = {
  chatgpt: ['ChatGPT', 'OpenAI'],
  grok: ['Grok', 'xAI'],
  copilot: ['GitHub Copilot', 'GitHub'],
};

// Server failures the user can act on; anything else gets a generic retry hint.
const actionableFailures = new Set([
  'Sign in to the original ChatGPT account and workspace, or create a separate route',
  'Sign in to the original Grok account, or create a separate route',
  'Sign in to the original GitHub account, or create a separate route',
  'ChatGPT sign-in was declined; start again',
  'Grok sign-in was declined; start again',
  'GitHub Copilot sign-in was declined; start again',
  'Signed in to GitHub, but this account has no Copilot access. Check its Copilot plan or organization policy, then start again',
  'Signed in to GitHub, but this account is not signed up for Copilot. Sign up for Copilot Free at https://github.com/features/copilot/plans, then start again',
]);

export function isDeviceProvider(id?: string): id is ProxyDeviceProvider {
  return id === 'grok' || id === 'chatgpt' || id === 'copilot';
}

function deviceURL(provider: ProxyDeviceProvider, value: string): string | undefined {
  if (provider === 'copilot') {
    return value === gitHubDeviceURL || value === 'https://github.com:443/login/device'
      ? gitHubDeviceURL
      : undefined;
  }
  if (provider === 'chatgpt') {
    return value === chatGPTDeviceURL || value === 'https://auth.openai.com:443/codex/device'
      ? chatGPTDeviceURL
      : undefined;
  }
  try {
    const url = new URL(value);
    if (
      url.protocol === 'https:' &&
      !url.port &&
      !url.username &&
      !url.password &&
      (url.hostname === 'x.ai' || url.hostname.endsWith('.x.ai'))
    )
      return url.href;
  } catch {
    // Malformed or relative destination.
  }
  return undefined;
}

function transientStatusError(error: unknown): boolean {
  return (
    !(error instanceof ProxyAPIError) ||
    error.status === 408 ||
    error.status === 429 ||
    error.status >= 500
  );
}

export function deviceSignIn(
  provider: ProxyDeviceProvider,
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  close: () => void,
  route?: ProxyRoute,
): HTMLElement {
  const view = el('div');
  view.className = 'provider-onboarding';
  const name = input();
  const [label, issuer] = deviceLabels[provider];
  name.placeholder = provider;
  name.pattern = slugPattern;
  name.maxLength = 64;
  const form = el(
    'form',
    el(
      'p',
      route
        ? 'Sign in again to renew this provider’s account. Existing client access stays in place.'
        : provider === 'copilot'
          ? 'Use a GitHub account that has Copilot.'
          : `Use your ${label} subscription.`,
    ),
  );
  if (!route) {
    // There is no separate Save: finishing sign-in creates the provider.
    const steps = el(
      'ol',
      el('li', `Choose Sign in to ${label}. The proxy shows a one-time code.`),
      el('li', `Enter the code at ${issuer} and approve.`),
      el(
        'li',
        `The proxy ${provider === 'copilot' ? 'checks Copilot access, ' : ''}saves the login, creates the provider and tests the connection. There is no separate Save step.`,
      ),
      el('li', 'Approve the clients that may use it on the provider’s Access tab.'),
    );
    steps.className = 'provider-onboarding-steps';
    form.append(steps);
    form.append(disclosure('Provider name (optional)', field('Provider name', name)));
    form.append(button('Cancel', close));
  }
  let active: string | undefined;

  async function cancel(id: string) {
    if (active !== id) return;
    active = undefined;
    await api.cancelDeviceSetup(provider, id);
  }

  function abandon(id: string) {
    // Best effort: the server also expires abandoned attempts.
    void cancel(id).catch(() => {});
  }

  function renderPrompt(signIn: ProxyDeviceSignIn, destination: string) {
    const code = input(signIn.user_code);
    code.readOnly = true;
    const copy = clipboardButton('Copy code', context, {
      read: () => code.value,
      copied: `${label} sign-in code copied.`,
      fallback: () => selectCopyField(code),
      unavailable: 'Copy the selected code manually.',
    });
    const link = el('a', `Continue to ${issuer}`);
    link.href = destination;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    const back = button('Cancel sign-in', () => {
      void context.run(async () => {
        try {
          await cancel(signIn.id);
        } finally {
          if (route) view.replaceChildren(form);
          else close();
        }
      }, back);
    });
    const waiting = el('p', `Waiting for you to finish signing in at ${issuer}…`);
    waiting.role = 'status';
    view.replaceChildren(
      el('p', `Open ${issuer}, enter this code, and approve the sign-in. Then return here.`),
      field('One-time sign-in code', code),
      actions(copy, link, back),
      waiting,
    );
    // Let the submit action settle before moving focus from its now-detached button.
    link.focus();
  }

  function poll(id: string, failures = 0) {
    window.setTimeout(() => {
      if (active !== id) return;
      if (!view.isConnected) {
        abandon(id);
        return;
      }
      let ran = false;
      void context
        .run(async () => {
          ran = true;
          let result;
          try {
            result = await api.deviceSetupStatus(provider, id);
          } catch (error) {
            if (active !== id) return;
            if (!view.isConnected) {
              abandon(id);
              return;
            }
            // Retry just the status read, never the setup or post-success refresh.
            if (failures < 2 && transientStatusError(error)) {
              poll(id, failures + 1);
              return;
            }
            throw error;
          }
          if (active !== id) return;
          if (!view.isConnected) {
            if (result.status === 'pending') abandon(id);
            else active = undefined;
            return;
          }
          if (result.status === 'pending') {
            poll(id);
            return;
          }
          active = undefined;
          if (result.status === 'failed') {
            view.replaceChildren(form);
            const message =
              result.error && actionableFailures.has(result.error)
                ? result.error
                : `${label} sign-in did not finish. Start again to get a fresh code.`;
            throw new Error(message);
          }
          // Don’t invite another sign-in if setup succeeded but the view refresh fails.
          const testing = el('p', `${label} connected. Testing the connection…`);
          testing.role = 'status';
          view.replaceChildren(testing);
          const target = route?.provider ?? result.route;
          const check = target ? await confirmConnection(target, api) : undefined;
          const models = check?.models ?? 0;
          const tested = !check
            ? ''
            : !check.ok
              ? ` The connection test failed: ${check.message}.`
              : models
                ? ` Test passed: ${models} ${models === 1 ? 'model' : 'models'} available.`
                : ' Test passed.';
          const message = route
            ? `${label} reconnected.${tested} Existing client access is unchanged.`
            : `${label} connected.${tested} Approve clients for ${label} when you’re ready.`;
          view.replaceChildren(el('p', message));
          if (!context.hasProtectedToken?.()) {
            const routeName = result.route ?? route?.name;
            await context.refresh(routeName && `route:${routeName}`);
          }
          context.announce(message);
        })
        .then((ok) => {
          if (!ran && active === id) {
            poll(id, failures);
            return;
          }
          if (!ok && active === id) {
            abandon(id);
            view.replaceChildren(form);
          }
        });
    }, 2000);
  }

  submit(
    form,
    context,
    async () => {
      const requested = name.value.trim();
      if (!route && requested) requireProviderName(requested, state);
      let signIn: ProxyDeviceSignIn;
      try {
        signIn = await api.startDeviceSetup(
          provider,
          route ? { account: route.account } : requested ? { name: requested } : {},
        );
      } catch (error) {
        if (!view.isConnected) return;
        throw error;
      }
      active = signIn.id;
      if (!view.isConnected) {
        abandon(signIn.id);
        return;
      }
      const destination = deviceURL(provider, signIn.verification_url);
      if (!destination) {
        await cancel(signIn.id);
        throw new Error(`Unexpected ${label} sign-in destination.`);
      }
      renderPrompt(signIn, destination);
      poll(signIn.id);
    },
    route ? `Reconnect ${label}` : `Sign in to ${label}`,
  );
  view.append(form);
  return view;
}
