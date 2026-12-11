import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, getByRole, waitFor } from '@testing-library/preact';
import { ProxyAPIError, ProxyClient } from '../src/api/proxy-client';
import { confirmConnection, providerCheck, providerCheckSummary } from './provider-check';
import type { UIContext } from './dom';

afterEach(() => {
  document.body.replaceChildren();
  vi.restoreAllMocks();
});

function fixture() {
  const api = new ProxyClient(vi.fn());
  const errors: unknown[] = [];
  const context = {
    announce: vi.fn(),
    async run(action: () => Promise<unknown>) {
      try {
        await action();
        return true;
      } catch (error) {
        errors.push(error);
        return false;
      }
    },
  } as unknown as UIContext;
  const view = providerCheck('copilot', api, context);
  document.body.append(view);
  return { api, view, errors };
}

it('summarizes models, a sample and latency', () => {
  expect(
    providerCheckSummary({
      ok: true,
      models: 7,
      sample: ['gpt-4.1', 'o4-mini'],
      latency_ms: 210,
      message: 'Connected — 7 models available',
    }),
  ).toBe('Connected — 7 models available (gpt-4.1, o4-mini, …) · 210 ms');
  expect(providerCheckSummary({ ok: false, status: 401, message: 'Rejected (HTTP 401)' })).toBe(
    'Rejected (HTTP 401)',
  );
});

it('tests the provider on demand and shows the outcome in a live region', async () => {
  const { api, view } = fixture();
  const test = vi
    .spyOn(api, 'testProvider')
    .mockResolvedValueOnce({
      ok: true,
      models: 1,
      sample: ['m'],
      message: 'Connected — 1 model available',
    })
    .mockResolvedValueOnce({ ok: false, status: 403, message: 'Rejected (HTTP 403)' });
  const status = getByRole(view, 'status');
  expect(status).toBeEmptyDOMElement();
  const run = getByRole(view, 'button', { name: 'Test connection for copilot' });
  fireEvent.click(run);
  await waitFor(() => expect(status).toHaveAttribute('data-state', 'ok'));
  expect(status).toHaveTextContent('✓ Connected — 1 model available (m)');
  fireEvent.click(run);
  await waitFor(() => expect(status).toHaveAttribute('data-state', 'failed'));
  expect(status).toHaveTextContent('✗ Rejected (HTTP 403)');
  expect(test).toHaveBeenCalledWith('copilot');
});

it('reports request errors through the page context', async () => {
  const { api, view, errors } = fixture();
  const error = new ProxyAPIError(404, 'Provider not found');
  vi.spyOn(api, 'testProvider').mockRejectedValue(error);
  fireEvent.click(getByRole(view, 'button'));
  await waitFor(() => expect(errors).toEqual([error]));
  expect(getByRole(view, 'status')).toBeEmptyDOMElement();
  await expect(confirmConnection('copilot', api)).resolves.toBeUndefined();
});

it('posts to the provider test endpoint', async () => {
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ csrf: 'csrf' }))
    .mockResolvedValueOnce(Response.json({ ok: true, message: 'Connected' }));
  const api = new ProxyClient(fetcher);
  await api.login('admin');
  await api.testProvider('a/b');
  expect(fetcher.mock.calls[1]).toEqual([
    '/_proxy/api/providers/a%2Fb/test',
    expect.objectContaining({ method: 'POST' }),
  ]);
});
