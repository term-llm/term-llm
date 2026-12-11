import { ProxyAPIError } from '../src/api/proxy-client';
import { el, submit, type UIContext } from './dom';

export const headerToken = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;
export const credentialHeaders = new Set([
  'authorization',
  'api-key',
  'x-api-key',
  'x-goog-api-key',
]);
const forbiddenHeaders = new Set([
  'host',
  'connection',
  'proxy-connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
  'content-length',
  'forwarded',
  'x-forwarded-for',
  'x-forwarded-host',
  'x-forwarded-proto',
  'x-real-ip',
  'x-original-url',
  'x-rewrite-url',
  'cookie',
]);

export function validHeaderName(name: string): boolean {
  const lower = name.toLowerCase();
  return (
    headerToken.test(name) && !forbiddenHeaders.has(lower) && !lower.startsWith('x-term-llm-proxy-')
  );
}

export function validHeaderValue(value: string, max: number): boolean {
  return (
    !/[^\t\x20-\x7e\u0080-\u{10ffff}]/u.test(value) && new TextEncoder().encode(value).length <= max
  );
}

export class RelayFieldError extends Error {}

export function relaySubmit(
  form: HTMLFormElement,
  context: UIContext,
  action: () => Promise<void>,
  label: string,
) {
  const error = el('p');
  error.className = 'relay-error';
  error.setAttribute('role', 'alert');
  error.hidden = true;
  form.append(error);
  return submit(
    form,
    context,
    async () => {
      error.textContent = '';
      error.hidden = true;
      try {
        await action();
      } catch (cause) {
        if (!(
          cause instanceof RelayFieldError ||
          (cause instanceof ProxyAPIError && cause.status === 400)
        ))
          throw cause;
        error.hidden = false;
        error.textContent = cause.message;
      }
    },
    label,
  );
}
