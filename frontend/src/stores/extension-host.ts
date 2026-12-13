import { computed, effect } from '@preact/signals';
import type { AppStore } from './app-store';
import { ExtensionProjects, type ExtensionProjectsHost } from './extension-projects';
import type { ContextUsage } from '../domain/types';
import { iconElement } from '../components/Icon';
import { activationTimeout } from '../api/extensions';
import type { ExtensionDatabase } from '../api/extension-db';
import { extensionMemory, type ExtensionMemory } from '../api/extension-memory';
import type { WebExtension } from './extension-runtime';
import { extensionJobs, type ExtensionJobs } from '../api/extension-jobs';

export async function activateExtension(
  store: AppStore,
  entry: WebExtension,
  generation: string,
  module: { activate?: (ui: ExtensionHost) => unknown },
): Promise<void> {
  const { activate } = module;
  if (typeof activate !== 'function') return;
  const activation = new AbortController();
  const run = (db?: ExtensionDatabase) =>
    activate(extensionHost(store, entry.id, db, activation.signal));
  try {
    if (entry.database === true) {
      const db = await activationTimeout(import('../api/extension-db'));
      await db.activateWithDatabase(store, entry.id, generation, run);
    } else await activationTimeout(Promise.resolve(run()));
  } catch (error) {
    activation.abort();
    throw error;
  }
}

export interface ExtensionHost extends ExtensionProjectsHost {
  db?: ExtensionDatabase;
  memory: ExtensionMemory;
  root: HTMLElement;
  mount: HTMLElement;
  getContext(): { sessionId: string; version: string; prefix: string };
  onSessionChanged(callback: (sessionId: string) => void): () => void;
  getContextUsage(): Readonly<ContextUsage> | null;
  onContextUsageChanged(callback: (usage: Readonly<ContextUsage> | null) => void): () => void;
  insertComposerText(text: string): void;
  /** A line icon drawn like the app's own, including any extension replacement. */
  icon(name: string): SVGSVGElement;
  jobs: ExtensionJobs;
}

export function extensionHost(
  store: AppStore,
  id: string,
  db?: ExtensionDatabase,
  activation?: AbortSignal,
): ExtensionHost {
  const projects = (store.extensionProjects.value ??= new ExtensionProjects(store));
  const root = document.getElementById('root')!;
  const mount = document.createElement('div');
  const contextUsage = computed(() => store.activeSession.value?.contextUsage ?? null);
  const publicContextUsage = (
    usage: ContextUsage | null = contextUsage.peek(),
  ): Readonly<ContextUsage> | null => (usage ? Object.freeze({ ...usage }) : null);
  mount.dataset.extension = id;
  document.getElementById('extension-mount')!.append(mount);
  return Object.freeze({
    root,
    mount,
    ...(db && { db }),
    memory: extensionMemory(store),
    ...projects.forExtension(id, activation),
    getContext: () => ({
      sessionId: store.activeSessionId.peek(),
      version: store.config.version,
      prefix: store.config.prefix,
    }),
    onSessionChanged: (callback: (id: string) => void) =>
      effect(() => callback(store.activeSessionId.value)),
    getContextUsage: publicContextUsage,
    onContextUsageChanged: (callback: (usage: Readonly<ContextUsage> | null) => void) =>
      effect(() => callback(publicContextUsage(contextUsage.value))),
    insertComposerText: (text: string) => {
      store.composer.prompt.value += String(text);
    },
    icon: iconElement,
    jobs: extensionJobs(store),
  });
}
