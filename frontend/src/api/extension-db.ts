import { watchPool, type Stamp } from './extension-watches';
import type { AppStore } from '../stores/app-store';
import { extensionRuntime } from '../stores/extension-runtime';
import type { ServerEventCoordinator } from '../stores/server-event-coordinator';
import { activationTimeout } from './extensions';

type Listener = NonNullable<ServerEventCoordinator['extensionDBChanged']>;
const listeners = new WeakMap<ServerEventCoordinator, Set<Listener>>();

export async function activateWithDatabase(
  store: AppStore,
  id: string,
  generation: string,
  activate: (db: ExtensionDatabase) => unknown,
): Promise<void> {
  const { db, dispose } = extensionDB(store, id, generation);
  try {
    await activationTimeout(Promise.resolve(activate(db)));
  } catch (error) {
    dispose();
    throw error;
  }
}

export type DBParams = Record<string, string | number | boolean | null>;
export interface QueryResult {
  rows: Record<string, string | number | null>[];
  truncated: boolean;
}
interface ExecuteResult {
  changes: number;
}

export interface ExtensionDatabase {
  query(name: string, params?: DBParams): Promise<QueryResult>;
  execute(name: string, params?: DBParams): Promise<ExecuteResult>;
  watch(
    name: string,
    params: DBParams | undefined,
    onResult: (result: QueryResult) => void,
    onError?: (error: unknown) => void,
  ): () => void;
}

function namedParams(params: DBParams | undefined): DBParams {
  const values = Object.create(null) as DBParams;
  if (params === undefined) return values;
  if (params === null || typeof params !== 'object' || Array.isArray(params))
    throw new TypeError('Expected an object of named database parameters');
  const prototype: unknown = Object.getPrototypeOf(params);
  if (prototype !== null && prototype !== Object.prototype)
    throw new TypeError('Expected an object of named database parameters');
  for (const [key, value] of Object.entries(params)) {
    if (
      value !== null &&
      typeof value !== 'string' &&
      typeof value !== 'boolean' &&
      !Number.isFinite(value)
    )
      throw new TypeError(`Invalid database parameter: ${key}`);
    values[key] = value;
  }
  return values;
}

/** Constructed only for an approved JS activation; never derives authority from script arguments. */
export function extensionDB(store: AppStore, id: string, generation: string) {
  const events = store.serverEventCoordinator;
  let watchListeners = listeners.get(events);
  if (!watchListeners) {
    const callbacks = new Set<Listener>();
    listeners.set(events, callbacks);
    events.extensionDBChanged = (...args) => callbacks.forEach((callback) => callback(...args));
    watchListeners = callbacks;
  }
  const subscriptions = watchListeners;
  const lifetime = new AbortController();
  const dispose = () => {
    subscriptions.delete(changed);
    lifetime.abort();
    events.signal.removeEventListener('abort', dispose);
  };

  const report = (error: unknown) => {
    if (lifetime.signal.aborted) return;
    const message = `${id} database: ${String(error)}`;
    const errors = extensionRuntime.errors.peek();
    if (!errors.includes(message)) extensionRuntime.errors.value = [...errors, message];
  };
  const request = async <T>(
    kind: 'query' | 'execute' | 'revision',
    name: string,
    params: DBParams,
    signal = lifetime.signal,
  ): Promise<T> => {
    signal.throwIfAborted();
    if (typeof name !== 'string') throw new TypeError('Expected a named database operation');
    try {
      const result = await store.api.json<T>(
        '/admin/extensions/db',
        {
          method: 'POST',
          redirect: 'error',
          body: JSON.stringify({ id, generation, kind, name, params }),
          signal,
        },
        { policy: 'mutation', auth: 'session' },
      );
      signal.throwIfAborted();
      return result;
    } catch (error) {
      // Record request failures in Settings even when an extension handles the rejection.
      if (!signal.aborted) report(error);
      throw error;
    }
  };

  const pool = watchPool(
    lifetime.signal,
    (name, params, signal) => request<QueryResult & Stamp>('query', name, params, signal),
    () => request<Stamp>('revision', '', {}),
    report,
  );
  const changed: Listener = (extension, revision, scope) => {
    if (extension === undefined) pool.reconcile();
    else if (extension === id) pool.change(revision, scope);
  };
  if (events.signal.aborted) dispose();
  else {
    subscriptions.add(changed);
    events.signal.addEventListener('abort', dispose);
  }
  const db: ExtensionDatabase = Object.freeze({
    async query(name: string, params?: DBParams) {
      const { rows, truncated } = await request<QueryResult>('query', name, namedParams(params));
      return { rows, truncated };
    },
    async execute(name: string, params?: DBParams) {
      const { changes, revision, scope } = await request<ExecuteResult & Stamp>(
        'execute',
        name,
        namedParams(params),
      );
      events.extensionDBChanged?.(id, revision, scope);
      return { changes };
    },
    watch(
      name: string,
      params: DBParams | undefined,
      onResult: (result: QueryResult) => void,
      onError?: (error: unknown) => void,
    ) {
      if (lifetime.signal.aborted) return () => {};
      try {
        if (typeof name !== 'string') throw new TypeError('Expected a named database operation');
        return pool.watch(name, namedParams(params), onResult, onError);
      } catch (error) {
        let active = true;
        void Promise.resolve()
          .then(() => {
            if (active && !lifetime.signal.aborted) return (onError ?? report)(error);
          })
          .catch(report);
        return () => {
          active = false;
        };
      }
    },
  });
  return { db, dispose };
}
