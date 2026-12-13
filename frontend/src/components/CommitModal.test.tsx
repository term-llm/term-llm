import { act, fireEvent, render, screen, within } from '@testing-library/preact';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import type { Session } from '../domain/types';
import { CommitModal } from './CommitModal';
import { recoveryStorageKey, type PushRecovery } from '../stores/commit-store-types';

function fixture() {
  const store = new AppStore({
    prefix: '/ui',
    version: 'v1',
    sidebarCategories: ['all'],
    agentName: '',
    agentNames: [],
    title: '',
    locationSharing: false,
    worktrees: false,
    hub: null,
    vapidKey: '',
  });
  store.sessions.value = [{ id: 's1', messages: [] } as unknown as Session];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.modal.value = 'commit';
  store.commitStore.state.value = {
    ...store.commitStore.state.peek(),
    sessionId: 's1',
    phase: 'success',
    result: {
      head_oid: 'committed',
      short_oid: 'abc123',
      subject: 'Change A',
      message: 'Change A\n\nDetails',
    },
    status: {
      branch: 'main',
      staged: [{ path: 'a.ts', kind: 'modified' }],
      unstaged: [],
      untracked: [],
      fingerprint: { checkout_id: 'checkout' },
    },
  };
  store.endpoints.commitPublishPlan = vi.fn(async () => ({
    checkout_id: 'checkout',
    head_oid: 'committed',
    branch: 'main',
    remote: 'origin',
    url: 'git@github.com:test/repo.git',
    target: 'main',
    repository: 'https://github.com/test/repo',
    default_branch: 'main',
  }));
  render(
    <StoreContext.Provider value={store}>
      <CommitModal />
    </StoreContext.Provider>,
  );
  return store;
}

const recovered: PushRecovery = {
  state: 'review',
  branch: 'main',
  target: 'main',
  remote: 'origin',
  ahead: 1,
  behind: 2,
  head_oid: 'committed',
  candidate_oid: 'candidate',
  summary: 'The two draft changes now work together.',
  losses: ['The old cache shortcut would be removed.'],
  tests: 'not_run',
  hunks: [
    {
      id: 'h1',
      path: 'drafts.ts',
      commit: 'committed',
      base: 'base\n',
      local: 'mine\n',
      incoming: 'theirs\n',
      result: 'combined\n',
    },
  ],
};

function showRecovery(store: AppStore, recovery = recovered) {
  act(() => {
    localStorage.setItem(recoveryStorageKey('s1'), 'proposal');
    store.commitStore.state.value = {
      ...store.commitStore.state.peek(),
      recoveryOperationId: 'proposal',
      publishResult: { recovery },
    };
  });
}

function expectOnlyDone() {
  const complete = within(screen.getByRole('region', { name: 'Commit complete' }));
  expect(complete.getAllByRole('button')).toEqual([complete.getByRole('button', { name: 'Done' })]);
}

describe('CommitModal push recovery', () => {
  it('only opens an earlier proposal after Resume push on a clean checkout', async () => {
    const store = fixture();
    localStorage.setItem(recoveryStorageKey('s1'), 'proposal');
    store.endpoints.commitStatus = vi.fn(async () => ({
      branch: 'main',
      staged: [],
      unstaged: [],
      untracked: [],
      fingerprint: { head_oid: 'committed' },
    }));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'succeeded',
      publish_result: { recovery: recovered },
    }));
    store.endpoints.createCommitOperation = vi.fn();
    await act(async () => {
      await store.commitStore.open();
    });
    expect(screen.getByText('No changes to commit.')).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Approve & push' })).not.toBeInTheDocument();
    expect(store.endpoints.commitOperation).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole('button', { name: 'Resume push' }));
    expect(await screen.findByRole('button', { name: 'Approve & push' })).toBeEnabled();
    expect(store.endpoints.commitOperation).toHaveBeenCalledWith('s1', 'proposal');
    expect(store.endpoints.createCommitOperation).not.toHaveBeenCalled();
  });

  it('returns from a saved blocked recovery to Push without repeating the commit', async () => {
    const store = fixture();
    localStorage.setItem(recoveryStorageKey('s1'), 'blocked');
    store.endpoints.commitStatus = vi.fn(async () => ({
      branch: 'main',
      staged: [],
      unstaged: [],
      untracked: [],
      fingerprint: { checkout_id: 'checkout', head_oid: 'committed' },
    }));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'succeeded',
      publish_result: { recovery: { ...recovered, state: 'blocked' } },
    }));
    const create = (store.endpoints.createCommitOperation = vi.fn());
    await act(async () => {
      await store.commitStore.open();
    });
    await userEvent.click(screen.getByRole('button', { name: 'Resume push' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Back to commit' }));
    expect(screen.getByRole('button', { name: 'Push' })).toBeEnabled();
    expect(store.commitStore.state.peek().result?.head_oid).toBe('committed');
    expect(localStorage.getItem(recoveryStorageKey('s1'))).toBeNull();
    expect(create).not.toHaveBeenCalled();
  });

  it('keeps the approved fix available when Git cannot sign it', async () => {
    const store = fixture();
    showRecovery(store);
    store.endpoints.createCommitOperation = vi.fn(async () => ({ operation_id: 'attempt' }));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'failed',
      error_kind: 'signing_failure',
      error: 'Git could not sign. Nothing was pushed.',
      publish_result: { recovery: recovered },
    }));
    await userEvent.click(screen.getByRole('button', { name: 'Approve & push' }));
    expect(await screen.findByText(/Git could not sign/)).toBeVisible();
    expect(screen.getByRole('button', { name: 'Approve & push' })).toBeEnabled();
    expect(store.commitStore.state.peek().recoveryOperationId).toBe('attempt');
    expect(store.endpoints.createCommitOperation).toHaveBeenCalledTimes(1);
  });

  it('shows behind counts, explains automatic AI use, and dismisses without a mutation', async () => {
    const store = fixture();
    showRecovery(store, { ...recovered, state: 'behind' });
    const create = (store.endpoints.createCommitOperation = vi.fn());
    expect(screen.getByRole('heading', { name: 'Push paused' })).toBeVisible();
    expect(screen.getByText('2 new commits')).toBeVisible();
    expect(screen.getByText('1 commit saved locally')).toBeVisible();
    expect(screen.getByText(/AI provider will use the conflicting code/)).toBeVisible();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Rebase & push' })).toBeEnabled();
    await userEvent.click(screen.getByRole('button', { name: 'Not now' }));
    expect(localStorage.getItem(recoveryStorageKey('s1'))).toBeNull();
    expect(create).not.toHaveBeenCalled();
  });

  it('shows a plain-language outcome and loss, blocks failed tests, and requires one explicit approval', async () => {
    const store = fixture();
    showRecovery(store, { ...recovered, tests: 'failed' });
    const approve = () => screen.getByRole('button', { name: 'Approve & push' });
    expect(approve()).toBeDisabled();
    expect(screen.getByText('Tests failed — approval blocked')).toBeVisible();
    showRecovery(store);
    expect(approve()).toBeEnabled();
    expect(screen.getByText(recovered.summary!)).toBeVisible();
    expect(screen.getByText(recovered.losses![0])).toBeVisible();
    expect(screen.getByText('Tests not run')).toBeVisible();
    expect(screen.queryByText('Incoming change')).not.toBeInTheDocument();
    const instruction = screen.getByRole('textbox', { name: 'Tell me what to change' });
    await userEvent.type(instruction, 'Keep the cache shortcut');
    expect(approve()).toBeDisabled();
    await userEvent.clear(instruction);
    const create = (store.endpoints.createCommitOperation = vi.fn(async () => ({
      operation_id: 'approval',
    })));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'succeeded',
      publish_result: { pushed: true, head_oid: 'candidate', branch: 'main' },
    }));
    await userEvent.click(approve());
    expect(await screen.findByText('Rebased and pushed to main.')).toBeVisible();
    expectOnlyDone();
    expect(create).toHaveBeenCalledTimes(1);
    expect(create).toHaveBeenCalledWith(
      's1',
      { kind: 'recovery', recovery: { source_id: 'proposal', action: 'approve' } },
      expect.any(String),
    );
  });

  it('submits a question answer as steering and gives new manual edits their own review', async () => {
    const store = fixture();
    showRecovery(store, {
      ...recovered,
      state: 'question',
      question: 'Should the old shortcut stay?',
    });
    const create = (store.endpoints.createCommitOperation = vi.fn(async () => ({
      operation_id: 'updated',
    })));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'succeeded',
      publish_result: { recovery: { ...recovered, tests: 'passed' } },
    }));
    expect(screen.getByText('Should the old shortcut stay?')).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Approve & push' })).not.toBeInTheDocument();
    await userEvent.type(screen.getByRole('textbox', { name: 'Your answer' }), 'Keep it.');
    await userEvent.click(screen.getByRole('button', { name: 'Send answer' }));
    expect(create).toHaveBeenLastCalledWith(
      's1',
      {
        kind: 'recovery',
        recovery: { source_id: 'proposal', action: 'revise', instruction: 'Keep it.' },
      },
      expect.any(String),
    );
    await userEvent.click(await screen.findByRole('button', { name: 'View diff' }));
    expect(screen.getByText('Incoming change')).toBeVisible();
    expect(screen.getByText('Tests passed')).toBeVisible();
    await userEvent.click(screen.getByRole('button', { name: 'Edit result for hunk 1' }));
    fireEvent.input(screen.getByRole('textbox', { name: 'Result for hunk 1' }), {
      target: { value: '' },
    });
    expect(screen.getByRole('button', { name: 'Approve & push' })).toBeDisabled();
    expect(screen.getByText('Edits not tested')).toBeVisible();
    expect(screen.queryByText('Tests passed')).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Review my edits' }));
    expect(create).toHaveBeenLastCalledWith(
      's1',
      { kind: 'recovery', recovery: { source_id: 'updated', action: 'revise', edits: { h1: '' } } },
      expect.any(String),
    );
    expect(await screen.findByRole('button', { name: 'Approve & push' })).toBeEnabled();
    expect(screen.queryByRole('button', { name: 'Pushed' })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Don’t push' }));
    expect(create).toHaveBeenCalledTimes(2);
  });
});

describe('CommitModal publishing', () => {
  it('pushes with one click without stale staged counts or confirmation', async () => {
    const store = fixture();
    store.endpoints.createCommitOperation = vi.fn(async () => ({ operation_id: 'push-1' }));
    store.endpoints.commitOperation = vi.fn(async () => ({
      status: 'succeeded',
      publish_result: { pushed: true, branch: 'main' },
    }));
    expect(screen.getByRole('button', { name: 'Push' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Make PR' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Done' })).toBeEnabled();
    expect(screen.queryByText(/1 staged/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Push' }));
    expect(await screen.findByText('Pushed to origin/main.')).toBeVisible();
    expectOnlyDone();
    expect(store.endpoints.createCommitOperation).toHaveBeenCalledTimes(1);
    expect(store.endpoints.createCommitOperation).toHaveBeenCalledWith(
      's1',
      expect.objectContaining({ kind: 'push' }),
      expect.any(String),
    );
    expect(screen.queryByRole('button', { name: 'Confirm push' })).not.toBeInTheDocument();
    expect(screen.queryByText(/updates the remote branch directly/)).not.toBeInTheDocument();
    expect(store.commitStore.state.peek().publishForm).toBeNull();
    expect(screen.getByRole('button', { name: 'Done' })).toBeEnabled();
  });

  it('offers a PR but no repeat push when the pushed branch has changes to propose', () => {
    const store = fixture();
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishResult: { pushed: true, branch: 'main', has_pr_changes: true },
      };
    });
    expect(screen.getByRole('button', { name: 'Make PR' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Done' })).toBeEnabled();
    expect(screen.queryByRole('button', { name: /^Push(ed)?$/ })).not.toBeInTheDocument();
  });

  it('lets users review PR metadata and blocks head equal to base', async () => {
    const store = fixture();
    await userEvent.click(screen.getByRole('button', { name: 'Make PR' }));
    expect(await screen.findByLabelText('PR branch')).toHaveValue('pr/abc123');
    expect(screen.getByLabelText('Base branch')).toHaveValue('main');
    expect(screen.getByLabelText('PR title')).toHaveValue('Change A');
    expect(screen.getByLabelText('PR description')).toHaveValue('Details');
    await userEvent.click(screen.getByLabelText('Create as draft'));
    expect(store.commitStore.state.peek().publishForm?.draft).toBe(true);
    fireEvent.input(screen.getByLabelText('PR branch'), { target: { value: 'main' } });
    expect(screen.getByRole('button', { name: 'Push & make PR' })).toBeDisabled();
  });

  it('locks dismissal while publishing and renders safe PR links', async () => {
    const store = fixture();
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishBusy: true,
        publishPending: true,
      };
    });
    expect(screen.getByRole('button', { name: 'Done' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Reconnect' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Push' })).toBeDisabled();
    fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
    expect(store.modal.value).toBe('commit');
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishBusy: false,
      };
    });
    expect(screen.getByRole('button', { name: 'Reconnect' })).toBeEnabled();
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishBusy: true,
      };
    });
    expect(screen.queryByRole('button', { name: 'Reconnect' })).not.toBeInTheDocument();
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishBusy: false,
        publishPending: false,
        publishResult: { pushed: true, pr_url: 'https://github.com/test/repo/pull/1' },
      };
    });
    const link = screen.getByRole('link', { name: /Open pull request/ });
    expect(link).toHaveAttribute('href', 'https://github.com/test/repo/pull/1');
    expect(link).toHaveAttribute('rel', 'noopener noreferrer');
    expectOnlyDone();
    act(() => {
      store.commitStore.state.value = {
        ...store.commitStore.state.peek(),
        publishResult: { pr_url: 'javascript:alert(1)' },
      };
    });
    expect(screen.queryByRole('link', { name: /Open pull request/ })).not.toBeInTheDocument();
  });
});
