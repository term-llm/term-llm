import type { RushOperation } from '../domain/steering';
import { definitiveRejection } from '../api/client';
import { errorMessage } from '../domain/text';
import { uuid } from './store-utils';
import type { Attachment } from '../domain/types';
import type { PendingIntent } from '../platform/storage';
import type { PendingSteering, SendOptions } from './store-types';
import type { RunEngine } from './run-engine';

function update(actions: RunEngine, id: string, state?: PendingSteering['state']) {
  const entries = actions.steering.peek();
  actions.setSteering(
    state
      ? entries.map((entry) => (entry.id === id ? { ...entry, state } : entry))
      : entries.filter((entry) => entry.id !== id),
  );
}

export async function steer(
  actions: RunEngine,
  content: string,
  options: SendOptions,
  draft: { text: string; revision: number; attachments: Attachment[] },
): Promise<void> {
  const session = actions.sessionStore.activeSession.peek();
  const value = (options.inputText ?? content).trim();
  const displayContent = (options.displayContent ?? value).trim();
  const attachments = options.contentParts ? [] : draft.attachments;
  if (!session || (!value && !attachments.length && !options.contentParts?.length)) return;
  if (!actions.composer.attachmentsReady(attachments)) return;
  const id = uuid();
  const run = actions.runs.peek()[session.id]?.run;
  const responseId = run?.responseId || session.activeResponseId || '';
  const epoch = run?.epoch || 0;
  const canonical =
    actions.steeringCapabilities.peek()[session.id]?.protocol === 1 && Boolean(epoch);
  const entry: PendingSteering = {
    id,
    sessionId: session.id,
    content: displayContent || attachments.map((attachment) => attachment.name).join(', '),
    state: 'sending',
    author: actions.sessionStore.authors.viewer.value,
  };
  const intent: PendingIntent = {
    kind: 'steering',
    id,
    clientMessageId: id,
    content: entry.content,
    created: Date.now(),
    state: 'checking',
    attachments,
    steering: {
      responseId,
      epoch,
      canonical,
      draftText: options.preserveComposer ? undefined : draft.text,
      draftRevision: draft.revision,
    },
  };
  actions.setSteering([...actions.steering.peek(), entry]);
  let dispatched = false;
  try {
    const attachmentParts = await actions.composer.attachmentInputs(attachments);
    if (!actions.steering.peek().some((candidate) => candidate.id === id) || actions.isDisposed)
      return;
    if (actions.stops.peek()[session.id] || !actions.trackIntent(session.id, intent, true))
      return update(actions, id);
    if (options.onTransportStarted) actions.steeringReceipts.set(id, options.onTransportStarted);
    const parts = options.contentParts?.length ? options.contentParts : attachmentParts;
    const contentParts = [...parts, ...(value ? [{ type: 'input_text', text: value }] : [])];
    dispatched = true;
    await actions.services.endpoints.interrupt(
      session.id,
      {
        message: displayContent,
        ...(parts.length ? { content: contentParts } : {}),
        steering_id: id,
        client_message_id: id,
        ...(responseId ? { expected_response_id: responseId } : {}),
        ...(epoch ? { expected_run_epoch: epoch } : {}),
        delivery: 'steer',
      },
      id,
      canonical,
    );
    if (!actions.steeringIntent(session.id, id)) return; // Stream/state/Remove already accounted for it.
    if (actions.steering.peek().find((candidate) => candidate.id === id)?.state === 'removing') {
      await removeSteering(actions, entry, intent);
      return;
    }
    actions.acceptSteering(session.id, id);
    const capability = actions.steeringCapabilities.peek()[session.id];
    if (
      !actions.stops.peek()[session.id] &&
      capability?.protocol === 1 &&
      capability.unavailable_reason === 'no_user_steering'
    )
      actions.steeringCapabilities.value = {
        ...actions.steeringCapabilities.peek(),
        [session.id]: { ...capability, can_rush: true, unavailable_reason: undefined },
      };
    update(actions, id, 'pending');
    actions.host.publishSessionChange('run-changed', session.id, responseId, undefined, id);
  } catch (error) {
    if (actions.isDisposed || (dispatched && !actions.steeringIntent(session.id, id))) return;
    // A transport failure is not rejection. Keep the draft and fence repeated
    // Enter across reload until this exact id is found or explicitly removed.
    if (dispatched && !definitiveRejection(error)) {
      const removing =
        actions.steering.peek().find((candidate) => candidate.id === id)?.state === 'removing';
      const state = removing ? 'removing' : 'unconfirmed';
      actions.trackIntent(session.id, { ...intent, state });
      update(actions, id, state);
      await actions.readSteeringState(session.id);
      return;
    }
    actions.retireSteering(session.id, id);
    update(actions, id);
    if (options.onTransportFailed) options.onTransportFailed(error);
    else actions.services.toast(error, 'error');
  }
}

const removingSteering = new Set<string>();

export async function removeSteering(
  actions: RunEngine,
  entry: PendingSteering,
  intent?: PendingIntent,
) {
  const { sessionId, id } = entry;
  if (removingSteering.has(id)) return;
  removingSteering.add(id);
  const target = intent?.steering || actions.runs.peek()[sessionId]?.run;
  const canonical =
    intent?.steering?.canonical ?? actions.steeringCapabilities.peek()[sessionId]?.protocol === 1;
  try {
    if (canonical) await actions.services.endpoints.deleteInterrupt(sessionId, id, target, true);
    else await actions.services.endpoints.deleteInterrupt(sessionId, id);
    actions.retireSteering(sessionId, id, true);
    update(actions, id);
  } catch (error) {
    const pending = actions.steeringIntent(sessionId, id);
    actions.services.toast(`Could not remove steering: ${errorMessage(error)}`, 'error');
    update(actions, id, pending ? 'unconfirmed' : 'pending');
    if (pending) actions.trackIntent(sessionId, { ...pending, state: 'unconfirmed' });
  } finally {
    removingSteering.delete(id);
  }
}

export async function cancelSteering(actions: RunEngine, id: string): Promise<void> {
  const entry = actions.steering.peek().find((candidate) => candidate.id === id);
  if (!entry || entry.state === 'removing') return;
  const intent = actions.steeringIntent(entry.sessionId, id);
  if (entry.state === 'sending' && !intent) {
    update(actions, id);
    return;
  }
  if (intent) actions.trackIntent(entry.sessionId, { ...intent, state: 'removing' });
  update(actions, id, 'removing');
  // A run-fenced DELETE also wins against a POST still in transit.
  if (!intent || intent.steering?.canonical) await removeSteering(actions, entry, intent);
  else if (entry.state === 'unconfirmed') {
    await actions.readSteeringState(entry.sessionId);
    if (actions.steeringIntent(entry.sessionId, id) && !removingSteering.has(id)) {
      update(actions, id, 'unconfirmed');
      actions.services.toast('Removal unconfirmed. Stop the run before sending again.', 'error');
    }
  }
}

export async function admitRush(
  actions: RunEngine,
  op: RushOperation,
): Promise<RushOperation | null> {
  try {
    return await actions.services.endpoints.rush(op.session_id, {
      request_id: op.rush_id,
      expected_response_id: op.source_response_id,
      expected_run_epoch: op.source_run_epoch,
    });
  } catch (error) {
    if (!actions.isDisposed && !actions.stops.peek()[op.session_id])
      actions.services.toast(`Could not confirm rush: ${errorMessage(error)}`, 'error');
    // Absence from a read is not a fence against a delayed POST. Hide progress
    // but retain its exact source and ID for Stop.
    return definitiveRejection(error) ? null : { ...op, status: 'unconfirmed' };
  }
}
