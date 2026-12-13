import { APIError } from './client';
import type { DBParams, ExtensionDatabase, QueryResult } from './extension-db';

export interface Stamp {
  revision: string;
  scope?: string;
}

type Subscriber = {
  result: (page: QueryResult) => void;
  error: (error: unknown) => void;
};

// A fixed window, not a sliding debounce: sustained writes must not starve
// readers. During a slow read, retain at most one trailing refresh.
function coalesce(signal: AbortSignal, run: () => Promise<void>, initial = false) {
  let timer: number | undefined;
  let busy = initial;
  let dirty = false;
  signal.addEventListener('abort', () => window.clearTimeout(timer), { once: true });
  const flush = async () => {
    timer = undefined;
    if (signal.aborted) return;
    busy = true;
    dirty = false;
    try {
      await run();
    } finally {
      busy = false;
      if (dirty) schedule();
    }
  };
  const schedule = () => {
    if (signal.aborted || timer !== undefined) return;
    if (busy) dirty = true;
    else timer = window.setTimeout(() => void flush(), 100);
  };
  if (initial) queueMicrotask(() => void flush());
  return schedule;
}

// A group covers every key in that group; an omitted scope covers the DB.
function overlaps(a?: string, b?: string) {
  return !a || !b || a === b || a.startsWith(b + ':') || b.startsWith(a + ':');
}

/** One pool per approved activation. Nothing is kept after the last unsubscribe. */
export function watchPool(
  lifetime: AbortSignal,
  read: (name: string, params: DBParams, signal: AbortSignal) => Promise<QueryResult & Stamp>,
  probe: () => Promise<Stamp>,
  report: (error: unknown) => void,
) {
  const watches = new Map<string, ReturnType<typeof create>>();
  const reconcile = coalesce(lifetime, async () => {
    if (!watches.size) return;
    try {
      const { revision } = await probe();
      for (const watch of watches.values()) watch.change(revision);
    } catch (error) {
      for (const watch of [...watches.values()]) watch.fail(error);
    }
  });

  const notify = async <T>(callback: (value: T) => void, value: T) => {
    try {
      await callback(value);
    } catch (error) {
      report(error);
    }
  };
  function create(key: string, name: string, params: DBParams) {
    const controller = new AbortController();
    const { signal } = controller;
    const subscribers = new Set<Subscriber>();
    let page: QueryResult | undefined;
    let seen: string | undefined;
    let failed = false;
    let scope: string | undefined;
    const stop = () => {
      controller.abort();
      subscribers.clear();
      page = undefined;
      watches.delete(key);
    };
    const fail = (error: unknown) => {
      seen = page = undefined;
      failed = true;
      for (const sub of [...subscribers]) {
        if (subscribers.has(sub)) void notify(sub.error, error);
      }
      if (error instanceof APIError && error.status === 409) stop();
    };
    const refresh = coalesce(
      signal,
      async () => {
        try {
          const result = await read(name, params, signal);
          if (signal.aborted) return;
          failed = false;
          seen = result.revision;
          scope = result.scope;
          // A single immutable page serves current and late subscribers. Rows
          // contain only JSON scalars; no extension callback can mutate a peer's view.
          for (const row of result.rows) Object.freeze(row);
          Object.freeze(result.rows);
          page = Object.freeze({ rows: result.rows, truncated: result.truncated });
          for (const sub of [...subscribers]) {
            if (subscribers.has(sub)) void notify(sub.result, page);
          }
        } catch (error) {
          if (!signal.aborted) fail(error);
        }
      },
      true,
    );
    return {
      change(revision?: string, changedScope?: string) {
        // Only a consecutive commit can safely skip an unrelated scope. On a
        // gap, reopen, or missed event we don't know what else changed.
        const previous = seen;
        if (previous && revision) {
          if (previous === revision) return;
          const [epoch, n] = previous.split(':');
          const [nextEpoch, next] = revision.split(':');
          if (epoch === nextEpoch && +next < +n) return;
          seen = revision;
          if (epoch === nextEpoch && +next === +n + 1 && !overlaps(scope, changedScope)) return;
        } else seen = revision;
        refresh();
      },
      subscribe(sub: Subscriber) {
        subscribers.add(sub);
        if (failed) refresh();
        const current = page;
        if (current)
          queueMicrotask(() => {
            if (subscribers.has(sub) && page === current) void notify(sub.result, current);
          });
        return () => {
          if (subscribers.delete(sub) && !subscribers.size) stop();
        };
      },
      stop,
      fail,
    };
  }
  lifetime.addEventListener('abort', () => {
    for (const watch of watches.values()) watch.stop();
  });
  const watch: ExtensionDatabase['watch'] = (name, params = {}, result, error = report) => {
    const key = JSON.stringify([
      name,
      Object.keys(params)
        .sort()
        .map((k) => [k, params[k]]),
    ]);
    let item = watches.get(key);
    if (!item) {
      item = create(key, name, params);
      watches.set(key, item);
    }
    return item.subscribe({ result, error });
  };
  return {
    watch,
    change(revision?: string, scope?: string) {
      for (const item of watches.values()) item.change(revision, scope);
    },
    reconcile() {
      if (watches.size) reconcile();
    },
  };
}
