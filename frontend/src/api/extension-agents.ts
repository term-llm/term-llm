import type { AppStore } from '../stores/app-store';
import { extensionPost } from './extension-post';

interface AgentFile {
  path: string;
  kind: 'file' | 'directory';
  size: number;
  executable: boolean;
}

type Content = string | Uint8Array;
type FileInput = Content | { content: Content; executable?: boolean };
type Revisions = Record<string, string | null>;

interface FileRead<T = string> {
  content: T;
  revision: string;
  executable: boolean;
}

interface SaveResult {
  name: string;
  revisions: Revisions;
}

function encodeFile(input: FileInput) {
  const { content, executable } =
    typeof input === 'string' || input instanceof Uint8Array ? { content: input } : input;
  if (typeof content !== 'string' && !(content instanceof Uint8Array))
    throw new TypeError('Expected agent file content to be a string or Uint8Array');
  const bytes = typeof content === 'string' ? new TextEncoder().encode(content) : content;
  let binary = '';
  for (let offset = 0; offset < bytes.length; offset += 8192) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + 8192));
  }
  return { data: btoa(binary), executable };
}

/** Host API for approved extensions. The server owns validation and write admission. */
export function extensionAgents(store: AppStore) {
  const request = <T>(body: object): Promise<T> =>
    extensionPost<T>(store, '/admin/agents/files', body);

  async function read(
    name: string,
    path: string,
    options: { encoding: 'bytes' },
  ): Promise<FileRead<Uint8Array>>;
  async function read(
    name: string,
    path: string,
    options?: { encoding?: 'utf-8' },
  ): Promise<FileRead>;
  async function read(
    name: string,
    path: string,
    options?: { encoding?: 'utf-8' | 'bytes' },
  ): Promise<FileRead<Content>> {
    const { data, revision, executable } = await request<
      Omit<FileRead, 'content'> & { data: string }
    >({
      op: 'read',
      name,
      path,
    });
    const bytes = Uint8Array.from(atob(data), (char) => char.charCodeAt(0));
    const content =
      options?.encoding === 'bytes'
        ? bytes
        : new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes);
    return { content, revision, executable };
  }

  const save = async (
    op: 'create' | 'update',
    name: string,
    changes: Record<string, FileInput | null>,
    ifMatch?: Revisions,
  ) => {
    const files = Object.fromEntries(
      Object.entries(changes).map(([path, input]) => [
        path,
        input === null ? null : encodeFile(input),
      ]),
    );
    const result = await request<SaveResult>({ op, name, files, if_match: ifMatch });
    // The write already committed. Never turn a refresh failure into a write
    // rejection (which could lead the extension to retry the mutation).
    await store.runtime.refreshAgents().catch(() => undefined);
    return result;
  };

  return Object.freeze({
    list: () => store.runtime.agentNames.peek(),
    catalog: async () => (await store.endpoints.agents()).agents ?? [],
    files: async (name: string, dir?: string) =>
      (await request<{ files: AgentFile[] | null }>({ op: 'list', name, path: dir })).files ?? [],
    read,
    create: (name: string, files: Record<string, FileInput>) => save('create', name, files),
    update: (
      name: string,
      changes: Record<string, FileInput | null>,
      options?: { ifMatch?: Revisions },
    ) => save('update', name, changes, options?.ifMatch),
  });
}
