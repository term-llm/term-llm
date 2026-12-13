import { expect, it, vi } from 'vitest';
import { ProxyClient } from './proxy-client';

it('reads ordered request header rules and updates only the revisioned list via the admin API', async () => {
  const rules = ['X-Edge-Trace', 'X-Internal-*'];
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(
      Response.json({ revision: 7, csrf: 'state-csrf', strip_request_headers: rules }),
    )
    .mockResolvedValueOnce(Response.json({ revision: 8 }))
    .mockResolvedValueOnce(Response.json({ revision: 9 }));
  const api = new ProxyClient(fetcher);
  expect((await api.state()).strip_request_headers).toEqual(rules);
  await expect(api.updateStripRequestHeaders(7, rules)).resolves.toEqual({ revision: 8 });
  await expect(api.updateStripRequestHeaders(8, [])).resolves.toEqual({ revision: 9 });

  for (const [i, input] of [rules, []].entries()) {
    const [url, request] = fetcher.mock.calls[i + 1];
    expect(url).toBe('/_proxy/api/strip-request-headers');
    expect(request).toMatchObject({
      method: 'PUT',
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': 'state-csrf' },
      body: JSON.stringify({ revision: 7 + i, strip_request_headers: input }),
    });
  }
});

it('opens with no rules if an older state response omits the list', async () => {
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ csrf: 'state-csrf' }));
  expect((await new ProxyClient(fetcher).state()).strip_request_headers).toEqual([]);
});

it('uses bounded curated errors for the editor without retrying conflicts', async () => {
  const error = 'Configuration changed in another tab; refresh before saving';
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ error }, { status: 409 }));
  await expect(
    new ProxyClient(fetcher).updateStripRequestHeaders(7, ['X-Edge-Trace']),
  ).rejects.toMatchObject({ status: 409, message: error });
  expect(fetcher).toHaveBeenCalledOnce();
});
