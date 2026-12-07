import { useEffect, useRef, useState } from 'preact/hooks';
import { APIError } from '../api/client';
import type { ExtensionFinding, ExtensionPlan, ExtensionStatus } from '../stores/extension-runtime';
import { errorMessage } from '../domain/text';
import type { ExtensionInstallEndpoints } from '../api/extension-install';

export const shortCommit = (commit: string) => commit.slice(0, 7);

function humanBytes(n: number) {
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MiB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KiB`;
  return `${n} B`;
}

/** The Install from GitHub field. Previews open the review below it. */
export function ExtensionInstallForm({
  disabled,
  onPreview,
}: {
  disabled: boolean;
  onPreview: (source: string, name: string) => Promise<void>;
}) {
  const [source, setSource] = useState('');
  const [name, setName] = useState('');
  const submit = async (event: Event) => {
    event.preventDefault();
    if (source.trim()) await onPreview(source.trim(), name.trim());
  };
  return (
    <form class="extension-install" onSubmit={(event) => void submit(event)}>
      <label class="settings-label" for="extension-install-source">
        Install from GitHub
      </label>
      <div class="extension-install-row">
        <input
          id="extension-install-source"
          type="text"
          spellcheck={false}
          autoComplete="off"
          placeholder="owner/repo or a github.com URL"
          value={source}
          disabled={disabled}
          onInput={(event) => setSource(event.currentTarget.value)}
        />
        <button type="submit" class="btn" disabled={disabled || !source.trim()}>
          Preview
        </button>
      </div>
      <details class="extension-details">
        <summary>Install under a different ID</summary>
        <label class="settings-label" for="extension-install-name">
          Extension ID (optional)
        </label>
        <input
          id="extension-install-name"
          type="text"
          spellcheck={false}
          autoComplete="off"
          placeholder="derived from the repository"
          value={name}
          disabled={disabled}
          onInput={(event) => setName(event.currentTarget.value)}
        />
      </details>
    </form>
  );
}

const severityRank: Record<string, number> = { high: 0, medium: 1, low: 2 };
const shownFindings = 6;

function FindingItem({ finding: f }: { finding: ExtensionFinding }) {
  return (
    <li>
      <span class={`extension-severity is-${f.severity}`}>{f.severity}</span> {f.label}
      <code>
        {f.file}:{f.line} {f.excerpt}
      </code>
    </li>
  );
}

function Findings({ plan }: { plan: ExtensionPlan }) {
  if (!plan.findings.length) {
    return (
      <p class="extension-caption">
        {plan.current_commit
          ? 'Static check: nothing flagged on the changed lines.'
          : 'Static check: nothing flagged.'}
      </p>
    );
  }
  const sorted = [...plan.findings].sort(
    (a, b) => (severityRank[a.severity] ?? 3) - (severityRank[b.severity] ?? 3),
  );
  const high = sorted.filter((f) => f.severity === 'high').length;
  const rest = sorted.slice(shownFindings);
  return (
    <div class="extension-findings">
      <p class="extension-caption">
        Static check (patterns only; the code was not run): {sorted.length} finding
        {sorted.length === 1 ? '' : 's'}
        {high ? `, ${high} high` : ''}.
      </p>
      <ul>
        {sorted.slice(0, shownFindings).map((f) => (
          <FindingItem key={`${f.rule}:${f.file}:${f.line}`} finding={f} />
        ))}
      </ul>
      {rest.length > 0 && (
        <details class="extension-details">
          <summary>Show {rest.length} more</summary>
          <ul>
            {rest.map((f) => (
              <FindingItem key={`${f.rule}:${f.file}:${f.line}`} finding={f} />
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}

function ReviewResult({ plan }: { plan: ExtensionPlan }) {
  if (plan.review_unavailable) {
    return (
      <p class="extension-caption" role="status">
        AI review unavailable ({plan.review_error}). Only the static check ran.
      </p>
    );
  }
  if (plan.review_error) {
    return (
      <p class="extension-error" role="alert">
        The AI review failed: {plan.review_error}. Extension code can make a review fail on purpose,
        so this counts as a high-severity result.
      </p>
    );
  }
  const review = plan.review;
  if (!review) return null;
  return (
    <div class="extension-review" role="status">
      <p class="extension-caption">AI review ({review.model}):</p>
      <p>{review.summary}</p>
      {review.concerns.length ? (
        <ul>
          {[...review.concerns]
            .sort((a, b) => (severityRank[a.severity] ?? 3) - (severityRank[b.severity] ?? 3))
            .map((c, i) => (
              <li key={i}>
                <span class={`extension-severity is-${c.severity}`}>{c.severity}</span>{' '}
                {c.file && (
                  <code>
                    {c.file}
                    {c.line ? `:${c.line}` : ''}
                  </code>
                )}{' '}
                {c.what}
              </li>
            ))}
        </ul>
      ) : (
        <p class="extension-caption">No concerns raised.</p>
      )}
      {review.incomplete && (
        <p class="extension-caption">
          The review is incomplete; some files were too large to include.
        </p>
      )}
      <p class="extension-caption">An AI review can miss things. Only install code you trust.</p>
    </div>
  );
}

/**
 * Review screen for an install or update. Installing with the scan checked runs
 * the AI review first and stops if anything high-severity comes up, so the user
 * has to accept the risk explicitly.
 */
export function ExtensionPlanReview({
  plan,
  endpoints,
  onPlan,
  onDone,
  onCancel,
}: {
  plan: ExtensionPlan;
  endpoints: ExtensionInstallEndpoints;
  onPlan: (plan: ExtensionPlan) => void;
  /** Called after a successful apply with the plan as finally reviewed. */
  onDone: (status: ExtensionStatus, plan: ExtensionPlan) => void;
  /** Called when the user cancels, or with a notice when the plan expired. */
  onCancel: (notice?: string) => void;
}) {
  const heading = useRef<HTMLElement>(null);
  useEffect(() => heading.current?.focus(), []);
  const [scan, setScan] = useState(plan.review_recommended);
  const [acceptRisk, setAcceptRisk] = useState(false);
  const [allowJS, setAllowJS] = useState(false);
  const [busy, setBusy] = useState('');
  const [error, setError] = useState('');
  const update = Boolean(plan.current_commit);
  const verb = update ? 'Update' : 'Install';
  // Scanning first is always allowed; the result decides whether risk needs accepting.
  const scanning = scan && !plan.reviewed;
  const blocked = (plan.adds_js && !allowJS) || (!scanning && plan.risky && !acceptRisk);
  const proceed = async () => {
    if (!plan.plan_id) return;
    setError('');
    try {
      let current = plan;
      if (scanning) {
        setBusy('Reviewing with the extension-reviewer agent…');
        current = await endpoints.review(plan.plan_id);
        onPlan(current);
        // Stop so the user reads the result before anything risky installs.
        if (current.risky) return;
      }
      setBusy(update ? 'Updating…' : 'Installing…');
      const status = await endpoints.apply(plan.plan_id, {
        accept_risk: acceptRisk,
        allow_js: allowJS,
      });
      onDone(status, current);
    } catch (err) {
      if (err instanceof APIError && err.status === 410) {
        onCancel('That preview expired. Preview the extension again.');
        return;
      }
      setError(errorMessage(err));
    } finally {
      setBusy('');
    }
  };
  return (
    <section class="extension-plan" aria-label={`${verb} ${plan.title || plan.id}`}>
      <strong ref={heading} tabIndex={-1}>
        {plan.title || plan.id} <small>({plan.id})</small>
      </strong>
      {plan.description && <p class="extension-caption">{plan.description}</p>}
      <dl class="extension-plan-facts">
        <dt>Source</dt>
        <dd>
          <code>{plan.source}</code>
          {plan.official && ' · Official'}
        </dd>
        <dt>Commit</dt>
        <dd>
          <code>
            {update && `${shortCommit(plan.current_commit || '')} → `}
            {shortCommit(plan.commit)}
          </code>
        </dd>
        <dt>Contains</dt>
        <dd>{plan.has_js ? 'JavaScript' : 'CSS only'}</dd>
        <dt>Files</dt>
        <dd>
          {plan.file_count} ({humanBytes(plan.size)})
        </dd>
      </dl>
      {plan.changes && (
        <ul class="extension-changes">
          {plan.changes.added.map((f) => (
            <li key={`+${f}`}>+ {f}</li>
          ))}
          {plan.changes.changed.map((f) => (
            <li key={`~${f}`}>~ {f}</li>
          ))}
          {plan.changes.removed.map((f) => (
            <li key={`-${f}`}>- {f}</li>
          ))}
          {plan.changes.dropped.length > 0 && (
            <li class="extension-caption">
              Local files that aren’t part of the extension stay in the rollback copy:{' '}
              {plan.changes.dropped.join(', ')}
            </li>
          )}
        </ul>
      )}
      {plan.has_js && (
        <p class="extension-warning">
          {plan.adds_js
            ? 'This update adds JavaScript to a CSS-only extension. '
            : 'This extension contains JavaScript. '}
          It runs in your signed-in session and can read your conversations and act as you.
        </p>
      )}
      <Findings plan={plan} />
      <ReviewResult plan={plan} />
      {!plan.reviewed && (
        <label class="extension-check">
          <input
            type="checkbox"
            checked={scan}
            disabled={Boolean(busy)}
            onChange={(event) => setScan(event.currentTarget.checked)}
          />
          Scan for safety with the AI reviewer first
        </label>
      )}
      {plan.risky && (
        <label class="extension-check is-risk">
          <input
            type="checkbox"
            checked={acceptRisk}
            disabled={Boolean(busy)}
            onChange={(event) => setAcceptRisk(event.currentTarget.checked)}
          />
          The checks flagged high-severity issues. I’ve read them and accept the risk.
        </label>
      )}
      {plan.adds_js && (
        <label class="extension-check">
          <input
            type="checkbox"
            checked={allowJS}
            disabled={Boolean(busy)}
            onChange={(event) => setAllowJS(event.currentTarget.checked)}
          />
          Allow this extension to run JavaScript
        </label>
      )}
      {error && (
        <p class="extension-error" role="alert">
          {error}
        </p>
      )}
      {busy && (
        <p class="extension-caption" role="status">
          {busy}
        </p>
      )}
      <div class="extension-plan-actions">
        <button type="button" class="btn" disabled={Boolean(busy)} onClick={() => onCancel()}>
          Cancel
        </button>
        <button
          type="button"
          class="btn primary"
          disabled={Boolean(busy) || blocked}
          onClick={() => void proceed()}
        >
          {scanning ? `Scan and ${verb.toLowerCase()}` : verb}
        </button>
      </div>
      {!update && (
        <p class="extension-caption">It installs disabled. Turn it on in the list below.</p>
      )}
    </section>
  );
}
