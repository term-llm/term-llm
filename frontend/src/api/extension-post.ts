import type { AppStore } from '../stores/app-store';

/** Authenticated extension POSTs must not redirect or retry a mutation. */
export function extensionPost<T>(store: AppStore, path: string, input: object): Promise<T> {
  return store.api.json<T>(
    path,
    {
      method: 'POST',
      redirect: 'error',
      body: JSON.stringify(input),
      signal: store.serverEventCoordinator.signal,
    },
    { policy: 'mutation', auth: 'session' },
  );
}
