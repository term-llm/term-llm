import type { AppStore } from '../stores/app-store';
import { extensionPost } from './extension-post';

interface AgentKey {
  agent: string;
}

interface FragmentKey extends AgentKey {
  path: string;
}

interface PageOptions extends AgentKey {
  prefix?: string;
  cursor?: string;
  limit?: number;
}

interface SearchOptions extends AgentKey {
  query: string;
  limit?: number;
}

interface FragmentMetadata {
  path: string;
  size: number;
  updatedAt: string;
  source: string;
  pinned: boolean;
}

interface FragmentRead extends FragmentMetadata {
  content: string;
  contentOmitted?: boolean;
  sources: { sessionId: string; turnStart: number; turnEnd: number }[];
  sourcesTruncated: boolean;
}

type ReadResult = FragmentRead &
  ({ editable: true; revision: string } | { editable: false; revision?: never });

type CreateOptions = FragmentKey & { content: string };
type DeleteOptions = FragmentKey & { ifMatch: string };
type UpdateOptions = CreateOptions & DeleteOptions;
type SaveResult = Pick<FragmentKey, 'path'> & { revision: string };

export type ExtensionMemory = ReturnType<typeof extensionMemory>;

/** Owner-only native fragment access. Mutations are never retried blindly. */
export function extensionMemory(store: AppStore) {
  const request = <T>(op: string, input: object): Promise<T> =>
    extensionPost<T>(store, '/admin/memory', { ...input, op });

  return Object.freeze({
    list: ({ agent, prefix, cursor, limit }: PageOptions) =>
      request<{ items: FragmentMetadata[]; nextCursor?: string }>('list', {
        agent,
        prefix,
        cursor,
        limit,
      }),
    search: ({ agent, query, limit }: SearchOptions) =>
      request<{ items: { path: string; excerpt: string; score: number }[] }>('search', {
        agent,
        query,
        limit,
      }),
    read: ({ agent, path }: FragmentKey) => request<ReadResult>('read', { agent, path }),
    create: ({ agent, path, content }: CreateOptions) =>
      request<SaveResult>('create', { agent, path, content }),
    update: ({ agent, path, content, ifMatch }: UpdateOptions) =>
      request<SaveResult>('update', { agent, path, content, ifMatch }),
    delete: ({ agent, path, ifMatch }: DeleteOptions) =>
      request<{ path: string }>('delete', { agent, path, ifMatch }),
  });
}
