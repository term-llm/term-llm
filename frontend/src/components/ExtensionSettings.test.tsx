import { render, screen } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import type { ExtensionStatus } from '../stores/extension-runtime';
import { testConfig } from '../stores/store-test-fixtures';
import { ExtensionSettings } from './ExtensionSettings';

let store: AppStore;
afterEach(() => store?.dispose());

function status(mode: 'report-only' | 'enforce'): ExtensionStatus {
  return {
    directory: '/tmp/extensions',
    enabled: ['weather'],
    entries: [
      {
        id: 'weather',
        title: 'Weather',
        description: '',
        js: 'main.js',
        permissions: {
          connect: ['https://api.example.com'],
          img: ['https://*.images.example.com'],
          style: ['https://fonts.googleapis.com'],
        },
      },
      { id: 'quiet', title: 'Quiet', description: '', css: 'style.css', permissions: {} },
    ],
    errors: [],
    generation: 'g1',
    source: 'config',
    disabled: false,
    config_revision: 'r1',
    config_path: '/tmp/config.yaml',
    csp: {
      mode,
      violations: [
        {
          directive: 'connect-src',
          blocked: 'https://evil.example.com',
          extension: 'weather',
          count: 3,
          last_seen: '2026-12-07T00:00:00Z',
        },
        { directive: 'img-src', blocked: 'https://cdn.example.com', count: 1, last_seen: '' },
      ],
    },
  };
}

async function show(value: ExtensionStatus) {
  store = new AppStore(testConfig);
  vi.spyOn(store.endpoints, 'extensionsStatus').mockResolvedValue(value);
  render(
    <StoreContext.Provider value={store}>
      <ExtensionSettings />
    </StoreContext.Provider>,
  );
  await screen.findByText('Weather');
}

describe('extension network permissions', () => {
  it('lists declared hosts and attributed would-be-blocked requests', async () => {
    await show(status('report-only'));
    expect(screen.getByText('Connects to https://api.example.com')).toBeInTheDocument();
    expect(screen.getByText('Images from https://*.images.example.com')).toBeInTheDocument();
    expect(screen.getByText('Stylesheets from https://fonts.googleapis.com')).toBeInTheDocument();
    expect(
      screen.getByText('Would be blocked: https://evil.example.com (connect-src, 3×)'),
    ).toBeInTheDocument();
    // Unattributed app violations are not pinned on an extension.
    expect(screen.queryByText(/cdn\.example\.com/)).not.toBeInTheDocument();
    expect(document.querySelectorAll('.extension-csp-warning')).toHaveLength(1);
  });

  it('says blocked when the policy is enforced', async () => {
    await show(status('enforce'));
    expect(screen.getByText(/^Blocked: https:\/\/evil\.example\.com/)).toBeInTheDocument();
  });
});
