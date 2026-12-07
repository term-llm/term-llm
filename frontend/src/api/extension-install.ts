import type { APIClient } from './client';
import type { ExtensionPlan, ExtensionStatus } from '../stores/extension-runtime';

const post = <T>(api: APIClient, path: string, body: unknown) =>
  api.json<T>(path, { method: 'POST', body: JSON.stringify(body) });

/**
 * Install, update, roll back and remove extensions from GitHub. Only the lazily
 * loaded Extensions settings panel uses these, so they stay out of the main bundle.
 */
export const extensionInstallEndpoints = (api: APIClient) => ({
  previewInstall: (source: string, name = '') =>
    post<ExtensionPlan>(api, '/admin/extensions/install/preview', { source, name }),
  previewUpdate: (id: string) =>
    post<ExtensionPlan>(api, '/admin/extensions/update/preview', { id }),
  review: (planID: string) =>
    post<ExtensionPlan>(api, '/admin/extensions/install/review', { plan_id: planID }),
  apply: (planID: string, approvals: { accept_risk: boolean; allow_js: boolean }) =>
    post<ExtensionStatus>(api, '/admin/extensions/install/apply', {
      plan_id: planID,
      ...approvals,
    }),
  discard: (planID: string) =>
    post<{ ok: boolean }>(api, '/admin/extensions/install/discard', { plan_id: planID }),
  rollback: (id: string) => post<ExtensionStatus>(api, '/admin/extensions/rollback', { id }),
  remove: (id: string) => post<ExtensionStatus>(api, '/admin/extensions/remove', { id }),
});

export type ExtensionInstallEndpoints = ReturnType<typeof extensionInstallEndpoints>;
