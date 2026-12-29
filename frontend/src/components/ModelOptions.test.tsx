import { render, screen, waitFor, within } from '@testing-library/preact';
import userEvent from '@testing-library/user-event';
import { expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { Header } from './Header';

it('refreshes a recently loaded list when the runtime picker opens', async () => {
  const store = new AppStore(testConfig);
  store.sessions.value = [testSession()];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.selectedProvider.value = 'claude-bin';
  const old = { id: 'opus', display_name: 'Opus 5.5' };
  store.endpoints.models = vi.fn(async () => ({ data: [old] }));
  try {
    await store.loadModels();
    store.endpoints.models = vi.fn(async () => ({
      data: [
        { id: 'opus', display_name: 'Opus 5.6' },
        { id: 'claude-opus-5', display_name: 'Opus 5', other_version: true },
        { id: 'next', display_name: 'Next', unavailable_reason: 'Update Claude Code' },
      ],
    }));
    render(
      <StoreContext.Provider value={store}>
        <Header />
      </StoreContext.Provider>,
    );
    await userEvent.click(screen.getByRole('button', { name: /^Runtime settings:/ }));
    await waitFor(() => expect(screen.getByRole('option', { name: 'Opus 5.6' })).toBeEnabled());
    expect(screen.getByRole('option', { name: 'Next (Update Claude Code)' })).toBeDisabled();
    const others = screen.getByRole('group', { name: 'Other versions' });
    expect(within(others).getAllByRole('option')).toEqual([
      screen.getByRole('option', { name: 'Opus 5' }),
    ]);
  } finally {
    store.dispose();
  }
});
