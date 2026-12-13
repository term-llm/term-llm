import type { APIClient } from './client';
import type { ExtensionStatus } from '../stores/extension-runtime';

// Only the lazy Extensions settings panel can rescan or change the enabled list.
export const reloadExtensions = (api: APIClient) =>
  api.json<ExtensionStatus>('/admin/extensions/reload', { method: 'POST', body: '{}' });

export const saveExtensions = (api: APIClient, enabled: string[], revision: string) =>
  api.json<ExtensionStatus>('/admin/extensions/config', {
    method: 'POST',
    body: JSON.stringify({ enabled, revision }),
  });
