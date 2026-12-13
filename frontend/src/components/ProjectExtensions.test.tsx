import { act, fireEvent, render, screen } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { Sidebar } from './Sidebar';

let store: AppStore;
const alpha = { id: 'a', name: 'Alpha' };
const beta = { id: 'b', name: 'Beta' };

beforeEach(() => {
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(testConfig);
  store.projectsEnabled.value = true;
  store.setSidebarView('projects');
  store.projects.value = [alpha, beta];
  extensionRuntime.loaded.value = ['roster'];
});

afterEach(() => {
  store.dispose();
  extensionRuntime.loaded.value = [];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
});

function show() {
  return render(
    <StoreContext.Provider value={store}>
      <Sidebar />
    </StoreContext.Provider>,
  );
}

describe('project extension mounts', () => {
  it('mounts late, preserves DOM across refresh and reorder, and releases each slot once', () => {
    const { container, unmount } = show();
    const cleanup = vi.fn();
    const renderSlot = vi.fn(({ element, projectId }) => {
      const button = document.createElement('button');
      button.textContent = `Chat in ${projectId}`;
      element.append(button);
      return () => cleanup(projectId);
    });
    let unregister!: () => void;
    act(() => {
      unregister = extensionHost(store, 'roster').projects.mount(renderSlot);
    });
    const original = screen.getByText('Chat in a');
    expect(original.closest('[data-project-id]')).toHaveAttribute('data-project-id', 'a');
    expect(original.parentElement).toHaveAttribute('data-extension-slot', 'roster');
    expect(document.querySelectorAll('[data-extension="roster"]')).toHaveLength(1);
    expect(renderSlot).toHaveBeenCalledTimes(2);
    act(() => {
      store.projects.value = [beta, { ...alpha, sessions: [testSession({ projectId: 'a' })] }];
    });
    expect(screen.getByText('Chat in a')).toBe(original);
    expect(renderSlot).toHaveBeenCalledTimes(2);
    expect(cleanup).not.toHaveBeenCalled();
    const toggle = container.querySelector('[data-project-id="a"] .project-group-toggle')!;
    fireEvent.click(toggle);
    expect(cleanup.mock.calls).toEqual([['a']]);
    expect(screen.queryByText('Chat in a')).toBeNull();
    fireEvent.click(toggle);
    expect(screen.getByText('Chat in a')).not.toBe(original);
    act(unregister);
    expect(screen.queryAllByText(/Chat in/)).toHaveLength(0);
    unmount();
    expect(cleanup.mock.calls.flat().sort()).toEqual(['a', 'a', 'b']);
  });

  it('isolates extension failures and only runs activated renderers for usable projects', () => {
    store.projects.value = [
      alpha,
      { ...beta, available: false },
      { id: 'c', name: 'Old', archived: true },
    ];
    const broken = extensionHost(store, 'broken');
    const roster = extensionHost(store, 'roster');
    const cleanup = vi.fn(() => {
      throw new Error('cleanup failed');
    });
    broken.projects.mount(({ element }) => {
      element.textContent = 'partial';
      throw new Error('render failed');
    });
    roster.projects.mount(({ element }) => {
      element.textContent = 'Ready';
      return cleanup;
    });
    const { unmount } = show();
    expect(screen.getByText('Ready')).toBeVisible();
    expect(extensionRuntime.errors.value).toEqual([]);
    act(() => {
      extensionRuntime.loaded.value = ['broken', 'roster'];
    });
    expect(extensionRuntime.errors.value).toEqual(['broken: Error: render failed']);
    expect(screen.queryByText('partial')).toBeNull();
    expect(screen.getByText('Ready')).toBeVisible();
    expect(cleanup).not.toHaveBeenCalled();
    act(() => {
      extensionRuntime.safeMode.value = true;
    });
    expect(screen.queryByText('Ready')).toBeNull();
    unmount();
    expect(cleanup).toHaveBeenCalledTimes(1);
    expect(extensionRuntime.errors.value).toContain('roster: Error: cleanup failed');
  });
});
