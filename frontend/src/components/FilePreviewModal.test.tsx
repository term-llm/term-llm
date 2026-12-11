import { act, fireEvent, render, screen, waitFor } from '@testing-library/preact';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from '../api/client';
import type { SessionFileResponse } from '../api/endpoints';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { testConfig } from '../stores/store-test-fixtures';
import { Markdown } from './Markdown';
import { Modals } from './Modals';

const copyTextMock = vi.fn<(_: string) => Promise<void>>(() => Promise.resolve());
vi.mock('../platform/clipboard', () => ({
  copyText: (value: string) => copyTextMock(value),
}));

describe('file:// link click and FilePreviewModal', () => {
  beforeEach(() => {
    copyTextMock.mockReset();
    copyTextMock.mockResolvedValue();
  });

  it('opens the lazy file preview modal with highlighted target lines and supports line selection', async () => {
    const store = new AppStore(testConfig);
    store.activeSessionId.value = 'sess-1';
    const sessionFile = vi.spyOn(store.endpoints, 'sessionFile').mockResolvedValue({
      kind: 'text',
      name: 'main.go',
      path: '/repo/main.go',
      display_path: 'main.go',
      language: 'go',
      markdown: false,
      size: 48,
      line_count: 4,
      content: 'package main\n\nfunc main() {\n}\n',
    });

    try {
      render(
        <StoreContext.Provider value={store}>
          <Markdown value="Inspect [main.go](file:///repo/main.go#L2-L3)." />
          <Modals />
        </StoreContext.Provider>,
      );

      const chip = screen.getByRole('button', { name: /main\.go/i });
      fireEvent.click(chip);

      const dialog = await screen.findByRole('dialog', { name: 'main.go' });
      expect(sessionFile).toHaveBeenCalledWith('sess-1', '/repo/main.go', expect.any(AbortSignal));
      await waitFor(() => {
        expect(dialog.querySelector('[data-line="2"]')).toHaveClass('is-target');
        expect(dialog.querySelector('[data-line="3"]')).toHaveClass('is-target');
        expect(dialog.querySelector('[data-line="1"]')).not.toHaveClass('is-target');
        expect(dialog.querySelector('.file-preview-code .hljs-keyword')?.textContent).toBe(
          'package',
        );
      });

      fireEvent.click(screen.getByRole('button', { name: 'Copy path' }));
      await waitFor(() => expect(copyTextMock).toHaveBeenCalledWith('main.go:2-3'));

      // Selecting another line updates the copy location.
      fireEvent.click(screen.getByRole('button', { name: 'Select line 4' }));
      fireEvent.click(screen.getByRole('button', { name: /Copy path|Copied/ }));
      await waitFor(() => expect(copyTextMock).toHaveBeenCalledWith('main.go:4'));
    } finally {
      store.dispose();
    }
  });

  it('defaults Markdown files to Rendered view without a line anchor and Source view with one', async () => {
    const store = new AppStore(testConfig);
    store.activeSessionId.value = 'sess-1';
    const mdResponse: SessionFileResponse = {
      kind: 'text',
      name: 'README.md',
      path: '/repo/README.md',
      display_path: 'README.md',
      language: 'markdown',
      markdown: true,
      size: 24,
      line_count: 3,
      content: '# Hello\n\nBody text.\n',
    };
    vi.spyOn(store.endpoints, 'sessionFile').mockResolvedValue(mdResponse);

    try {
      render(
        <StoreContext.Provider value={store}>
          <Modals />
        </StoreContext.Provider>,
      );

      act(() => store.openFilePreview({ path: '/repo/README.md', label: 'README.md' }));
      const dialog = await screen.findByRole('dialog', { name: 'README.md' });
      await waitFor(() => {
        expect(screen.getByRole('button', { name: 'Rendered' })).toHaveAttribute(
          'aria-pressed',
          'true',
        );
        expect(dialog.querySelector('.file-preview-markdown h1')?.textContent).toBe('Hello');
      });

      fireEvent.click(screen.getByRole('button', { name: 'Source' }));
      expect(dialog.querySelector('[data-line="1"]')).toHaveTextContent('# Hello');

      act(() => store.openFilePreview({ path: '/repo/README.md', line: 3, label: 'README.md' }));
      await waitFor(() => {
        expect(screen.getByRole('button', { name: 'Source' })).toHaveAttribute(
          'aria-pressed',
          'true',
        );
        expect(dialog.querySelector('[data-line="3"]')).toHaveClass('is-target');
      });
    } finally {
      store.dispose();
    }
  });

  it('browses directory links and supports navigating back', async () => {
    const store = new AppStore(testConfig);
    store.activeSessionId.value = 'sess-1';
    vi.spyOn(store.endpoints, 'sessionFile').mockImplementation(async (_id, path) => {
      if (path === '/repo/internal') {
        return {
          kind: 'directory',
          name: 'internal',
          path: '/repo/internal',
          display_path: 'internal',
          entries: [{ name: 'app.go', path: '/repo/internal/app.go', is_dir: false, size: 120 }],
        };
      }
      return {
        kind: 'text',
        name: 'app.go',
        path: '/repo/internal/app.go',
        display_path: 'internal/app.go',
        language: 'go',
        size: 120,
        line_count: 1,
        content: 'package internal\n',
      };
    });

    try {
      render(
        <StoreContext.Provider value={store}>
          <Modals />
        </StoreContext.Provider>,
      );

      act(() => store.openFilePreview({ path: '/repo/internal', label: 'internal' }));
      await screen.findByRole('dialog', { name: 'internal' });
      fireEvent.click(await screen.findByRole('button', { name: /app\.go/i }));

      const fileDialog = await screen.findByRole('dialog', { name: 'app.go' });
      await waitFor(() =>
        expect(
          fileDialog.querySelector('[data-line="1"] .file-preview-code-text'),
        ).toHaveTextContent('package internal'),
      );

      fireEvent.click(screen.getByRole('button', { name: 'Back to previous file' }));
      await screen.findByRole('dialog', { name: 'internal' });
    } finally {
      store.dispose();
    }
  });

  it('shows a clear out-of-workspace message with copyable path when blocked by the server', async () => {
    const store = new AppStore(testConfig);
    store.activeSessionId.value = 'sess-1';
    vi.spyOn(store.endpoints, 'sessionFile').mockRejectedValue(
      new APIError(
        'file is outside this session workspace',
        403,
        JSON.stringify({ error: { code: 'outside_workspace' } }),
        'outside_workspace',
      ),
    );

    try {
      render(
        <StoreContext.Provider value={store}>
          <Modals />
        </StoreContext.Provider>,
      );

      act(() => store.openFilePreview({ path: '/etc/hosts', line: 1, label: 'hosts' }));
      await screen.findByRole('dialog', { name: 'hosts' });
      expect(
        await screen.findByText(/outside the session’s authorized workspace/i),
      ).toBeInTheDocument();
      expect(screen.getByText('/etc/hosts:1')).toBeInTheDocument();
    } finally {
      store.dispose();
    }
  });
});
