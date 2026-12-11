import type { ProxyClient, ProxyProviderCheck } from '../src/api/proxy-client';
import { button, el, type UIContext } from './dom';

/** One-line, human summary of a connection test. */
export function providerCheckSummary(result: ProxyProviderCheck): string {
  const parts = [result.message];
  if (result.ok && result.sample?.length) {
    const more = (result.models ?? 0) > result.sample.length ? ', …' : '';
    parts.push(`(${result.sample.join(', ')}${more})`);
  }
  if (result.latency_ms !== undefined && result.latency_ms > 0) {
    parts.push(`· ${result.latency_ms} ms`);
  }
  return parts.join(' ');
}

/**
 * Sends a harmless model-list request through the provider's route using the
 * proxy's real upstream credentials, and shows the outcome inline.
 */
export function providerCheck(
  provider: string,
  api: ProxyClient,
  context: UIContext,
  label = 'Test connection',
): HTMLElement {
  const output = el('p');
  output.className = 'provider-check-result';
  // Present (empty) from the start so the first result is announced.
  output.setAttribute('role', 'status');
  const run = button(label, () => {
    void context.run(async () => {
      output.dataset.state = 'running';
      output.textContent = 'Testing…';
      try {
        show(output, await api.testProvider(provider));
      } catch (error) {
        output.textContent = '';
        delete output.dataset.state;
        throw error;
      }
    }, run);
  });
  run.setAttribute('aria-label', `${label} for ${provider}`);
  const view = el('div', run, output);
  view.className = 'provider-check';
  return view;
}

function show(output: HTMLElement, result: ProxyProviderCheck) {
  output.dataset.state = result.ok ? 'ok' : 'failed';
  output.textContent = `${result.ok ? '✓' : '✗'} ${providerCheckSummary(result)}`;
}

/** Best-effort test after a sign-in; never turns a successful sign-in into an error. */
export async function confirmConnection(
  provider: string,
  api: ProxyClient,
): Promise<ProxyProviderCheck | undefined> {
  try {
    return await api.testProvider(provider);
  } catch {
    return undefined;
  }
}
