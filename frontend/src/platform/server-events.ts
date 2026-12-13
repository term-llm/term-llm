import type { ServeEvent } from '../api/generated/types';

export const SERVER_EVENT_TYPES = [
  'session.created',
  'session.metadata_changed',
  'session.transcript_changed',
  'session.runtime_changed',
  'session.attention_changed',
  'session.lifecycle_changed',
  'session.deleted',
  'project.created',
  'project.updated',
  'project.deleted',
  'project.membership_changed',
  'run.started',
  'run.finished',
  'interaction.changed',
  'children.changed',
  'files.changed',
  'snapshot.required',
  'extension.db_changed',
  'agents.changed',
] as const;

export type ServerEventType = (typeof SERVER_EVENT_TYPES)[number];
const eventTypes = new Set<string>(SERVER_EVENT_TYPES);

const eventStrings = [
  ['sessionId', 'session_id'],
  ['responseId', 'response_id'],
  ['projectId', 'project_id'],
  ['parentSessionId', 'parent_session_id'],
  ['operationId', 'operation_id'],
  ['reason', 'reason'],
  ['extensionId', 'extension_id'],
  ['extensionRevision', 'extension_revision'],
  ['extensionScope', 'extension_scope'],
] as const satisfies ReadonlyArray<readonly [keyof ServerEvent, keyof ServeEvent]>;

// Validated and camel-cased UI projection of generated ServeEvent wire JSON.
export interface ServerEvent {
  v: 1;
  sequence: number;
  instanceId: string;
  type: ServerEventType;
  occurredAt: number;
  sessionId?: string;
  responseId?: string;
  projectId?: string;
  parentSessionId?: string;
  transcriptRev?: number;
  runEpoch?: number;
  operationId?: string;
  reason?: string;
  extensionId?: string;
  extensionRevision?: string;
  extensionScope?: string;
}

export interface ServerEventReady {
  v: 1;
  instanceId: string;
  latestSequence: number;
  heartbeatMs: number;
  replayLimit: number;
}

export interface ServerEventPollResponse {
  object: 'list';
  instanceId: string;
  data: ServerEvent[];
  latestSequence: number;
  nextAfter: number;
  timedOut: boolean;
}

const object = (value: unknown): Record<string, unknown> | null =>
  value !== null && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
const safeInteger = (value: unknown): value is number =>
  Number.isSafeInteger(value) && Number(value) >= 0;

export function parseServerEvent(value: unknown): ServerEvent | null {
  const source = object(value);
  // Validate untrusted JSON before projecting its snake_case wire fields to UI names.
  const wire = source as unknown as ServeEvent;
  if (
    !source ||
    wire.v !== 1 ||
    !safeInteger(wire.sequence) ||
    typeof wire.instance_id !== 'string' ||
    !wire.instance_id ||
    typeof wire.type !== 'string' ||
    !eventTypes.has(wire.type) ||
    !safeInteger(wire.occurred_at)
  )
    return null;
  if (
    (wire.transcript_rev !== undefined && !safeInteger(wire.transcript_rev)) ||
    (wire.run_epoch !== undefined && !safeInteger(wire.run_epoch))
  )
    return null;
  const fields: Pick<ServerEvent, (typeof eventStrings)[number][0]> = {};
  for (const [field, key] of eventStrings) {
    const text = source[key];
    if (typeof text === 'string' && text) fields[field] = text;
  }
  if (wire.type === 'extension.db_changed' && !fields.extensionId) return null;
  return {
    ...fields,
    v: 1,
    sequence: wire.sequence,
    instanceId: wire.instance_id,
    type: wire.type as ServerEventType,
    occurredAt: wire.occurred_at,
    ...(wire.transcript_rev !== undefined ? { transcriptRev: wire.transcript_rev } : {}),
    ...(wire.run_epoch !== undefined ? { runEpoch: wire.run_epoch } : {}),
  };
}

export function parseServerEventReady(value: unknown): ServerEventReady | null {
  const source = object(value);
  if (
    !source ||
    source.v !== 1 ||
    typeof source.instance_id !== 'string' ||
    !source.instance_id ||
    !safeInteger(source.latest_sequence) ||
    !safeInteger(source.heartbeat_ms) ||
    !safeInteger(source.replay_limit)
  )
    return null;
  return {
    v: 1,
    instanceId: source.instance_id,
    latestSequence: Number(source.latest_sequence),
    heartbeatMs: Number(source.heartbeat_ms),
    replayLimit: Number(source.replay_limit),
  };
}

export function parseServerEventPollResponse(value: unknown): ServerEventPollResponse | null {
  const source = object(value);
  if (
    !source ||
    source.object !== 'list' ||
    typeof source.instance_id !== 'string' ||
    !source.instance_id ||
    !Array.isArray(source.data) ||
    !safeInteger(source.latest_sequence) ||
    !safeInteger(source.next_after)
  )
    return null;
  const data = source.data.map(parseServerEvent);
  if (data.some((event) => event === null)) return null;
  return {
    object: 'list',
    instanceId: source.instance_id,
    data: data as ServerEvent[],
    latestSequence: Number(source.latest_sequence),
    nextAfter: Number(source.next_after),
    timedOut: source.timed_out === true,
  };
}

export function eventFeedCapability(value: unknown): boolean {
  const source = object(value);
  const feed = source ? object(source.event_feed) : null;
  return Boolean(feed && feed.version === 1 && feed.sse === true && feed.long_poll === true);
}
