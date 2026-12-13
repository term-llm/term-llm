import { APIError } from '../api/client';
import { errorMessage } from '../domain/text';
import {
  recoveryCanApprove,
  recoveryStorageKey,
  type CommitPublishResult,
  type CommitWorkflowHost,
  type RecoveryAction,
  type RecoveryRequest,
} from './commit-store-types';

interface Admission {
  key: string;
  request: RecoveryRequest & { source_id: string };
  submitting?: Promise<string>;
}

const preparation = (action: string): boolean => action === 'rebase' || action === 'revise';

function progress(action: RecoveryAction | 'reconnect'): string {
  switch (action) {
    case 'rebase':
      return 'Rebasing onto the latest remote changes. If there’s a conflict, AI will prepare a fix for you to review.';
    case 'revise':
      return 'Preparing an updated fix. Nothing will be pushed until you approve.';
    case 'approve':
      return 'Publishing the approved fix…';
    default:
      return 'Checking the saved push recovery…';
  }
}

export function updateCommitHead(
  previous: Record<string, unknown> | null,
  head: string | undefined,
): Record<string, unknown> | null {
  if (!head || head === previous?.head_oid) return previous;
  return { ...previous, head_oid: head, short_oid: head.slice(0, 7) };
}

/** Recovery uses the same operation endpoint as publishing. Persist *only* the latest operation ID. */
export class CommitRecoveryWorkflow {
  // If admission times out, retry the same request and key within this page. Never put its text
  // or code in storage. This also lets a dismissed modal rejoin a POST still in progress.
  private readonly admissions = new Map<string, Admission>();

  constructor(
    private readonly host: CommitWorkflowHost,
    private readonly current: (epoch: number, sessionId: string) => boolean,
    private readonly poll: (
      sessionId: string,
      operationId: string,
      epoch: number,
      observe: (operation: Record<string, unknown>) => void,
    ) => Promise<Record<string, unknown>>,
  ) {}

  remember(sessionId: string, operationId: string): void {
    this.host.services.storage.setItem(recoveryStorageKey(sessionId), operationId);
  }

  savedOperation(sessionId: string): string {
    return (
      this.host.services.storage.getItem(recoveryStorageKey(sessionId)) ||
      this.admissions.get(sessionId)?.request.source_id ||
      ''
    );
  }

  forget(sessionId: string): void {
    this.admissions.delete(sessionId);
    this.host.services.storage.removeItem(recoveryStorageKey(sessionId));
  }

  async restore(sessionId: string, epoch: number): Promise<boolean> {
    const admission = this.admissions.get(sessionId);
    const operationId = this.savedOperation(sessionId);
    if (!admission && !operationId) return false;
    await this.run(sessionId, epoch, operationId, admission);
    return true;
  }

  async start(request: RecoveryRequest, epoch: number): Promise<void> {
    const state = this.host.state.peek();
    const recovery = state.publishResult?.recovery;
    if (!recovery || !state.recoveryOperationId || state.publishBusy || state.publishPending)
      return;
    if (request.action === 'rebase' && recovery.state !== 'behind') return;
    if (request.action === 'approve' && !recoveryCanApprove(recovery)) return;
    if (
      request.action === 'revise' &&
      (!['review', 'question', 'manual'].includes(recovery.state) ||
        (!request.instruction?.trim() && !Object.keys(request.edits || {}).length))
    )
      return;

    const admission: Admission = {
      key: `recovery_${crypto.randomUUID()}`,
      request: { ...request, source_id: state.recoveryOperationId },
    };
    this.admissions.set(state.sessionId, admission);
    await this.run(state.sessionId, epoch, '', admission);
  }

  async cancel(epoch: number): Promise<void> {
    const state = this.host.state.peek();
    const { sessionId, recoveryOperationId: operationId } = state;
    if (
      !state.publishBusy ||
      !preparation(state.recoveryAction) ||
      !operationId ||
      state.recoveryCancelling
    )
      return;
    this.host.patch({ recoveryCancelling: true, info: 'Requesting cancellation…', error: '' });
    try {
      await this.host.services.endpoints.cancelCommitOperation(sessionId, operationId);
      // An accepted DELETE requests cancellation; the operation's terminal snapshot says
      // whether anything was pushed. The original polling loop stays in charge of that.
      if (this.isPolling(epoch, sessionId, operationId))
        this.host.patch({ info: 'Cancellation requested. Waiting for the outcome…' });
    } catch (error) {
      if (!this.isPolling(epoch, sessionId, operationId)) return;
      if (error instanceof APIError && error.status === 409) {
        this.host.patch({ info: 'Too late to cancel. Checking the outcome…' });
      } else {
        this.host.patch({
          recoveryCancelling: false,
          info: 'Still checking the outcome…',
          error: `Could not request cancellation: ${errorMessage(error)}`,
        });
      }
    }
  }

  private isPolling(epoch: number, sessionId: string, operationId: string): boolean {
    const state = this.host.state.peek();
    return (
      this.current(epoch, sessionId) &&
      state.publishBusy &&
      state.recoveryOperationId === operationId
    );
  }

  private submit(sessionId: string, admission: Admission): Promise<string> {
    if (!admission.submitting) {
      admission.submitting = this.host.services.endpoints
        .createCommitOperation(
          sessionId,
          { kind: 'recovery', recovery: admission.request },
          admission.key,
        )
        .then((created) => {
          const operationId = String(created.operation_id || '');
          if (!operationId) throw new Error('Server returned no recovery operation');
          // Keep a closed modal resumable, but don't revive an earlier push
          // after a new commit has superseded it.
          if (this.admissions.get(sessionId) === admission) {
            this.remember(sessionId, operationId);
            this.admissions.delete(sessionId);
          }
          return operationId;
        })
        .catch((error: unknown) => {
          admission.submitting = undefined;
          if (
            this.admissions.get(sessionId) === admission &&
            error instanceof APIError &&
            [400, 403, 404, 409, 415, 422].includes(error.status)
          )
            this.admissions.delete(sessionId);
          throw error;
        });
    }
    return admission.submitting;
  }

  private async run(
    sessionId: string,
    epoch: number,
    operationId: string,
    admission?: Admission,
  ): Promise<void> {
    const action = admission?.request.action || 'reconnect';
    this.host.patch({
      phase: 'success',
      recoveryAction: action,
      recoveryCancelling: false,
      recoveryOperationId: admission ? '' : operationId,
      publishBusy: true,
      publishPending: true,
      publishForm: null,
      error: '',
      info: progress(action),
    });
    try {
      if (admission) operationId = await this.submit(sessionId, admission);
      const visited = new Set<string>();
      for (;;) {
        if (!this.current(epoch, sessionId)) return;
        this.host.patch({ recoveryOperationId: operationId });
        const operation = await this.poll(sessionId, operationId, epoch, (snapshot) =>
          this.observe(snapshot),
        );
        if (!this.current(epoch, sessionId)) return;
        const successor = operation.superseded_by;
        if (typeof successor !== 'string' || !successor) {
          this.finish(sessionId, operationId, operation);
          break;
        }
        visited.add(operationId);
        if (visited.has(successor)) throw new Error('The server returned a recovery cycle.');
        operationId = successor;
        this.remember(sessionId, operationId);
        this.host.patch({ recoveryAction: 'reconnect', recoveryCancelling: false });
      }
    } catch (error) {
      if (!this.current(epoch, sessionId)) return;
      const rejected = admission && !operationId && !this.admissions.has(sessionId);
      const missing = operationId && error instanceof APIError && error.status === 404;
      if (missing) this.host.services.storage.removeItem(recoveryStorageKey(sessionId));
      if (rejected || missing) {
        this.host.patch({
          publishPending: false,
          recoveryAction: '',
          recoveryOperationId: rejected ? admission.request.source_id : '',
          ...(missing ? { publishResult: null } : {}),
          error: missing ? 'The saved recovery is no longer available.' : errorMessage(error),
          info: '',
        });
      } else {
        this.host.patch({
          error: `Could not confirm recovery: ${errorMessage(error)} Reconnect to check the same operation before retrying.`,
          info: '',
        });
      }
    } finally {
      if (this.current(epoch, sessionId))
        this.host.patch({ publishBusy: false, recoveryCancelling: false });
    }
  }

  private observe(snapshot: Record<string, unknown>): void {
    const state = this.host.state.peek();
    const resumed = snapshot.recovery_action as RecoveryAction;
    if (state.recoveryCancelling) return;
    const action =
      state.recoveryAction === 'reconnect' && ['rebase', 'revise', 'approve'].includes(resumed)
        ? resumed
        : state.recoveryAction;
    const info =
      typeof snapshot.recovery_progress === 'string' && snapshot.recovery_progress
        ? snapshot.recovery_progress
        : action && progress(action);
    if (state.recoveryAction !== action || state.info !== info)
      this.host.patch({ recoveryAction: action, info });
  }

  private finish(sessionId: string, operationId: string, operation: Record<string, unknown>): void {
    const result = (operation.publish_result || {}) as CommitPublishResult;
    const recovery = result.recovery;
    const previous = this.host.state.peek();
    const initialHead = (operation.expected_fingerprint as { head_oid?: string } | undefined)
      ?.head_oid;
    if (!recovery) this.host.services.storage.removeItem(recoveryStorageKey(sessionId));
    this.host.patch({
      publishPending: false,
      publishResult: result,
      recoveryAction: '',
      recoveryOperationId: recovery ? operationId : '',
      result: updateCommitHead(
        previous.result,
        result.head_oid || recovery?.head_oid || (previous.result ? undefined : initialHead),
      ),
      info: result.pushed
        ? `Rebased and pushed${result.branch ? ` to ${result.branch}` : ''}.`
        : '',
      error:
        (recovery && operation.error_kind !== 'signing_failure') || result.pushed
          ? ''
          : String(operation.error || 'Recovery did not complete the push.'),
    });
    this.host.options.changed();
  }
}
