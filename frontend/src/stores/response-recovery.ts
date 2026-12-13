import { batch, type Signal } from '@preact/signals';
import type { SessionStore } from './session-store';
import type { RunEngine } from './run-engine';
import {
  initialProjection,
  projectModelSwapProgress,
  responseSubagentProgress,
  type ResponseProjection,
} from '../domain/response';
import { parsePendingToolCalls } from '../domain/client-tools';
import { convertServerMessages, olderTranscriptAnchors } from '../domain/transcript';
import type {
  ApprovalPrompt,
  AskUserPrompt,
  CurrentPlan,
  Message,
  ToolCall,
} from '../domain/types';
import { rebaseHubAssetURL, type AppConfig } from '../app/config';
import { approvalPrompt, askUserPrompt, listFrom, recordValue } from './store-utils';
import type { InteractionStore } from './interaction-store';

function retainInitiatingMessages(existing: Message[], incoming: Message[]): Message[] {
  const incomingIDs = new Set(incoming.map((message) => message.id));
  const incomingClientIDs = new Set(
    incoming.map((message) => message.clientMessageId).filter(Boolean),
  );
  const initiating = existing.filter(
    (message) =>
      message.role === 'user' &&
      Boolean(message.clientMessageId) &&
      message.id === `pending_${message.clientMessageId}` &&
      !incomingIDs.has(message.id) &&
      !incomingClientIDs.has(message.clientMessageId),
  );
  return [...initiating, ...incoming];
}

// Recovery snapshots have a different wire format from live response events.
export function projectSnapshot(
  snapshot: Record<string, unknown>,
  sessionId: string,
  responseId: string,
  current: ResponseProjection | undefined,
  config: AppConfig,
) {
  const recovery = recordValue(snapshot.recovery) || {};
  const existing =
    current ||
    initialProjection({
      responseId,
      sessionId,
      epoch: Number(snapshot.run_epoch) || 1,
      status: 'streaming',
      lastSequence: 0,
      startedRev: Number(snapshot.started_rev) || 0,
      startedAt: Number(snapshot.started_at) || undefined,
      endedAt: Number(snapshot.ended_at) || undefined,
      reconnects: 0,
    });
  const rawMessages = listFrom(recovery, 'messages').length
    ? listFrom(recovery, 'messages')
    : listFrom(snapshot, 'messages');
  const projected: Message[] = rawMessages
    .map((raw, index) => {
      if (Array.isArray(raw.parts))
        return convertServerMessages([raw], {
          rebaseAssetURL: (url) => rebaseHubAssetURL(config, url),
        })[0];
      const clientMessageId = String(raw.clientMessageId || raw.client_message_id || '').trim();
      const projectedResponseId = String(raw.responseId || raw.response_id || responseId).trim();
      const segmentOrdinal = Number(raw.assistantSegmentOrdinal ?? raw.assistant_segment_ordinal);
      const segmentStartSequence = Number(raw.segmentStartSequence ?? raw.segment_start_sequence);
      const segmentEndSequence = Number(raw.segmentEndSequence ?? raw.segment_end_sequence);
      const interruptState = String(raw.interruptState || raw.interrupt_state || '').trim();
      const rawRole = String(raw.role || 'assistant');
      const role = rawRole === 'compaction-ref' ? 'compaction-boundary' : rawRole;
      const eventSequence = Number(
        raw.eventSequence ?? raw.event_sequence ?? raw.compaction_sequence,
      );
      const compactionSeq = Number(raw.compactionSeq ?? raw.compaction_seq);
      const compactionCount = Number(raw.compactionCount ?? raw.compaction_count);
      const recoveredAt = Date.now();
      const tools = Array.isArray(raw.tools)
        ? raw.tools.map((value) => {
            const tool = recordValue(value) || {};
            const status = String(tool.status || 'running') as ToolCall['status'];
            const rawDuration = tool.durationMs ?? tool.duration_ms;
            const durationMs = rawDuration == null ? undefined : Math.max(0, Number(rawDuration));
            const reportedStart = Number(tool.startedAt ?? tool.started_at) || undefined;
            const subagentProgress = responseSubagentProgress(
              tool.subagentProgress ?? tool.subagent_progress,
            );
            const startedAt =
              status === 'running' && durationMs !== undefined && Number.isFinite(durationMs)
                ? recoveredAt - durationMs
                : reportedStart;
            return {
              ...tool,
              id: String(tool.id || ''),
              name: String(tool.name || 'tool'),
              status,
              ...(subagentProgress ? { subagentProgress } : {}),
              ...(startedAt ? { startedAt } : {}),
              ...(Number(tool.endedAt ?? tool.ended_at)
                ? { endedAt: Number(tool.endedAt ?? tool.ended_at) }
                : {}),
              ...(durationMs !== undefined && Number.isFinite(durationMs) ? { durationMs } : {}),
            } satisfies ToolCall;
          })
        : undefined;
      return {
        ...raw,
        id: String(raw.id || `${responseId}:snapshot:${index}`),
        role,
        content:
          role === 'compaction-boundary'
            ? String(raw.content || raw.text || 'Context compacted')
            : String(raw.content || raw.text || ''),
        created: Number(raw.created || raw.created_at) || Date.now(),
        responseId: projectedResponseId || responseId,
        ...(role === 'reasoning'
          ? {
              reasoningKind: String(raw.kind || ''),
              reasoningTitle: String(raw.title || ''),
              reasoningIndex: Number(raw.reasoning_index) || 0,
            }
          : {}),
        ...(tools ? { tools } : {}),
        ...(clientMessageId ? { clientMessageId } : {}),
        ...(Number.isFinite(segmentOrdinal) ? { assistantSegmentOrdinal: segmentOrdinal } : {}),
        ...(Number.isFinite(segmentStartSequence) ? { segmentStartSequence } : {}),
        ...(Number.isFinite(segmentEndSequence) ? { segmentEndSequence } : {}),
        ...(Number.isFinite(eventSequence) ? { eventSequence } : {}),
        ...(role === 'model-swap'
          ? {
              boundaryId: String(raw.boundaryId || raw.boundary_id || '').trim(),
              fromProvider: String(raw.fromProvider || raw.from_provider || '').trim(),
              fromModel: String(raw.fromModel || raw.from_model || '').trim(),
              fromEffort: String(raw.fromEffort || raw.from_reasoning_effort || '').trim(),
              toProvider: String(raw.toProvider || raw.to_provider || '').trim(),
              toModel: String(raw.toModel || raw.to_model || '').trim(),
              toEffort: String(raw.toEffort || raw.to_reasoning_effort || '').trim(),
              swapStatus: String(raw.swapStatus || raw.swap_status || '').trim(),
              swapStrategy: String(raw.swapStrategy || raw.swap_strategy || '').trim(),
            }
          : {}),
        ...(Number.isFinite(compactionSeq) ? { compactionSeq } : {}),
        ...(Number.isFinite(compactionCount) ? { compactionCount } : {}),
        ...(interruptState ? { interruptState } : {}),
      } as Message;
    })
    .filter(Boolean);
  const status = String(snapshot.status || 'in_progress');
  let recoveredAskUser: AskUserPrompt | null = null;
  let recoveredApproval: ApprovalPrompt | null = null;
  let recoveredModelSwap: ResponseProjection['modelSwap'];
  for (const entry of listFrom(recovery, 'events')) {
    const eventType = String(entry.event || entry.type || '');
    const payload = entry.payload ?? entry;
    if (eventType === 'response.model_swap.progress')
      recoveredModelSwap = projectModelSwapProgress(recordValue(payload) || {}, recoveredModelSwap);
    if (eventType === 'response.ask_user.prompt')
      recoveredAskUser = askUserPrompt(payload, sessionId) || recoveredAskUser;
    if (eventType === 'response.approval.prompt')
      recoveredApproval = approvalPrompt(payload, sessionId) || recoveredApproval;
  }
  const terminal = ['completed', 'cancelled', 'failed'].includes(status);
  if (terminal) {
    recoveredAskUser = null;
    recoveredApproval = null;
  }
  const snapshotSequence = Math.max(
    0,
    Number(snapshot.last_sequence_number ?? recovery.sequence_number) || 0,
  );
  const snapshotError = recordValue(snapshot.error);
  const snapshotUsage = recordValue(snapshot.usage);
  let recoveredPlan = existing.plan;
  for (const tool of projected.flatMap((message) => message.tools || [])) {
    if (tool.name !== 'update_plan' || tool.status !== 'done' || tool.resultStatus === 'error')
      continue;
    try {
      const value = JSON.parse(tool.arguments || '{}') as CurrentPlan;
      if (Array.isArray(value.plan)) recoveredPlan = value;
    } catch {
      /* Preserve the last authoritative plan if recovered arguments are invalid. */
    }
  }
  const next: ResponseProjection = {
    ...existing,
    askUser: recoveredAskUser,
    approval: recoveredApproval,
    modelSwap: terminal ? undefined : recoveredModelSwap,
    plan: recoveredPlan,
    pendingGuardian: {},
    // The snapshot is authoritative for response output. Keep the initiating
    // user row until transcript bodies contain the matching client id; the
    // response recovery payload may legitimately omit that input row.
    messages: retainInitiatingMessages(existing.messages, projected),
    usage: Object.keys(snapshotUsage || {}).length
      ? (snapshotUsage as ResponseProjection['usage'])
      : null,
    phase: undefined,
    retry: undefined,
    run: {
      ...existing.run,
      responseId,
      epoch: Number(snapshot.run_epoch) || existing.run.epoch,
      status:
        status === 'failed'
          ? 'failed'
          : status === 'completed'
            ? 'completed'
            : status === 'cancelled'
              ? 'cancelled'
              : 'streaming',
      lastSequence: snapshotSequence,
      startedRev: Number(snapshot.started_rev) || existing.run.startedRev,
      startedAt: Number(snapshot.started_at) || existing.run.startedAt,
      endedAt: Number(snapshot.ended_at) || existing.run.endedAt,
      finalRev: terminal ? Number(snapshot.final_rev) || 0 : undefined,
      durableHandoff: terminal ? snapshot.durable_handoff === true : undefined,
      continuationResponseId: String(snapshot.continuation_response_id || '') || undefined,
      pendingToolCalls:
        status === 'completed' ? parsePendingToolCalls(snapshot.pending_client_calls) : undefined,
      error:
        status === 'failed'
          ? String(snapshotError?.message || existing.run.error || 'Response failed')
          : undefined,
    },
  };
  return { next, projected, terminal, recovery };
}

function recoverInteractions(
  store: InteractionStore,
  next: ResponseProjection,
  recovery: Record<string, unknown>,
  terminal: boolean,
) {
  const {
    askUser: recoveredAskUser,
    approval: recoveredApproval,
    run: { sessionId, responseId },
  } = next;
  if (terminal) store.cancelOutstandingForResponse(sessionId, responseId);
  if (recoveredAskUser?.callId)
    store.present('ask-user', sessionId, responseId, recoveredAskUser.callId, recoveredAskUser);
  else if (store.askUser.peek()?.sessionId === sessionId) store.askUser.value = null;
  if (recoveredApproval?.id)
    store.present('approval', sessionId, responseId, recoveredApproval.id, recoveredApproval);
  else if (store.approval.peek()?.sessionId === sessionId) store.approval.value = null;
  for (const resolved of listFrom(recovery, 'resolved_interactions')) {
    const requestId = String(resolved.request_id || '');
    const kind = String(resolved.kind || '') === 'approval' ? 'approval' : 'ask-user';
    if (requestId)
      store.resolve(
        kind,
        sessionId,
        responseId,
        requestId,
        String(resolved.outcome || 'resolved'),
        Number(resolved.resolved_at) || Date.now(),
      );
  }
}

type Runs = Signal<Record<string, ResponseProjection>>;

export function installSnapshot(
  engine: RunEngine,
  snapshot: Record<string, unknown>,
  result: ReturnType<typeof projectSnapshot>,
) {
  const { next, terminal, recovery, projected } = result;
  const {
    runs,
    sessionStore: sessions,
    plans,
    interactionsStore: interactions,
    clientTools,
  } = engine;
  const {
    run: { sessionId, responseId },
    plan: recoveredPlan,
  } = next;
  if (
    !terminal &&
    !engine.locallyStoppedResponses.has(responseId) &&
    !engine.stops.peek()[sessionId]
  ) {
    for (const call of listFrom(snapshot, 'pending_inline_client_tools')) {
      clientTools.inlineRequested(sessionId, responseId, {
        callId: String(call.call_id || ''),
        name: String(call.name || ''),
        arguments: String(call.arguments || '{}'),
      });
    }
  }
  // Recovery must publish the continuation before terminal controls unlock.
  // Older snapshots may omit it; preserve the known cursor (including an
  // explicit clear) until authoritative session state arrives.
  const knownContinuationId = sessions.sessions
    .peek()
    .find((session) => session.id === sessionId)?.lastResponseId;
  const continuationId =
    snapshot.continuation_response_id === undefined
      ? knownContinuationId === undefined
        ? responseId
        : knownContinuationId
      : String(snapshot.continuation_response_id || '').trim() || null;
  batch(() => {
    runs.value = { ...runs.peek(), [sessionId]: next };
    engine.retireCommittedIntents(sessionId, projected);
    sessions.patch(sessionId, {
      ...(snapshot.provider ? { activeProvider: String(snapshot.provider) } : {}),
      ...(snapshot.model ? { activeModel: String(snapshot.model) } : {}),
      ...(Object.hasOwn(snapshot, 'reasoning_effort')
        ? { activeEffort: String(snapshot.reasoning_effort || '') }
        : {}),
    });
    if (terminal)
      sessions.patch(sessionId, {
        activeResponseId: null,
        activeRun: false,
        lastResponseId: continuationId,
      });
  });
  if (sessionId === sessions.activeSessionId.peek()) {
    plans.current.value = recoveredPlan;
    if (!recoveredPlan) {
      plans.openState.value = false;
      plans.seen.value = '';
    }
  }

  recoverInteractions(interactions, next, recovery, terminal);
}

// The response projection can be retired only after its exact durable revision
// is present. Snapshot and transcript recovery share that projection.
export function mergeTranscript(
  selected: Record<string, unknown>,
  sessionId: string,
  targetRev: number,
  preserveLiveRun: boolean,
  sessions: SessionStore,
  runs: Runs,
  retiredResponses: Set<string>,
) {
  const source = recordValue(selected.selected_session);
  const sideload = recordValue(selected.selected_transcript);
  const bodies = recordValue(sideload?.bodies);
  if (!source || !bodies) return;
  const incomingRevision = Number(bodies.rev ?? source.transcript_rev ?? source.rev);
  const incoming = {
    ...sessions.sessionFrom({
      ...source,
      // The bodies revision is the generation of the messages being installed.
      // Prefer it over summary metadata, which may have advanced independently.
      transcript_rev: bodies.rev ?? source.transcript_rev ?? source.rev,
      messages: listFrom(bodies, 'messages', 'items'),
    }),
    olderTranscriptAnchors: olderTranscriptAnchors(sideload || {}),
    ...(Number.isFinite(incomingRevision) ? { messageBodiesRev: incomingRevision } : {}),
  };
  const incomingRev = incoming.messageBodiesRev || 0;
  const currentSession = sessions.sessions.peek().find((session) => session.id === sessionId);
  const currentRev = currentSession?.messageBodiesRev ?? currentSession?.transcriptRev ?? 0;
  if (incomingRev < currentRev) return;
  // Never combine a terminal projection with transcript bodies whose
  // generation cannot prove that they contain the durable handoff.
  if (targetRev && incomingRev < targetRev) return;
  const projection = runs.peek()[sessionId];
  const finalRev = projection?.run.finalRev || 0;
  const retireProjection = Boolean(
    projection &&
    ['completed', 'cancelled', 'failed'].includes(projection.run.status) &&
    projection.run.durableHandoff === true &&
    finalRev > 0 &&
    incomingRev >= finalRev,
  );
  batch(() => {
    sessions.update(sessionId, (session) =>
      // Selected-session payloads own transcript bodies, not live response
      // ownership. An active projection remains the lifecycle authority
      // until a terminal event/snapshot is installed.
      sessions.mergeSession(session, incoming, true, preserveLiveRun),
    );
    if (retireProjection && projection) {
      retiredResponses.add(projection.run.responseId);
      // Keep only compact terminal run-center history. Durable transcript
      // bodies are now authoritative, so retaining projected messages can
      // duplicate old rows that predate response identity metadata.
      const summary = [...projection.messages]
        .reverse()
        .find((message) => message.role === 'assistant' && message.content.trim())
        ?.content.trim()
        .slice(0, 160);
      runs.value = {
        ...runs.peek(),
        [sessionId]: {
          ...projection,
          messages: [],
          run: { ...projection.run, summary: summary || projection.run.summary },
        },
      };
    }
  });
  return incoming;
}
