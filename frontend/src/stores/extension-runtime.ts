import { signal } from '@preact/signals';
import type { AppConfig } from '../app/config';

export interface WebExtension {
  id: string;
  title: string;
  description: string;
  css?: string;
  js?: string;
  database?: boolean;
  /** An SVG sprite whose symbols replace UI icons by name. */
  icons?: string;
  icon_symbols?: string[];
  error?: string;
}
export interface ExtensionStatus {
  directory: string;
  enabled: string[];
  entries: WebExtension[];
  errors: string[];
  generation: string;
  activation_generation?: string;
  source: string;
  disabled: boolean;
  config_revision: string;
  config_path: string;
}

// Only the recovery override is browser-local. Enabled extensions belong to the server.
export const extensionRuntime = {
  safeMode: signal(false),
  loaded: signal<string[]>([]),
  generation: signal(''),
  errors: signal<string[]>([]),
  /** The first load finished: every enabled extension activated or failed. */
  settled: signal(false),
};
let recoveryKey = '';
export function initializeExtensionRecovery(config: AppConfig): boolean {
  recoveryKey = `term-llm:safe-mode:${config.hub?.nodeId || ''}:${config.prefix}`;
  let safe = new URL(location.href).searchParams.get('safe-mode') === '1';
  try {
    safe ||= sessionStorage.getItem(recoveryKey) === '1';
    if (safe) sessionStorage.setItem(recoveryKey, '1');
  } catch {
    /* The URL remains the fallback when storage is unavailable. */
  }
  extensionRuntime.safeMode.value = safe;
  return safe;
}
export function recoveryURL(): string {
  const url = new URL(location.href);
  url.searchParams.set('safe-mode', '1');
  return url.href;
}
export function exitExtensionRecovery(): void {
  try {
    sessionStorage.removeItem(recoveryKey);
  } catch {
    /* URL fallback. */
  }
  const url = new URL(location.href);
  url.searchParams.delete('safe-mode');
  location.assign(url.href);
}
