import '../styles/features/commit-recovery.css';
import { useId, useState } from 'preact/hooks';
import type { CommitStore } from '../stores/commit-store';
import {
  recoveryCanApprove,
  type CommitUIState,
  type PushRecovery,
  type RecoveryHunk,
} from '../stores/commit-store-types';
import { Icon } from './Icon';

export function CommitRecovery({ commit, state }: { commit: CommitStore; state: CommitUIState }) {
  const recovery = state.publishResult?.recovery;
  if (state.recoveryAction) {
    const canCancel = ['rebase', 'revise'].includes(state.recoveryAction);
    return (
      <section class="commit-recovery" aria-label="Push recovery">
        <h3 data-commit-focus tabIndex={-1}>
          {state.publishBusy ? 'Push recovery in progress' : 'Check push recovery'}
        </h3>
        {!commit.dismissalLocked(state) && (
          <p class="commit-note">
            You can close this dialog. To return, open /commit and choose Resume push.
          </p>
        )}
        <div class="commit-actions">
          {!state.publishBusy && (
            <button
              class="btn primary"
              type="button"
              onClick={() => void commit.reconnectPublish()}
            >
              Reconnect
            </button>
          )}
          {state.publishBusy && canCancel && (
            <button
              class="btn"
              type="button"
              disabled={!state.recoveryOperationId || state.recoveryCancelling}
              onClick={() => void commit.cancelRecovery()}
            >
              Cancel
            </button>
          )}
          {!commit.dismissalLocked(state) && (
            <button class="btn" type="button" onClick={() => commit.close()}>
              Close for now
            </button>
          )}
        </div>
      </section>
    );
  }
  if (!recovery) return null;
  if (recovery.state === 'behind') return <PushPaused commit={commit} recovery={recovery} />;
  if (recovery.state === 'blocked') {
    return (
      <section class="commit-recovery">
        <h3 data-commit-focus tabIndex={-1}>
          Can’t safely rebase
        </h3>
        <p>{recovery.summary || 'Push recovery is blocked. Check the checkout before retrying.'}</p>
        <div class="commit-actions">
          <button class="btn" type="button" onClick={() => commit.dismissRecovery()}>
            {state.result?.head_oid ? 'Back to commit' : 'Done'}
          </button>
        </div>
      </section>
    );
  }
  return <RecoveryReview key={state.recoveryOperationId} commit={commit} recovery={recovery} />;
}

function PushPaused({ commit, recovery }: { commit: CommitStore; recovery: PushRecovery }) {
  return (
    <section class="commit-recovery">
      <h3 data-commit-focus tabIndex={-1}>
        Push paused
      </h3>
      <div class="commit-recovery-graph" aria-label="Local and remote commits">
        <svg viewBox="0 0 42 64" aria-hidden="true" class="commit-recovery-rail">
          <path d="M32 16C32 43 10 39 10 60M10 49V60" />
          <circle class="commit-recovery-remote" cx="32" cy="16" r="4" />
          <circle class="commit-recovery-local" cx="10" cy="49" r="4" />
        </svg>
        <ul>
          <li>
            <code>
              {recovery.remote}/{recovery.target}
            </code>{' '}
            <span>
              {recovery.behind} new {recovery.behind === 1 ? 'commit' : 'commits'}
            </span>
          </li>
          <li>
            <code>{recovery.branch}</code>{' '}
            <span>
              {recovery.ahead}{' '}
              {recovery.ahead === 1 ? 'commit saved locally' : 'commits saved locally'}
            </span>
          </li>
        </ul>
      </div>
      <p>
        I’ll apply your changes to the latest version and try pushing again. If there’s a conflict,
        your AI provider will use the conflicting code to suggest a fix for your approval.
      </p>
      <div class="commit-actions">
        <button
          class="btn primary"
          type="button"
          onClick={() => void commit.recoverPush({ action: 'rebase' })}
        >
          Rebase &amp; push
        </button>
        <button class="btn" type="button" onClick={() => commit.dismissRecovery()}>
          Not now
        </button>
      </div>
    </section>
  );
}

function RecoveryReview({ commit, recovery }: { commit: CommitStore; recovery: PushRecovery }) {
  const [instruction, setInstruction] = useState('');
  const [edits, setEdits] = useState<Record<string, string>>({});
  const [showDiff, setShowDiff] = useState(false);
  const instructionId = useId();
  const diffId = useId();
  const reviewing = recovery.state === 'review';
  const asking = recovery.state === 'question';
  const edited = Object.keys(edits).length > 0;
  const canApprove = recoveryCanApprove(recovery);
  const tests = edited ? undefined : recovery.tests;
  const hue = tests === 'failed' ? 'commit-warning' : 'commit-recovery-evidence';
  return (
    <section class="commit-recovery">
      <p class="commit-recovery-context commit-note">
        <Icon class="glyph-icon" name="branch" /> <code>{recovery.branch}</code> · {recovery.ahead}{' '}
        {recovery.ahead === 1 ? 'commit' : 'commits'} to push to{' '}
        <code>
          {recovery.remote}/{recovery.target}
        </code>
      </p>
      <h3 data-commit-focus tabIndex={-1}>
        {reviewing && <Icon class="glyph-icon commit-recovery-spark" name="sparkles" />}{' '}
        {reviewing
          ? 'Review the proposed fix'
          : asking
            ? 'A question before pushing'
            : 'The conflict still needs a fix'}
      </h3>
      {recovery.summary && <p class="commit-recovery-summary">{recovery.summary}</p>}
      {asking && (
        <p class="commit-recovery-question">
          {recovery.question || 'How should the conflicting changes be combined?'}
        </p>
      )}
      {Boolean(recovery.losses?.length) && (
        <div class="commit-warning commit-recovery-losses">
          <strong>What this would leave out</strong>
          <ul>
            {recovery.losses?.map((loss, index) => (
              <li key={index}>{loss}</li>
            ))}
          </ul>
        </div>
      )}
      <div class="commit-recovery-tools">
        <div class={`${hue}${tests === 'passed' ? ' commit-recovery-passed' : ''}`}>
          <Icon
            class="glyph-icon"
            name={tests === 'passed' ? 'check' : tests === 'failed' ? 'alert-circle' : 'info'}
          />{' '}
          <strong>
            {tests === 'passed'
              ? 'Tests passed'
              : tests === 'failed'
                ? 'Tests failed — approval blocked'
                : edited
                  ? 'Edits not tested'
                  : 'Tests not run'}
          </strong>
          {!edited && recovery.test_message && <p>{recovery.test_message}</p>}
        </div>
        {Boolean(recovery.hunks?.length) && (
          <button
            class="btn"
            type="button"
            aria-expanded={showDiff}
            aria-controls={diffId}
            onClick={() => setShowDiff(!showDiff)}
          >
            <Icon class="glyph-icon" name="diff" /> {showDiff ? 'Hide diff' : 'View diff'}
          </button>
        )}
      </div>
      <div id={diffId} hidden={!showDiff}>
        {showDiff && (
          <div class="commit-recovery-diff">
            <p class="commit-note">
              Changes here are checked as a new proposal. Saving edits won’t push.
            </p>
            {recovery.hunks?.map((hunk, index) => (
              <HunkReview
                key={hunk.id}
                hunk={hunk}
                number={index + 1}
                draft={edits[hunk.id]}
                onEdit={(value) => {
                  const next = { ...edits };
                  if (value === undefined || value === hunk.result) delete next[hunk.id];
                  else next[hunk.id] = value;
                  setEdits(next);
                }}
              />
            ))}
            <button
              class="btn"
              type="button"
              disabled={!edited}
              onClick={() => void commit.recoverPush({ action: 'revise', edits })}
            >
              Review my edits
            </button>
          </div>
        )}
      </div>
      {(asking || Boolean(recovery.hunks?.length)) && (
        <form
          class="commit-recovery-steering"
          onSubmit={(event) => {
            event.preventDefault();
            if (instruction.trim() && !edited)
              void commit.recoverPush({ action: 'revise', instruction: instruction.trim() });
          }}
        >
          <label class="settings-label" for={instructionId}>
            {asking ? 'Your answer' : 'Tell me what to change'}
          </label>
          <div class="commit-recovery-steering-row">
            <input
              id={instructionId}
              class="settings-input"
              type="text"
              maxLength={4096}
              value={instruction}
              onInput={(event) => setInstruction(event.currentTarget.value)}
            />
            <button class="btn" type="submit" disabled={!instruction.trim() || edited}>
              {asking ? 'Send answer' : 'Revise fix'}
            </button>
          </div>
        </form>
      )}
      {edited && (
        <p class="commit-note">
          Review or undo your manual edits before approving or sending instructions.
        </p>
      )}
      <div class="commit-actions">
        {reviewing && (
          <button
            class="btn primary"
            type="button"
            disabled={!canApprove || edited || Boolean(instruction.trim())}
            onClick={() => void commit.recoverPush({ action: 'approve' })}
          >
            Approve &amp; push
          </button>
        )}
        <button class="btn" type="button" onClick={() => commit.dismissRecovery()}>
          Don’t push
        </button>
      </div>
    </section>
  );
}

function HunkReview({
  hunk,
  number,
  draft,
  onEdit,
}: {
  hunk: RecoveryHunk;
  number: number;
  draft?: string;
  onEdit: (value?: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const fieldId = useId();
  const result = draft ?? hunk.result;
  return (
    <section class="commit-recovery-hunk">
      <h4>
        <code>{hunk.path}</code> · Hunk {number}
      </h4>
      <div class="commit-recovery-snippets">
        <Snippet label="Incoming change" value={hunk.incoming} />
        <Snippet label="Your original change" value={hunk.local} />
      </div>
      <details>
        <summary>Original and surrounding code</summary>
        {hunk.before && <Snippet label="Before" value={hunk.before} />}
        <Snippet label="Common base" value={hunk.base} />
        {hunk.after && <Snippet label="After" value={hunk.after} />}
      </details>
      {editing ? (
        <div class="commit-recovery-edit">
          <label class="settings-label" for={fieldId}>
            Result for hunk {number}
          </label>
          <textarea
            id={fieldId}
            class="settings-input"
            spellcheck={false}
            rows={4}
            value={result ?? ''}
            onInput={(event) => onEdit(event.currentTarget.value)}
          />
          <div class="commit-actions">
            <button class="btn" type="button" onClick={() => onEdit(hunk.local)}>
              Use my change
            </button>
            <button class="btn" type="button" onClick={() => onEdit(hunk.incoming)}>
              Use incoming change
            </button>
            {result === undefined && (
              <button class="btn" type="button" onClick={() => onEdit('')}>
                Use empty result
              </button>
            )}
            <button
              class="btn"
              type="button"
              onClick={() => {
                onEdit();
                setEditing(false);
              }}
            >
              Undo edits
            </button>
          </div>
        </div>
      ) : (
        <div class="commit-recovery-edit">
          <Snippet
            label={draft !== undefined ? 'Your draft result' : 'Proposed result'}
            value={result}
          />
          <button
            class="btn"
            type="button"
            aria-label={`Edit result for hunk ${number}`}
            onClick={() => setEditing(true)}
          >
            Edit result
          </button>
        </div>
      )}
    </section>
  );
}

function Snippet({ label, value }: { label: string; value?: string }) {
  return (
    <div class="commit-recovery-snippet">
      <strong>{label}</strong>
      {value ? (
        <pre>
          <code>{value}</code>
        </pre>
      ) : (
        <p>{value === undefined ? 'No result yet' : '(empty)'}</p>
      )}
    </div>
  );
}
