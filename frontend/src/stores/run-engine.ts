import { authorFrom } from '../domain/authors';
import { admitResponse, assertResponseBudget } from '../api/response-admission';
import {
  normalizeSteering,
  rushActive,
  type RushOperation,
  type SessionStopTarget,
  type UnsentSteering,
} from '../domain/steering';
import { extensionRuntime } from './extension-runtime';
import { batch, computed, effect, signal, untracked, type ReadonlySignal } from '@preact/signals';
import { APIError, definitiveRejection, decodeSSE, responseError } from '../api/client';
import {
  initialProjection,
  reduceResponse,
  ResponseProtocolError,
  type ResponseEvent,
  type ResponseProjection,
} from '../domain/response';
import { type ClientToolOutputItem } from '../domain/client-tools';
import { applyRuntimeToRequest } from '../domain/runtime';
import { errorMessage } from '../domain/text';
import { mergeDurableProjection, sanitizeContextUsage } from '../domain/transcript';
import type { ActiveRun, Attachment, Message, Session } from '../domain/types';
import {
  persistPendingIntent,
  readPendingIntents,
  removeSessionPendingIntents,
  type PendingIntentRegistry,
} from '../platform/storage';
import { updateSessionRoute } from '../platform/routing';
import type { AppStoreServices } from './app-store-services';
import type { ComposerStore } from './composer-store';
import type { SessionStore } from './session-store';
import type { RuntimeStore } from './runtime-store';
import type { InteractionStore } from './interaction-store';
import type { PlanStore } from './plan-store';
import type { ReviewStore } from './review-store';
import { StreamSupervisors, type StreamSupervisor } from './stream-supervisor';
import type { PendingSteering, SendOptions } from './store-types';
import { ClientToolRunner } from './client-tool-runner';
import type { ClientToolBridge } from './webmcp-store';
import { array, recordValue, uuid } from './store-utils';
import type { ContextPolicyRequest } from './extension-context-policies';
import type { TabEventType } from '../platform/tab-sync';

const loadSteeringActions = () => import('./steering-actions');
const stoppableRun = (run?: ActiveRun) =>
  Boolean(run && ['connecting', 'checking', 'streaming', 'cancelling'].includes(run.status));
type StopRequest = {
  phase: 'waiting' | 'requesting' | 'settling' | 'unconfirmed';
  responseId?: string;
  clientMessageId?: string;
  sessionTarget?: SessionStopTarget;
};

// Supervisor backoff guarantees seven consecutive failures represent more than
// thirty seconds without a successfully attached response transport.
const STALE_RESPONSE_RECOVERY_FAILURES = 7;
const RESPONSE_STREAM_CONNECT_TIMEOUT_MS = 15_000;
const UNCONFIRMED_SEND_GRACE_MS = 60_000;
// The server may still be releasing the finished run's turn.
const CONTINUATION_BUSY_RETRY_MS = [300, 800, 1_500];

/** A stale server fence is rejected before the server can admit the POST. */
function staleAdmissionInstance(error: unknown): boolean {
  return (
    error instanceof APIError && error.status === 409 && error.type === 'server_instance_changed'
  );
}

/** The finished run may still hold the session's turn for a moment. */
function sessionBusy(error: unknown): boolean {
  return (
    error instanceof APIError &&
    error.status === 409 &&
    /session is busy|owns this session's turn/i.test(error.message)
  );
}

export interface RunEngineHost {
  loadSession: (id: string, epoch?: number) => Promise<void>;
  refreshSidebar: (authoritative?: boolean) => Promise<void>;
  publishSessionChange: (
    type?: TabEventType,
    sessionId?: string,
    responseId?: string,
    revision?: number,
    operationId?: string,
  ) => void;
  reconcile: (reason: string, authoritative: boolean) => Promise<void>;
  statusGeneration: () => number;
  refreshStatus: (authoritative?: boolean) => Promise<void>;
  refreshSessionMessages: (
    sessionId: string,
    targetRev?: number,
    responseId?: string,
  ) => Promise<void>;
  resumeResponse: (sessionId: string, responseId: string) => Promise<void>;
  streamResponse: (responseId: string, sessionId: string, sequence: number) => Promise<void>;
  applyResponseEvent: (sessionId: string, event: ResponseEvent, owner?: StreamSupervisor) => void;
  draftMCPEnabled: (draftId: string) => string[];
  pendingMCPSelection: (sessionId: string) => Promise<boolean> | undefined;
  contextPolicy: (sessionId: string) => Readonly<ContextPolicyRequest> | undefined;
  rekeyMCP: (oldId: string, newId: string) => void;
  clientTools: ClientToolBridge;
}

/** Owns response creation, transport, recovery, intents, steering, and run projections. */
export class RunEngine {
  readonly admissionInstance = signal('');
  readonly stops = signal<Record<string, StopRequest>>({});
  readonly unsentSteering = signal<Record<string, UnsentSteering[]>>({});
  private readonly backgroundStop = signal<Record<string, boolean>>({});
  private readonly stoppedRushes = new Set<string>();
  private readonly steeringChecks = new Set<string>();
  readonly steeringReceipts = new Map<string, () => void>();
  private readonly removedSteering = new Set<string>();
  private readonly rushes = signal<Record<string, RushOperation | null>>({});
  readonly activeRush = computed(
    () => this.rushes.value[this.sessionStore.activeSessionId.value] || null,
  );
  readonly steeringCapabilities = signal<
    Record<
      string,
      { can_steer?: boolean; can_rush?: boolean; protocol?: number; unavailable_reason?: string }
    >
  >({});
  readonly runs = signal<Record<string, ResponseProjection>>({});
  readonly pendingIntents = signal<PendingIntentRegistry>({});
  readonly steering = signal<PendingSteering[]>([]);
  readonly currentActivityFile = signal('');
  readonly fileChangeRevision = signal(0);
  readonly activeProjection: ReadonlySignal<ResponseProjection | null>;
  readonly visibleMessages: ReadonlySignal<Message[]>;
  readonly responseTransportAttached: ReadonlySignal<boolean>;
  readonly runActive: ReadonlySignal<boolean>;
  readonly streaming: ReadonlySignal<boolean>;
  readonly runLivenessUnknown: ReadonlySignal<boolean>;
  readonly canStop: ReadonlySignal<boolean>;
  readonly canRush: ReadonlySignal<boolean>;
  readonly canSteer: ReadonlySignal<boolean>;
  readonly compacting: ReadonlySignal<boolean>;
  readonly sendBlocked: ReadonlySignal<boolean>;

  private readonly supervisors = new StreamSupervisors();
  private readonly disposeParking: () => void;
  private readonly disposeSendGrace: () => void;
  private readonly activeResponseTransports = signal<
    Record<string, { responseId: string; generation: number }>
  >({});
  private readonly responseRecoveryFailures = signal<
    Record<string, { responseId: string; count: number }>
  >({});
  readonly locallyStoppedResponses = new Set<string>();
  private readonly retiredResponses = new Set<string>();
  private readonly titleRefreshTimers = new Map<string, number[]>();
  private steeringRevision = 0;
  readonly clientTools: ClientToolRunner;

  constructor(
    readonly services: AppStoreServices,
    readonly sessionStore: SessionStore,
    readonly composer: ComposerStore,
    private readonly runtime: RuntimeStore,
    readonly interactionsStore: InteractionStore,
    readonly plans: PlanStore,
    private readonly review: ReviewStore,
    readonly host: RunEngineHost,
  ) {
    this.pendingIntents.value = readPendingIntents(services.storage, services.keys.pendingIntents);
    // A previous process cannot safely replay an ephemeral server claim. Pause
    // durable unknown outcomes on reload; status reads can still confirm them.
    for (const [id, intents] of Object.entries(this.pendingIntents.peek()))
      for (const intent of intents)
        if (intent.state === 'checking') this.trackIntent(id, { ...intent, state: 'unconfirmed' });
    this.steering.value = Object.entries(this.pendingIntents.peek()).flatMap(
      ([sessionId, intents]) =>
        intents
          .filter((intent) => intent.kind === 'steering')
          .map((intent) => ({
            id: intent.clientMessageId,
            sessionId,
            content: intent.content,
            state: 'unconfirmed',
          })),
    );
    this.activeProjection = computed(() => {
      const session = sessionStore.activeSession.value;
      return session ? this.runs.value[session.id] || null : null;
    });
    // Select references before merging: unrelated sessions and status-only events
    // must not rebuild the foreground transcript.
    const emptyMessages: Message[] = [];
    const emptyIntents: PendingIntentRegistry[string] = [];
    const durableMessages = computed(
      () => sessionStore.activeSession.value?.messages || emptyMessages,
    );
    const projectedMessages = computed(
      () => this.activeProjection.value?.messages || emptyMessages,
    );
    const activeIntents = computed(
      () => this.pendingIntents.value[sessionStore.activeSessionId.value] || emptyIntents,
    );
    const unconfirmedSendBlocked = signal(false);
    this.disposeSendGrace = effect(() => {
      // Recompute on return to a suspended page, even if its timer did not run.
      void services.backgrounded.value;
      const now = Date.now();
      const deadline = activeIntents.value.reduce(
        (latest, intent) =>
          intent.state === 'unconfirmed' && intent.kind !== 'steering'
            ? Math.max(latest, Math.min(now, intent.created) + UNCONFIRMED_SEND_GRACE_MS)
            : latest,
        0,
      );
      unconfirmedSendBlocked.value = deadline > now;
      if (deadline <= now) return;
      const timer = window.setTimeout(() => (unconfirmedSendBlocked.value = false), deadline - now);
      return () => window.clearTimeout(timer);
    });
    this.visibleMessages = computed(() => {
      const intents = activeIntents.value;
      const unconfirmed = new Set(
        intents
          .filter((intent) => intent.state === 'unconfirmed' && intent.kind !== 'steering')
          .map((intent) => intent.clientMessageId),
      );
      const messages = mergeDurableProjection(durableMessages.value, projectedMessages.value);
      const clientIDs = new Set<string>();
      for (const [index, message] of messages.entries()) {
        if (message.clientMessageId) clientIDs.add(message.clientMessageId);
        // A retained optimistic row can outlive its local warning state.
        if (
          message.interruptState === 'unconfirmed_send' &&
          !unconfirmed.has(message.clientMessageId || '')
        )
          messages[index] = { ...message, interruptState: undefined };
      }
      const pending = intents
        .filter((intent) => !intent.kind && !clientIDs.has(intent.clientMessageId))
        .map((intent) => ({
          id: intent.id,
          role: 'user' as const,
          author: this.sessionStore.authors.viewer.value,
          content: intent.content,
          created: intent.created,
          clientMessageId: intent.clientMessageId,
          attachments: intent.attachments,
          pending: true,
          ...(intent.state === 'checking' ? { interruptState: 'checking_send' } : {}),
          ...(intent.state === 'unconfirmed' ? { interruptState: 'unconfirmed_send' } : {}),
        }));
      return [...messages, ...pending];
    });
    this.responseTransportAttached = computed(() => {
      const projection = this.activeProjection.value;
      return Boolean(
        projection &&
        stoppableRun(projection.run) &&
        this.hasActiveResponseTransport(projection.run.sessionId, projection.run.responseId),
      );
    });
    this.clientTools = new ClientToolRunner({
      bridge: host.clientTools,
      runs: this.runs,
      prepareContinuation: (sessionId, responseId) =>
        this.prepareToolContinuation(sessionId, responseId),
      continueWith: (sessionId, responseId, outputs) =>
        this.continueWithToolOutputs(sessionId, responseId, outputs),
      abortContinuation: (responseId) => this.abortToolContinuation(responseId),
      sendInline: (responseId, callId, output) =>
        services.endpoints.inlineClientToolResult(responseId, callId, output),
      toast: (message) => services.toast(message, 'error'),
    });
    // The finished response's client tools are still running in this page.
    const runningClientTools = this.clientTools.runningIn(
      () => sessionStore.activeSession.value?.id || '',
    );
    this.runActive = computed(() => {
      const projection = this.activeProjection.value;
      const session = this.sessionStore.activeSession.value;
      if (runningClientTools.value) return true;
      if (!projection) return Boolean(session?.activeRun);
      // The projection owns the local response lifecycle. Losing a transport or
      // receiving a contradictory status sample starts recovery; neither is a
      // terminal transition. Only a terminal response event/snapshot may make
      // this projection stop presenting as running.
      return stoppableRun(projection.run);
    });
    // Compatibility alias for consumers that mean "a response is running", not
    // "this tab currently owns an event-stream body".
    this.streaming = computed(
      () => this.runActive.value && this.services.networkState.value !== 'offline',
    );
    this.canStop = computed(() => {
      const session = sessionStore.activeSession.value;
      if (!session) return false;
      const online = this.services.networkState.value !== 'offline';
      const stop = this.stops.value[session.id];
      if (stop) return online && stop.phase === 'unconfirmed';
      if (runningClientTools.value) return true;
      if (!online) return false;
      const rush = this.activeRush.value;
      return Boolean(
        this.stoppableRush(
          session.id,
          this.activeProjection.value?.run.responseId || session.activeResponseId,
          rush,
        ) ||
        stoppableRun(this.activeProjection.value?.run) ||
        (session.activeRun && session.activeResponseId) ||
        this.backgroundStop.value[session.id],
      );
    });
    this.canRush = computed(() => {
      const run = this.activeProjection.value?.run;
      return Boolean(
        run &&
        !this.stops.value[run.sessionId] &&
        !this.stoppableRush(run.sessionId, run.responseId, this.activeRush.value) &&
        this.steeringCapabilities.value[run.sessionId]?.can_rush &&
        this.steering.value.some(
          (entry) => entry.sessionId === run.sessionId && entry.state === 'pending',
        ),
      );
    });
    this.compacting = computed(() =>
      sessionStore.activity.busy(sessionStore.activeSessionId.value),
    );
    // Steering is queued input, not an operation on the current provider phase.
    // Capability snapshots (including those captured during a handoff) must not
    // leave the composer disabled after the response has moved on. The server
    // still checks response ownership when admitting the queued message.
    this.canSteer = computed(() => {
      const projection = this.activeProjection.value;
      const responseId =
        projection?.run.responseId || sessionStore.activeSession.value?.activeResponseId;
      return Boolean(
        !this.stops.value[sessionStore.activeSessionId.value] &&
        this.runActive.value &&
        responseId &&
        !responseId.startsWith('pending_'),
      );
    });
    this.runLivenessUnknown = computed(() => {
      const projection = this.activeProjection.value;
      const failures = projection
        ? this.responseRecoveryFailures.value[projection.run.sessionId]
        : undefined;
      return Boolean(
        this.services.networkState.value !== 'offline' &&
        projection &&
        !projection.run.responseId.startsWith('pending_') &&
        ['connecting', 'streaming'].includes(projection.run.status) &&
        !this.responseTransportAttached.value &&
        failures?.responseId === projection.run.responseId &&
        failures.count >= STALE_RESPONSE_RECOVERY_FAILURES,
      );
    });
    this.sendBlocked = computed(() => {
      const projection = this.activeProjection.value;
      const sessionId = sessionStore.activeSessionId.value;
      const projectedRunPending = stoppableRun(projection?.run) && !this.canSteer.value;
      return (
        (this.compacting.value && !this.canSteer.value) ||
        composer.sendPending.value ||
        Boolean(this.stops.value[sessionId]) ||
        runningClientTools.value ||
        projectedRunPending ||
        Boolean(sessionStore.activeSession.value?.activeRun && !this.canSteer.value) ||
        unconfirmedSendBlocked.value ||
        activeIntents.value.some((intent) => intent.state === 'checking') ||
        this.steering.value.some(
          (entry) =>
            entry.sessionId === sessionId &&
            ['sending', 'unconfirmed', 'removing'].includes(entry.state),
        )
      );
    });
    // Leaving a conversation or hiding the tab releases response transports;
    // returning resumes them from the projected cursor.
    let wasBackgrounded = services.backgrounded.peek();
    this.disposeParking = effect(() => {
      void sessionStore.activeSessionId.value;
      const backgrounded = services.backgrounded.value;
      untracked(() => {
        this.parkBackgroundResponses();
        if (wasBackgrounded && !backgrounded) this.attachForeground();
        wasBackgrounded = backgrounded;
      });
    });
  }

  /**
   * Browsers share six HTTP/1.1 connections per origin across every window.
   * Following every running conversation therefore starves ordinary requests
   * once two windows run two conversations. A visible window streams only the
   * conversation it shows and a hidden one streams nothing, except responses
   * whose page tools this tab must run; the server event feed tracks the rest
   * until selection or visibility resumes them.
   */
  private followsResponse(sessionId: string, responseId: string): boolean {
    if (this.clientTools.offers(responseId)) return true;
    return (
      !this.services.backgrounded.peek() && sessionId === this.sessionStore.activeSessionId.peek()
    );
  }

  /** A run can start or finish while the tab is hidden; reattach to whatever is current. */
  private attachForeground(): void {
    const session = this.sessionStore.activeSession.peek();
    if (!session) return;
    const run = this.runs.peek()[session.id]?.run;
    // Admission owns its stream; replacing its supervisor would abort the POST.
    if (run?.responseId.startsWith('pending_') && run.status !== 'unconfirmed') return;
    const projected = run && ['connecting', 'streaming'].includes(run.status) ? run.responseId : '';
    const responseId = projected || session.activeResponseId || '';
    if (responseId) void this.attachResponse(session.id, responseId);
  }

  private parkBackgroundResponses(): void {
    for (const owner of this.supervisors.list()) {
      // Admission owns intent delivery and must settle before its stream parks.
      if (owner.responseId.startsWith('pending_')) continue;
      if (!this.followsResponse(owner.sessionId, owner.responseId)) this.parkResponse(owner);
    }
  }

  /** Releases the transport but keeps the projection and its replay cursor. */
  private parkResponse(owner: StreamSupervisor): void {
    this.supervisors.cancel(owner.sessionId, owner.responseId);
    this.clearResponseTransport(owner.sessionId, owner.responseId);
  }

  private clearResponseRecoveryFailures(sessionId: string, responseId: string): void {
    const current = this.responseRecoveryFailures.peek()[sessionId];
    if (!current || current.responseId !== responseId) return;
    const next = { ...this.responseRecoveryFailures.peek() };
    delete next[sessionId];
    this.responseRecoveryFailures.value = next;
  }

  private markResponseRecoveryFailure(sessionId: string, responseId: string): void {
    if (!sessionId || !responseId || responseId.startsWith('pending_')) return;
    const current = this.responseRecoveryFailures.peek()[sessionId];
    this.responseRecoveryFailures.value = {
      ...this.responseRecoveryFailures.peek(),
      [sessionId]: {
        responseId,
        count: current?.responseId === responseId ? current.count + 1 : 1,
      },
    };
  }

  markResponseTransportActive(sessionId: string, responseId: string, generation = 0): void {
    this.clearResponseRecoveryFailures(sessionId, responseId);
    const current = this.activeResponseTransports.peek()[sessionId];
    if (
      !sessionId ||
      !responseId ||
      (current?.responseId === responseId && current.generation === generation)
    )
      return;
    this.activeResponseTransports.value = {
      ...this.activeResponseTransports.peek(),
      [sessionId]: { responseId, generation },
    };
  }

  clearResponseTransport(sessionId: string, responseId = '', generation?: number): void {
    const current = this.activeResponseTransports.peek()[sessionId];
    if (
      !current ||
      (responseId && current.responseId !== responseId) ||
      (generation !== undefined && current.generation !== generation)
    )
      return;
    const next = { ...this.activeResponseTransports.peek() };
    delete next[sessionId];
    this.activeResponseTransports.value = next;
  }

  /** Reactive lookup: sidebar computeds rely on transport-only invalidation. */
  hasActiveResponseTransport(sessionId: string, responseId: string): boolean {
    return Boolean(
      responseId && this.activeResponseTransports.value[sessionId]?.responseId === responseId,
    );
  }

  stoppedResponseCount(): number {
    return this.locallyStoppedResponses.size;
  }

  isLocallyStopped(responseId: string): boolean {
    return this.locallyStoppedResponses.has(responseId);
  }

  clearLocallyStopped(responseId: string): void {
    this.locallyStoppedResponses.delete(responseId);
  }

  get steeringStateRevision(): number {
    return this.steeringRevision;
  }

  currentSupervisor(sessionId: string): StreamSupervisor | undefined {
    return this.supervisors.current(sessionId);
  }

  recoverActiveSupervisors(): void {
    const active = this.sessionStore.sessions.value.filter(
      (session) =>
        this.runs.value[session.id] &&
        ['connecting', 'streaming'].includes(this.runs.value[session.id].run.status),
    );
    for (const session of active) {
      const run = this.runs.value[session.id].run;
      if (
        run.responseId &&
        !run.responseId.startsWith('pending_') &&
        this.followsResponse(session.id, run.responseId)
      ) {
        const owner = this.supervisors.current(session.id);
        if (
          owner?.responseId === run.responseId &&
          this.hasActiveResponseTransport(session.id, run.responseId)
        )
          continue;
        if (!owner || owner.responseId !== run.responseId) {
          const adopted = this.supervisors.begin(session.id, run.responseId, run.lastSequence);
          void this.recoverSupervisor(adopted);
        } else void this.recoverSupervisor(owner);
      }
    }
  }

  setSteering(entries: PendingSteering[]): void {
    this.steeringRevision += 1;
    this.steering.value = entries;
  }

  reconcilePendingSteering(
    sessionId: string,
    state: Record<string, unknown>,
    expectedRevision?: number,
  ): void {
    if (expectedRevision !== undefined && expectedRevision !== this.steeringRevision) return;
    state = normalizeSteering(state);
    const rush = recordValue(state.active_rush) as unknown as RushOperation | null;
    this.reconcileRush(
      sessionId,
      rush,
      state.stopping === true ? undefined : state.active_response_id,
    );
    this.reconcileStop(sessionId, state);
    if (typeof state.can_stop_background === 'boolean')
      this.backgroundStop.value = {
        ...this.backgroundStop.peek(),
        [sessionId]: state.can_stop_background,
      };
    if (Array.isArray(state.unsent_steering)) {
      const unsent = (state.unsent_steering as UnsentSteering[]).filter(
        (entry) =>
          entry?.status === 'unsent' &&
          typeof entry.id === 'string' &&
          typeof entry.text === 'string',
      );
      this.unsentSteering.value = { ...this.unsentSteering.peek(), [sessionId]: unsent };
      const ids = new Set(unsent.map(({ id }) => id));
      for (const id of ids) this.acceptSteering(sessionId, id);
      const queue = this.steering.peek();
      if (queue.some((entry) => entry.sessionId === sessionId && ids.has(entry.id)))
        this.setSteering(
          queue.filter((entry) => entry.sessionId !== sessionId || !ids.has(entry.id)),
        );
    }
    const capability = recordValue(state.steering);
    if (capability)
      this.steeringCapabilities.value = {
        ...this.steeringCapabilities.peek(),
        [sessionId]: capability,
      };
    const projection = this.runs.peek()[sessionId];
    const epoch = Number(state.run_epoch);
    if (
      projection &&
      projection.run.responseId === state.active_response_id &&
      Number.isSafeInteger(epoch) &&
      epoch > projection.run.epoch
    )
      this.runs.value = {
        ...this.runs.peek(),
        [sessionId]: { ...projection, run: { ...projection.run, epoch } },
      };
    if (!Object.hasOwn(state, 'pending_steering')) return;
    const rawEntries = array(state.pending_steering);
    const accounted = new Set(
      [
        ...(this.sessionStore.sessions.peek().find((session) => session.id === sessionId)
          ?.messages || []),
        ...(this.runs.peek()[sessionId]?.messages || []),
      ]
        .map((message) => message.clientMessageId)
        .filter((id): id is string => Boolean(id)),
    );
    const remote = rawEntries
      .map(recordValue)
      .filter((entry): entry is Record<string, unknown> => Boolean(entry))
      .map((entry) => ({
        id: String(entry.id || entry.client_message_id || '').trim(),
        sessionId,
        content: String(entry.text || entry.attachment_summary || '').trim(),
        author: authorFrom(entry.author),
        state: 'pending' as const,
      }))
      .filter(
        (entry) => entry.id && !accounted.has(entry.id) && !this.removedSteering.has(entry.id),
      );
    for (const id of accounted) this.acceptSteering(sessionId, id);
    const remoteIDs = new Set(remote.map((entry) => entry.id));
    // Absence alone proves nothing while a delayed POST can still arrive.
    // Once the source is gone, remove the local guard but keep the draft.
    if (!state.stopping && !rushActive(rush)) {
      for (const intent of this.pendingIntents.peek()[sessionId] || []) {
        const fence = intent.steering;
        if (
          fence?.responseId &&
          intent.state !== 'checking' &&
          !remoteIDs.has(intent.clientMessageId) &&
          (state.active_run === false ||
            (state.active_response_id && state.active_response_id !== fence.responseId) ||
            epoch > fence.epoch)
        ) {
          this.retireSteering(sessionId, intent.clientMessageId);
          accounted.add(intent.clientMessageId);
        }
      }
    }
    this.setSteering([
      ...remote.map((entry) => this.observeQueuedSteering(entry)),
      ...this.steering
        .peek()
        .filter(
          (entry) =>
            entry.sessionId !== sessionId ||
            (entry.state !== 'pending' && !remoteIDs.has(entry.id) && !accounted.has(entry.id)),
        ),
    ]);
  }

  steeringIntent(sessionId: string, id: string) {
    return this.pendingIntents
      .peek()
      [sessionId]?.find((intent) => intent.kind === 'steering' && intent.clientMessageId === id);
  }

  acceptSteering(sessionId: string, id: string): void {
    const intent = this.steeringIntent(sessionId, id);
    if (!intent?.steering) return;
    const { draftText, draftRevision } = intent.steering;
    if (draftText !== undefined)
      this.composer.clearSubmitted(
        sessionId,
        draftText,
        intent.attachments || [],
        sessionId,
        draftRevision,
        true,
      );
    this.steeringReceipts.get(id)?.();
    this.retireSteering(sessionId, id);
  }

  private observeQueuedSteering(entry: PendingSteering): PendingSteering {
    const existing = this.steering.peek().find((candidate) => candidate.id === entry.id);
    const intent = this.steeringIntent(entry.sessionId, entry.id);
    if (intent?.state === 'removing') {
      void loadSteeringActions().then(({ removeSteering }) => removeSteering(this, entry, intent));
      return { ...entry, state: 'removing' };
    }
    this.acceptSteering(entry.sessionId, entry.id);
    return {
      ...entry,
      content: entry.content || existing?.content || '',
      author: entry.author || existing?.author,
    };
  }

  async readSteeringState(sessionId: string): Promise<void> {
    if (this.disposed) return;
    const revision = this.steeringRevision;
    const state = await this.services.endpoints.sessionState(sessionId).catch(() => null);
    if (this.disposed) return;
    if (state) this.reconcilePendingSteering(sessionId, state, revision);
    else if (revision === this.steeringRevision) {
      const stop = this.stops.peek()[sessionId];
      if (stop?.phase === 'settling') this.setStop(sessionId, { ...stop, phase: 'unconfirmed' });
    }
  }

  private watchSteeringState(sessionId: string): void {
    if (this.steeringChecks.has(sessionId)) return;
    this.steeringChecks.add(sessionId);
    this.services.schedule(async () => {
      const shouldWatch = () => {
        const op = this.rushes.peek()[sessionId];
        return (
          this.stops.peek()[sessionId]?.phase === 'settling' ||
          (this.sessionStore.activeSessionId.peek() === sessionId &&
            op?.session_id === sessionId &&
            rushActive(op || null) &&
            !this.stoppedRushes.has(op.rush_id))
        );
      };
      if (shouldWatch()) await this.readSteeringState(sessionId);
      this.steeringChecks.delete(sessionId);
      if (shouldWatch()) this.watchSteeringState(sessionId);
    }, 700);
  }

  async send(options: SendOptions = {}): Promise<void> {
    const promptContent = this.composer.prompt.value.trim();
    const composerDraftId = this.composer.storageId();
    const composerDraftRev = this.composer.draftRevision();
    const inputText = options.inputText ?? promptContent;
    const content = options.displayContent ?? inputText;
    const attachments = options.contentParts ? [] : [...this.composer.attachments.value];
    if (
      (!inputText && !attachments.length && !options.contentParts?.length) ||
      this.streaming.value ||
      this.sendBlocked.peek() ||
      (options.recoveredSteeringId &&
        this.pendingIntents
          .peek()
          [composerDraftId]?.some(
            (intent) => intent.clientMessageId === options.recoveredSteeringId,
          ))
    )
      return;
    if (!this.composer.attachmentsReady(attachments)) return;
    // This reservation must happen before the first await. The run projection
    // cannot serve as the entry lock because attachment materialization yields.
    this.composer.sendPending.value = true;
    const clientMessageId = options.recoveredSteeringId || uuid();
    const requestId = uuid();
    const admissionInstance = this.admissionInstance.peek();

    let session = this.sessionStore.activeSession.value;
    const newSession = !session;
    const mcpOwnerId = session?.id || this.composer.runtimeDraftId();
    const pendingMCP = this.host.pendingMCPSelection(mcpOwnerId);
    const optimistic: Message = {
      id: `pending_${clientMessageId}`,
      role: 'user',
      author: this.sessionStore.authors.viewer.value,
      content,
      created: Date.now(),
      clientMessageId,
      // Keep the original bytes, not the composer's revocable preview URL.
      attachments: attachments.map(({ previewURL: _previewURL, ...attachment }) => attachment),
      diffComments: options.diffComments,
    };
    if (!session) {
      const project = this.sessionStore.activeProjectId.value;
      session = {
        id: mcpOwnerId,
        name: '',
        title: content.slice(0, 72) || 'New chat',
        createdBy: this.sessionStore.authors.viewer.value,
        mode: 'chat',
        origin: 'web',
        archived: false,
        pinned: false,
        created: Date.now(),
        lastMessageAt: Date.now(),
        projectId: project,
        projectName: this.sessionStore.projects.value.find((entry) => entry.id === project)?.name,
        worktreeDir: this.composer.selectedDraftWorktree.value || undefined,
        mcpEnabled: this.host.draftMCPEnabled(mcpOwnerId),
        // Resolve the automatic project/no-project default once for this draft;
        // the optimistic session carries it into the first response request.
        agent: this.runtime.effectiveAgent.value,
        messages: [],
      };
    }
    const sessionId = session.id;
    let attachmentParts: Record<string, unknown>[];
    try {
      attachmentParts = await this.composer.attachmentInputs(attachments);
      // Draft MCP is promoted server-side when the response is admitted. Finish
      // any selection edit that already started before that admission, without
      // importing MCP for untouched drafts or ordinary sends.
      const latestMCP = this.host.pendingMCPSelection(mcpOwnerId);
      if (pendingMCP || latestMCP) {
        const committed = await Promise.all([pendingMCP, latestMCP]);
        if (committed.includes(false))
          throw new Error('MCP settings were not applied. Message not sent.');
        const currentOwnerId =
          this.sessionStore.activeSession.peek()?.id || this.composer.runtimeDraftId();
        if (this.disposed || currentOwnerId !== mcpOwnerId)
          throw new Error(
            'The conversation changed while applying MCP settings. Message not sent.',
          );
        if (newSession) session = { ...session, mcpEnabled: this.host.draftMCPEnabled(mcpOwnerId) };
      }
    } catch (error) {
      this.composer.sendPending.value = false;
      this.services.toast(error, 'error');
      return;
    }
    if (
      !this.trackIntent(
        sessionId,
        {
          id: optimistic.id,
          clientMessageId,
          content,
          created: optimistic.created,
          state: 'checking',
          attachments: optimistic.attachments,
        },
        true,
      )
    ) {
      // No mutation has been dispatched. Keep the exact composer and its
      // original draft owner intact when durable recovery cannot be recorded.
      this.composer.sendPending.value = false;
      return;
    }
    if (newSession) {
      this.sessionStore.prepend(session);
      this.sessionStore.activate(session);
      // Ownership transferred only after the pending intent is durable.
      this.composer.selectedDraftWorktree.value = '';
    }
    this.sessionStore.update(sessionId, (entry) => ({
      ...entry,
      messages: [...entry.messages, optimistic],
      lastMessageAt: Date.now(),
    }));
    if (!options.preserveComposer)
      this.composer.clearSubmitted(
        sessionId,
        promptContent,
        attachments,
        composerDraftId,
        composerDraftRev,
      );
    const streamOwner = this.beginAdmission(session, requestId, clientMessageId, optimistic);
    this.composer.sendPending.value = false;
    const parts = options.contentParts?.length ? options.contentParts : attachmentParts;
    const inputContent: unknown = parts.length
      ? [...parts, ...(inputText ? [{ type: 'input_text', text: inputText }] : [])]
      : inputText;
    // Capture once for this human intent; unknown-outcome retries must not
    // acquire a newly enrolled device/window as their destination.
    const notificationOrigin =
      this.services.config.notificationVersion === 2
        ? this.services.notificationController.originHeaders()
        : undefined;
    const requestBody: Record<string, unknown> = {
      ...this.responseRequestBody(session),
      client_message_id: clientMessageId,
      recover_unsent: options.recoveredSteeringId ? true : undefined,
      input: [
        {
          type: 'message',
          role: 'user',
          client_message_id: clientMessageId,
          content: inputContent,
        },
      ],
    };
    // Only a human submission can opt in. Shared request defaults are also used
    // for steering, so never put this on the session or in responseRequestBody.
    if (options.persistent) {
      requestBody.persistent = true;
      delete requestBody.reasoning;
      delete requestBody.reasoning_effort;
    }
    // The registry belongs to the live extension host, not request defaults.
    // Capture its immutable value once before admission (and any POST retry).
    if (
      options.fromComposer &&
      !options.recoveredSteeringId &&
      !requestBody.model_swap &&
      !newSession &&
      session.lastResponseId &&
      session.origin === 'web' &&
      session.mode === 'chat' &&
      !session.archived &&
      !session.delegated &&
      !session.parentSessionId &&
      !session.branchParentSessionId &&
      this.sessionStore.activeSessionId.peek() === sessionId &&
      this.sessionStore.activeSession.peek()?.lastResponseId === session.lastResponseId
    ) {
      const policy = this.host.contextPolicy(sessionId);
      if (policy) requestBody.context_policy = policy;
    }
    this.clientTools.userTurn(sessionId);

    await this.submitResponse(
      streamOwner,
      requestBody,
      requestId,
      clientMessageId,
      admissionInstance,
      {
        attachments,
        options,
        notificationOrigin,
        restoreDraft: () => {
          if (
            !options.preserveComposer &&
            this.sessionStore.activeSessionId.peek() === sessionId &&
            !this.composer.prompt.peek()
          ) {
            this.composer.prompt.value = promptContent;
            this.composer.attachments.value = attachments;
            this.composer.persist();
          }
        },
      },
    );
  }

  private beginAdmission(
    session: Session,
    requestId: string,
    clientMessageId: string,
    optimistic?: Message,
    continuationOf?: string,
  ) {
    const sessionId = session.id;
    const run: ActiveRun = {
      responseId: `pending_${uuid()}`,
      sessionId,
      epoch: 1,
      status: 'connecting',
      lastSequence: 0,
      startedRev: session.transcriptRev || 0,
      startedAt: Date.now(),
      reconnects: 0,
      requestId,
      clientMessageId,
      continuationOf,
    };
    // Keep the initiating row in the live projection as well as the session.
    // A selected-session hydration can briefly return pre-commit transcript
    // bodies; the projection owns this row until the durable handoff catches up.
    this.runs.value = {
      ...this.runs.value,
      [sessionId]: { ...initialProjection(run), messages: optimistic ? [optimistic] : [] },
    };
    // Ownership changes before any previous controller is touched. The POST
    // stream and every later subscription share this same generation.
    return this.supervisors.begin(sessionId, run.responseId);
  }

  // Human input and client-tool results must have the same Stop boundary. A
  // retry never changes the request id, handoff cursor or notification origin.
  private async submitResponse(
    streamOwner: StreamSupervisor,
    requestBody: Record<string, unknown>,
    requestId: string,
    clientMessageId: string,
    admissionInstance: string,
    input: {
      options?: SendOptions;
      attachments?: Attachment[];
      notificationOrigin?: Promise<Record<string, string>>;
      restoreDraft?: () => void;
      continuationOf?: string;
    },
  ): Promise<void> {
    const { sessionId } = streamOwner;
    const { options, continuationOf } = input;
    const deadline = Date.now() + 100_000;
    let unknownAttempts = 0;
    let busyRetries = 0;
    let refreshed = false;
    const submit = async (): Promise<void> => {
      if (this.admissionStop(streamOwner))
        return this.pauseStoppedAdmission(streamOwner, clientMessageId);
      if (Date.now() >= deadline) return this.pauseUnconfirmed(streamOwner, clientMessageId);
      try {
        const response = await this.createResponse(
          requestBody,
          sessionId,
          requestId,
          streamOwner.abort.signal,
          input.notificationOrigin,
          Math.min(30_000, deadline - Date.now()),
          admissionInstance,
        );
        await this.acceptCreatedResponse({
          response,
          streamOwner,
          sessionId,
          clientMessageId,
          requestId,
          attachments: input.attachments,
          options,
          offersClientTools: 'tools' in requestBody,
        });
      } catch (sendError) {
        let error = sendError;
        if (!this.supervisors.owns(streamOwner)) return;
        // After admission only the stream needs recovery. Before it, any earlier
        // ambiguous POST rules out inferring rejection from the latest attempt.
        if (!streamOwner.responseId.startsWith('pending_'))
          return this.scheduleSupervisorRetry(streamOwner, error);
        const rejected = definitiveRejection(error);
        const stopped = this.admissionStop(streamOwner);
        if (stopped && (!rejected || unknownAttempts))
          return this.pauseStoppedAdmission(streamOwner, clientMessageId);
        if (rejected && unknownAttempts) return this.pauseUnconfirmed(streamOwner, clientMessageId);
        if (!stopped && !options?.recoveredSteeringId && staleAdmissionInstance(error)) {
          if (!refreshed && (!continuationOf || admissionInstance)) {
            refreshed = true;
            const instance = await this.refreshRejectedAdmissionInstance(admissionInstance);
            if (!this.supervisors.owns(streamOwner)) return;
            if (instance) {
              admissionInstance = instance;
              return submit();
            }
          }
          if (!continuationOf)
            error = new APIError(
              'The server restarted before your message was sent. Your draft is still available; please try sending again.',
              409,
              '',
              'server_instance_changed',
            );
        }
        const busy = continuationOf && !stopped && sessionBusy(error);
        const wait = busy ? CONTINUATION_BUSY_RETRY_MS[busyRetries++] : undefined;
        if (rejected && wait === undefined) {
          if (stopped) this.setStop(sessionId);
          options?.onTransportFailed?.(error);
          if (continuationOf) this.retireIntent(sessionId, clientMessageId);
          else this.rollbackOptimisticIntent(sessionId, clientMessageId);
          this.failRun(sessionId, error);
          input.restoreDraft?.();
          this.supervisors.retire(streamOwner);
          if (continuationOf && !stopped)
            await this.abortToolContinuation(continuationOf).catch((e) => {
              if (!this.disposed)
                this.services.toast(`Could not confirm stop: ${errorMessage(e)}`, 'error');
            });
          return;
        }
        if (
          !busy &&
          (options?.recoveredSteeringId ||
            !admissionInstance ||
            ++unknownAttempts >= 3 ||
            Date.now() >= deadline)
        )
          return this.pauseUnconfirmed(streamOwner, clientMessageId);
        if (!continuationOf) {
          this.markIntentChecking(sessionId, clientMessageId);
          const projection = this.runs.peek()[sessionId];
          if (projection)
            this.runs.value = {
              ...this.runs.peek(),
              [sessionId]: {
                ...projection,
                phase: 'Checking whether this was sent…',
                run: { ...projection.run, status: 'checking', error: undefined },
              },
            };
        }
        this.supervisors.scheduleRetry(
          streamOwner,
          () => {
            if (this.supervisors.replaceAbort(streamOwner)) void submit();
          },
          wait ?? (unknownAttempts === 1 ? 1_000 : 3_000),
        );
      }
    };
    await submit();
  }

  /**
   * Fields every response request in `session` carries: continuation or
   * workspace, agent, runtime selection, and the page's client tools.
   */
  private responseRequestBody(session: Session): Record<string, unknown> {
    const requestBody: Record<string, unknown> = { stream: true, include_server_tools: true };
    // Existing conversations keep the agent they were created with, including
    // none: changing the browser preference must never mutate them. A new draft
    // carries its resolved automatic/specific choice on the optimistic session.
    const effectiveAgent = session.agent || '';
    if (effectiveAgent === 'extension-builder')
      requestBody.ui_context = {
        asset_version: this.services.config.version,
        generation: extensionRuntime.generation.peek(),
        loaded: extensionRuntime.loaded.peek(),
        safe_mode: extensionRuntime.safeMode.peek(),
        width: innerWidth,
        height: innerHeight,
      };
    if (session.lastResponseId) requestBody.previous_response_id = session.lastResponseId;
    else if (this.sessionStore.projectsEnabled.value) {
      if (session.projectId) requestBody.project_id = session.projectId;
      else requestBody.no_project = true;
    } else requestBody.use_default_workspace = true;
    if (!session.lastResponseId && session.worktreeDir)
      requestBody.worktree_dir = session.worktreeDir;
    if (!session.lastResponseId) requestBody.agent = effectiveAgent;
    const targetProvider = this.runtime.selectedProvider.value || session.activeProvider || '';
    const selectedProvider = this.runtime.providerFor(targetProvider);
    applyRuntimeToRequest(
      requestBody,
      {
        provider: session.activeProvider,
        model: session.activeModel,
        effort: session.activeEffort,
        reasoningMode: session.activeReasoningMode,
      },
      {
        provider: this.runtime.selectedProvider.value,
        model: this.runtime.selectedModel.value,
        effort: this.runtime.selectedEffort.value,
        reasoningMode: this.runtime.selectedReasoningMode.value,
        speedTier: this.runtime.preferredSpeedTier.value,
      },
      (id) => this.runtime.modelFor(selectedProvider?.id || targetProvider, id),
      selectedProvider,
    );
    const clientTools = this.host.clientTools.definitions(session.id);
    if (clientTools.length) requestBody.tools = clientTools;
    return requestBody;
  }

  private createResponse(
    requestBody: Record<string, unknown>,
    sessionId: string,
    requestId: string,
    signal: AbortSignal,
    capturedOrigin?: Promise<Record<string, string>>,
    timeoutMs = 30_000,
    admissionInstance = '',
  ): Promise<Response> {
    assertResponseBudget(requestBody, this.services.config.hub);
    return admitResponse(
      (admissionSignal) =>
        admissionInstance
          ? this.services.endpoints.createResponse(
              requestBody,
              sessionId,
              requestId,
              admissionSignal,
              capturedOrigin,
              { serverInstance: admissionInstance },
            )
          : capturedOrigin
            ? this.services.endpoints.createResponse(
                requestBody,
                sessionId,
                requestId,
                admissionSignal,
                capturedOrigin,
              )
            : this.services.endpoints.createResponse(
                requestBody,
                sessionId,
                requestId,
                admissionSignal,
              ),
      signal,
      timeoutMs,
    );
  }

  private async refreshRejectedAdmissionInstance(previous: string): Promise<string> {
    try {
      const capabilities = await this.services.endpoints.capabilities();
      const admission = recordValue(capabilities.response_admission);
      const instance = admission?.version === 1 ? admission.instance_id : undefined;
      // Do not silently remove the process fence on downgrade or a stale read.
      if (typeof instance === 'string' && instance && instance !== previous) {
        this.admissionInstance.value = instance;
        return instance;
      }
    } catch {
      // The POST was definitively rejected, even if refreshing capabilities
      // fails. Let the caller handle the rejection, not mark delivery unknown.
    }
    return '';
  }

  private async acceptCreatedResponse(input: {
    response: Response;
    streamOwner: StreamSupervisor;
    sessionId: string;
    clientMessageId: string;
    requestId: string;
    attachments?: Attachment[];
    options?: SendOptions;
    offersClientTools: boolean;
  }): Promise<void> {
    const {
      response,
      streamOwner,
      sessionId,
      clientMessageId,
      requestId,
      attachments = [],
      options = {},
      offersClientTools,
    } = input;
    if (!response.ok || !response.body) {
      const body = await response.text();
      const error = responseError(
        body,
        response.status,
        `Response request returned ${response.status}`,
      );
      if (response.status === 409 && error.type === 'client_message_already_committed') {
        if (!this.supervisors.owns(streamOwner)) return;
        const runs = { ...this.runs.peek() };
        if (runs[sessionId]?.run.responseId === streamOwner.responseId) {
          delete runs[sessionId];
          this.runs.value = runs;
        }
        if (this.admissionStop(streamOwner))
          this.pauseStoppedAdmission(streamOwner, clientMessageId);
        this.retireIntent(sessionId, clientMessageId);
        this.supervisors.retire(streamOwner);
        await this.host.loadSession(sessionId);
        return;
      }
      throw error;
    }
    const stop = this.admissionStop(streamOwner);
    const durableSessionId = response.headers.get('x-session-id') || sessionId;
    const rawSessionNumber = Number(response.headers.get('x-session-number'));
    const sessionNumber =
      Number.isSafeInteger(rawSessionNumber) && rawSessionNumber > 0 ? rawSessionNumber : undefined;
    const responseId = response.headers.get('x-response-id') || '';
    if (!responseId) throw new Error('Server did not return a response id.');
    options.onTransportStarted?.();
    this.composer.releaseResources(attachments);
    if (!this.supervisors.owns(streamOwner)) return;
    if (!this.supervisors.adoptResponse(streamOwner, responseId)) return;
    if (offersClientTools && !stop) this.clientTools.recordOffer(responseId);
    let ownerID = sessionId;
    if (durableSessionId !== sessionId) {
      if (!this.supervisors.rekey(streamOwner, durableSessionId)) return;
      this.rekeySession(sessionId, durableSessionId, undefined, sessionNumber);
      ownerID = durableSessionId;
    } else if (sessionNumber) {
      this.sessionStore.patch(sessionId, { number: sessionNumber });
    }
    const acceptMessage = (message: Message): Message =>
      message.clientMessageId === clientMessageId
        ? { ...message, pending: false, interruptState: undefined }
        : message;
    this.sessionStore.update(ownerID, (entry) => ({
      ...entry,
      activeResponseId: responseId,
      activeRun: true,
      messages: entry.messages.map(acceptMessage),
    }));
    this.retireIntent(ownerID, clientMessageId);
    this.host.publishSessionChange('run-changed', ownerID, responseId, undefined, clientMessageId);
    const projection = this.runs.value[ownerID] || this.runs.value[sessionId];
    this.runs.value = {
      ...this.runs.value,
      [ownerID]: {
        ...projection,
        messages: projection.messages.map(acceptMessage),
        phase: undefined,
        run: {
          ...projection.run,
          responseId,
          sessionId: ownerID,
          status: 'streaming',
          requestId,
        },
      },
    };
    if (stop) {
      if (ownerID !== sessionId) this.setStop(sessionId);
      await this.dispatchStop(ownerID, { phase: 'requesting', responseId });
      return;
    }
    if (!this.followsResponse(ownerID, responseId)) {
      // The user left before admission finished; the run continues server-side.
      this.parkResponse(streamOwner);
      return;
    }
    const transportGeneration = streamOwner.transportGeneration;
    this.markResponseTransportActive(ownerID, responseId, transportGeneration);
    await this.consumeResponseBody(response.body, streamOwner, transportGeneration);
    if (!this.supervisors.ownsTransport(streamOwner, transportGeneration)) return;
    const current = this.runs.value[ownerID];
    if (current && ['connecting', 'streaming'].includes(current.run.status))
      await this.recoverSupervisor(streamOwner);
  }

  private markIntentChecking(
    sessionId: string,
    clientMessageId: string,
    state: 'checking' | 'unconfirmed' = 'checking',
  ): void {
    const markChecking = (message: Message): Message =>
      message.clientMessageId === clientMessageId
        ? {
            ...message,
            interruptState: state === 'checking' ? 'checking_send' : 'unconfirmed_send',
            pending: true,
          }
        : message;
    batch(() => {
      this.sessionStore.update(sessionId, (session) => ({
        ...session,
        messages: session.messages.map(markChecking),
      }));
      const projection = this.runs.peek()[sessionId];
      if (projection)
        this.runs.value = {
          ...this.runs.peek(),
          [sessionId]: { ...projection, messages: projection.messages.map(markChecking) },
        };
    });
    const intent = this.pendingIntents
      .peek()
      [sessionId]?.find((entry) => entry.clientMessageId === clientMessageId);
    if (intent) this.trackIntent(sessionId, { ...intent, state });
  }

  private pauseUnconfirmed(owner: StreamSupervisor, clientMessageId: string): void {
    if (!this.supervisors.owns(owner) || !owner.responseId.startsWith('pending_')) return;
    this.markIntentChecking(owner.sessionId, clientMessageId, 'unconfirmed');
    const projection = this.runs.peek()[owner.sessionId];
    if (projection)
      this.runs.value = {
        ...this.runs.peek(),
        [owner.sessionId]: {
          ...projection,
          phase: undefined,
          run: { ...projection.run, status: 'unconfirmed' },
        },
      };
    // No response cancellation: there may be accepted work whose ID was lost.
    this.supervisors.retire(owner);
  }

  /** User-acknowledged uncertainty, not rejection or server cancellation. */
  dismissUnconfirmed(sessionId: string): void {
    const stop = this.stops.peek()[sessionId];
    if (stop?.phase === 'unconfirmed' && stop.clientMessageId) this.setStop(sessionId);
    for (const intent of this.pendingIntents.peek()[sessionId] || [])
      if (intent.state === 'unconfirmed' && intent.kind !== 'steering')
        this.trackIntent(sessionId, { ...intent, state: 'dismissed-unconfirmed' });
    const projection = this.runs.peek()[sessionId];
    if (projection?.run.status === 'unconfirmed') {
      const runs = { ...this.runs.peek() };
      delete runs[sessionId];
      this.runs.value = runs;
    }
  }

  rekeySession(
    oldID: string,
    id: string,
    source?: Record<string, unknown>,
    sessionNumber?: number,
  ): void {
    const current = this.sessionStore.sessions.value.find((entry) => entry.id === oldID);
    if (!current || !id) return;
    const incoming = source ? this.sessionStore.sessionFrom(source) : null;
    const updated: Session = {
      ...current,
      ...(incoming || {}),
      ...(sessionNumber ? { number: sessionNumber } : {}),
      id,
      messages: current.messages,
    };
    const duplicate = this.sessionStore.sessions.value.find(
      (entry) => entry.id === id && entry.id !== oldID,
    );
    const remaining = this.sessionStore.sessions.value.filter(
      (entry) => entry.id !== oldID && entry.id !== id,
    );
    const merged = this.sessionStore.mergeSession(duplicate, updated);
    this.sessionStore.replace([merged, ...remaining]);
    this.host.rekeyMCP(oldID, id);
    this.sessionStore.rekeyRecent(oldID, merged);
    const projection = this.runs.value[oldID];
    const next = { ...this.runs.value };
    delete next[oldID];
    if (projection) next[id] = { ...projection, run: { ...projection.run, sessionId: id } };
    this.runs.value = next;
    const intents = this.pendingIntents.value[oldID] || [];
    const registry = { ...this.pendingIntents.value };
    delete registry[oldID];
    if (intents.length) registry[id] = [...(registry[id] || []), ...intents];
    this.pendingIntents.value = registry;
    removeSessionPendingIntents(this.services.storage, this.services.keys.pendingIntents, oldID);
    intents.forEach((intent) =>
      persistPendingIntent(this.services.storage, this.services.keys.pendingIntents, id, intent),
    );
    this.setSteering(
      this.steering.value.map((entry) =>
        entry.sessionId === oldID ? { ...entry, sessionId: id } : entry,
      ),
    );
    if (this.sessionStore.activeSessionId.peek() === oldID) {
      this.sessionStore.activeSessionId.value = id;
      this.services.storage.setItem(this.services.keys.activeSession, id);
      if (oldID.startsWith('draft_'))
        this.services.storage.removeItem(this.services.keys.draftSessionActive);
      updateSessionRoute(this.services.config.prefix, updated, true);
    }
  }

  private async consumeResponseBody(
    body: ReadableStream<Uint8Array>,
    owner: StreamSupervisor,
    transportGeneration = owner.transportGeneration,
  ): Promise<boolean> {
    let cleanCompletion = false;
    const watchdog = () =>
      this.supervisors.touchWatchdog(
        owner,
        transportGeneration,
        () => {
          this.services.bumpDiagnostic('streamWatchdogTimeouts');
          owner.abort.abort(new DOMException('Response stream became inactive', 'TimeoutError'));
          this.scheduleSupervisorRetry(owner, new Error('Response stream became inactive'));
        },
        35_000,
      );
    const transportActivity = () => {
      if (this.supervisors.ownsTransport(owner, transportGeneration))
        this.markResponseTransportActive(owner.sessionId, owner.responseId, transportGeneration);
      watchdog();
    };
    watchdog();
    try {
      for await (const frame of decodeSSE(body, owner.abort.signal, transportActivity)) {
        if (!this.supervisors.ownsTransport(owner, transportGeneration)) {
          this.services.bumpDiagnostic('staleStreamCallbacks');
          return false;
        }
        if (frame.done) {
          cleanCompletion = true;
          continue;
        }
        let event: ResponseEvent;
        try {
          const payload = JSON.parse(frame.data) as ResponseEvent;
          event = { ...payload, type: frame.event === 'message' ? payload.type : frame.event };
        } catch {
          continue;
        }
        this.host.applyResponseEvent(owner.sessionId, event, owner);
        const projection = this.runs.peek()[owner.sessionId];
        if (projection && ['completed', 'cancelled', 'failed'].includes(projection.run.status))
          cleanCompletion = true;
      }
      return cleanCompletion;
    } finally {
      this.clearResponseTransport(owner.sessionId, owner.responseId, transportGeneration);
      this.supervisors.clearWatchdog(owner, transportGeneration);
    }
  }

  async streamResponse(responseId: string, sessionId: string, after: number): Promise<void> {
    if (
      this.retiredResponses.has(responseId) ||
      this.locallyStoppedResponses.has(responseId) ||
      this.stops.peek()[sessionId] ||
      !this.followsResponse(sessionId, responseId)
    )
      return;
    const current = this.supervisors.current(sessionId);
    if (
      current?.responseId === responseId &&
      (current.recoveryInFlight ||
        current.subscriptionInFlight ||
        this.hasActiveResponseTransport(sessionId, responseId))
    )
      return;
    const owner =
      current && current.responseId === responseId
        ? current
        : this.supervisors.begin(sessionId, responseId, after);
    await this.subscribeSupervisor(owner);
  }

  private async subscribeSupervisor(owner: StreamSupervisor): Promise<void> {
    if (!this.followsResponse(owner.sessionId, owner.responseId)) {
      this.parkResponse(owner);
      return;
    }
    if (!this.supervisors.startSubscription(owner)) return;
    const abort = this.supervisors.replaceAbort(owner);
    const transportGeneration = owner.transportGeneration;
    if (!abort) {
      this.supervisors.finishSubscription(owner, transportGeneration);
      return;
    }
    this.supervisors.touchWatchdog(
      owner,
      transportGeneration,
      () => {
        this.services.bumpDiagnostic('streamWatchdogTimeouts');
        abort.abort(new DOMException('Response stream connection timed out', 'TimeoutError'));
        this.scheduleSupervisorRetry(owner, new Error('Response stream connection timed out'));
      },
      RESPONSE_STREAM_CONNECT_TIMEOUT_MS,
    );
    try {
      const response = await this.services.endpoints.responseEvents(
        owner.responseId,
        owner.lastSequence,
        abort.signal,
      );
      if (!this.supervisors.ownsTransport(owner, transportGeneration) || abort.signal.aborted)
        return;
      if (!response.ok || !response.body)
        throw new Error(`Response stream returned ${response.status}`);
      this.markResponseTransportActive(owner.sessionId, owner.responseId, transportGeneration);
      const clean = await this.consumeResponseBody(response.body, owner, transportGeneration);
      if (!this.supervisors.ownsTransport(owner, transportGeneration) || abort.signal.aborted)
        return;
      const projection = this.runs.peek()[owner.sessionId];
      if (
        clean &&
        projection &&
        ['completed', 'cancelled', 'failed'].includes(projection.run.status)
      )
        this.supervisors.retire(owner);
      else if (clean && projection)
        this.scheduleSupervisorRetry(owner, new Error('Response ended before terminal event'));
      else if (!clean && projection && ['connecting', 'streaming'].includes(projection.run.status))
        this.scheduleSupervisorRetry(owner, new Error('Response stream ended before completion'));
    } catch (error) {
      if (!this.supervisors.ownsTransport(owner, transportGeneration) || abort.signal.aborted)
        return;
      if (error instanceof ResponseProtocolError) {
        this.scheduleSupervisorRetry(owner, error);
        return;
      }
      this.scheduleSupervisorRetry(owner, error);
    } finally {
      this.supervisors.finishSubscription(owner, transportGeneration);
    }
  }

  private scheduleSupervisorRetry(owner: StreamSupervisor, _error?: unknown): void {
    if (!this.supervisors.owns(owner)) return;
    const projection = this.runs.peek()[owner.sessionId];
    if (!projection || !['connecting', 'streaming'].includes(projection.run.status)) {
      // Transport failures are irrelevant once the response has reached a
      // terminal state. A late stream/subscription callback must not overwrite
      // the completed transcript with local "Load failed" messages.
      this.supervisors.retire(owner);
      return;
    }
    const reconnects = projection.run.reconnects + 1;
    this.services.bumpDiagnostic('supervisorRetries');
    this.runs.value = {
      ...this.runs.peek(),
      [owner.sessionId]: {
        ...projection,
        run: { ...projection.run, status: 'connecting', reconnects },
      },
    };
    const scheduled = this.supervisors.scheduleRetry(
      owner,
      () => void this.recoverSupervisor(owner),
      Math.min(60_000, 1_000 * 1.5 ** Math.min(reconnects, 10)),
    );
    if (scheduled) this.markResponseRecoveryFailure(owner.sessionId, owner.responseId);
  }

  applyResponseEvent(sessionId: string, event: ResponseEvent, owner?: StreamSupervisor): void {
    event = normalizeSteering(event);
    const current = this.runs.value[sessionId];
    if (!current) return;
    if (owner && !this.supervisors.owns(owner)) {
      this.services.bumpDiagnostic('staleStreamCallbacks');
      return;
    }
    const eventResponse = recordValue(event.response);
    const explicitResponseId = String(
      event.response_id || eventResponse?.id || eventResponse?.response_id || '',
    ).trim();
    // A frame explicitly owned by a different response is stale. It must not
    // trigger protocol recovery for the current response.
    if (explicitResponseId && explicitResponseId !== (owner?.responseId || current.run.responseId))
      return;
    // The stop action owns the visible state immediately. Frames already queued
    // when the stream was aborted must not restart the spinner or running tools.
    const stopped = this.locallyStoppedResponses.has(current.run.responseId);
    if (
      stopped &&
      !['response.completed', 'response.cancelled', 'response.failed'].includes(event.type)
    )
      return;
    if (event.type === 'response.stream_error') {
      const error = recordValue(event.error);
      if (String(error?.type || '') === 'stream_buffer_overflow')
        void this.host.resumeResponse(sessionId, current.run.responseId);
      return;
    }
    if (owner)
      this.markResponseTransportActive(
        sessionId,
        current.run.responseId,
        owner.transportGeneration,
      );
    let next: ResponseProjection;
    try {
      next = reduceResponse(current, event);
    } catch (error) {
      if (error instanceof ResponseProtocolError) {
        void this.host.resumeResponse(sessionId, current.run.responseId);
        return;
      }
      throw error;
    }
    if (event.type === 'response.activity')
      this.sessionStore.activity.observe(sessionId, event.activity);
    if (owner) this.supervisors.advance(owner, Number(event.sequence_number));
    if (event.type === 'response.client_tool.requested') {
      this.clientTools.inlineRequested(sessionId, current.run.responseId, {
        callId: String(event.call_id || ''),
        name: String(event.name || ''),
        arguments: String(event.arguments || '{}'),
      });
    }
    const response = recordValue(event.response) || {};
    const runtimePatch: Partial<Session> = {};
    if (event.type === 'response.created' || event.type === 'response.completed') {
      runtimePatch.activeModel = String(response.model || '') || undefined;
      runtimePatch.activeProvider = String(response.provider || '') || undefined;
      if (Object.hasOwn(response, 'reasoning_effort'))
        runtimePatch.activeEffort = String(response.reasoning_effort || '');
    } else if (event.type === 'response.model_switch') {
      runtimePatch.activeModel = String(event.to_model || event.model || '') || undefined;
      runtimePatch.activeProvider = String(event.to_provider || event.provider || '') || undefined;
      if (Object.hasOwn(event, 'to_reasoning_effort') || Object.hasOwn(event, 'reasoning_effort'))
        runtimePatch.activeEffort = String(
          event.to_reasoning_effort ?? event.reasoning_effort ?? '',
        );
    } else if (event.type === 'response.model_swap.progress') {
      const prefix =
        event.stage === 'failed' ? 'previous_' : event.stage === 'complete' ? 'target_' : '';
      if (prefix) {
        runtimePatch.activeModel = String(event[`${prefix}model`] || '') || undefined;
        runtimePatch.activeProvider = String(event[`${prefix}provider`] || '') || undefined;
        if (Object.hasOwn(event, `${prefix}effort`))
          runtimePatch.activeEffort = String(event[`${prefix}effort`] || '');
      }
    } else if (event.type === 'response.guardian.review') {
      const mode = (value: unknown): Session['approvalEffectiveMode'] => {
        const text = String(value || '');
        return text === 'prompt' || text === 'auto' || text === 'yolo' ? text : undefined;
      };
      if (Object.hasOwn(event, 'approval_default_mode'))
        runtimePatch.approvalDefaultMode = mode(event.approval_default_mode);
      if (Object.hasOwn(event, 'approval_requested_mode'))
        runtimePatch.approvalRequestedMode = mode(event.approval_requested_mode);
      if (Object.hasOwn(event, 'approval_effective_mode'))
        runtimePatch.approvalEffectiveMode = mode(event.approval_effective_mode);
      if (Object.hasOwn(event, 'approval_guardian_available'))
        runtimePatch.guardianAvailable = Boolean(event.approval_guardian_available);
      if (Object.hasOwn(event, 'approval_guardian_auto_suspended'))
        runtimePatch.guardianAutoSuspended = Boolean(event.approval_guardian_auto_suspended);
      if (Object.hasOwn(event, 'approval_approval_actions'))
        runtimePatch.approvalActions = Boolean(event.approval_approval_actions);
    }
    if (event.type === 'response.completed' && next.usage) {
      const lastAssistant = [...next.messages]
        .reverse()
        .find((message) => message.role === 'assistant');
      if (lastAssistant)
        next = {
          ...next,
          messages: next.messages.map((message) =>
            message === lastAssistant ? { ...message, usage: next.usage || undefined } : message,
          ),
        };
      runtimePatch.usage = (recordValue(response.session_usage) || next.usage) as Session['usage'];
    }
    if (event.type === 'response.completed' && Object.hasOwn(response, 'context_usage')) {
      runtimePatch.contextUsage = sanitizeContextUsage(response.context_usage) ?? null;
    } else if (event.type === 'response.context_usage') {
      // Mid-run checkpoints carry occupancy only; the session cached-token
      // counter arrives with response.completed.
      const usage = sanitizeContextUsage(event.context_usage);
      const previous = this.sessionStore.sessions
        .peek()
        .find((entry) => entry.id === sessionId)?.contextUsage;
      if (usage)
        runtimePatch.contextUsage = {
          ...usage,
          cachedInputTokens: usage.cachedInputTokens || previous?.cachedInputTokens || 0,
        };
    }
    if (runtimePatch.activeEffort !== undefined)
      runtimePatch.confirmedEffort = runtimePatch.activeEffort;
    this.runs.value = { ...this.runs.value, [sessionId]: next };
    if (Object.keys(runtimePatch).length)
      this.sessionStore.patch(
        sessionId,
        Object.fromEntries(Object.entries(runtimePatch).filter(([, value]) => value !== undefined)),
      );
    if (next.plan !== current.plan && sessionId === this.sessionStore.activeSessionId.peek()) {
      this.plans.update(next.plan);
    }
    if (next.askUser && next.askUser !== current.askUser && next.askUser.callId) {
      this.interactionsStore.present(
        'ask-user',
        sessionId,
        next.run.responseId,
        next.askUser.callId,
        next.askUser,
        Number(event.sequence_number) || 0,
      );
    }
    if (next.approval && next.approval !== current.approval && next.approval.id) {
      this.interactionsStore.present(
        'approval',
        sessionId,
        next.run.responseId,
        next.approval.id,
        next.approval,
        Number(event.sequence_number) || 0,
      );
    }
    if (event.type === 'response.steering') {
      const clientID = String(event.client_message_id || event.steering_id || '');
      this.acceptSteering(sessionId, clientID);
      this.setSteering(this.steering.value.filter((entry) => entry.id !== clientID));
    }
    if (event.type === 'response.steering.queued') {
      const clientID = String(event.client_message_id || event.steering_id || '').trim();
      if (clientID) {
        // A late queued receipt must never resurrect an ID already consumed
        // into the projection or durable transcript (queued may race committed
        // response.steering). Check both before creating immediate pending UI.
        const committed = new Set(
          [
            ...(this.sessionStore.sessions.peek().find((session) => session.id === sessionId)
              ?.messages || []),
            ...(next.messages || []),
          ]
            .map((message) => message.clientMessageId)
            .filter((id): id is string => Boolean(id)),
        );
        if (!committed.has(clientID) && !this.removedSteering.has(clientID)) {
          const queued = this.observeQueuedSteering({
            id: clientID,
            sessionId,
            content: String(event.text ?? event.content ?? event.message ?? '').trim(),
            state: 'pending',
            author: authorFrom(event.author),
          });
          this.setSteering([
            ...this.steering.peek().filter((entry) => entry.id !== clientID),
            queued,
          ]);
          // Admission invalidates an earlier empty-queue capability snapshot,
          // exactly like typed steering admission in steering-actions.
          const capability = this.steeringCapabilities.peek()[sessionId];
          if (capability?.protocol === 1 && capability.unavailable_reason === 'no_user_steering')
            this.steeringCapabilities.value = {
              ...this.steeringCapabilities.peek(),
              [sessionId]: { ...capability, can_rush: true, unavailable_reason: undefined },
            };
        }
      }
    }
    if (
      event.type === 'response.approval.resolved' ||
      event.type === 'response.ask_user.resolved'
    ) {
      const kind = event.type === 'response.approval.resolved' ? 'approval' : 'ask-user';
      const requestId = String(event.approval_id || event.call_id || '');
      this.interactionsStore.resolve(
        kind,
        sessionId,
        current.run.responseId,
        requestId,
        String(event.outcome || 'resolved'),
        Number(event.resolved_at) || Date.now(),
      );
    }
    if (next.fileChangeRevision !== current.fileChangeRevision) {
      this.currentActivityFile.value = String(event.path || event.file || event.file_path || '');
      this.fileChangeRevision.value += 1;
      if (this.review.diff.value.open && this.review.diff.value.sessionId === sessionId)
        void this.review.refreshDiff();
    }
    if (
      ['completed', 'cancelled', 'failed'].includes(next.run.status) &&
      next.run.status !== current.run.status
    ) {
      this.locallyStoppedResponses.delete(next.run.responseId);
      this.clearResponseTransport(sessionId, next.run.responseId);
      this.retireIntent(sessionId);
      // The transport run ID owns events; the terminal response ID is the
      // continuation cursor. Adopt it before controls unlock, rather than
      // waiting for the scheduled transcript refresh to repair a stale ID.
      const continuationId = String(eventResponse?.id || '').trim() || next.run.responseId;
      this.sessionStore.patch(sessionId, {
        activeResponseId: null,
        activeRun: false,
        lastResponseId: continuationId,
      });
      this.host.publishSessionChange(
        'run-changed',
        sessionId,
        next.run.responseId,
        undefined,
        next.run.requestId || next.run.responseId,
      );
      this.interactionsStore.cancelOutstandingForResponse(sessionId, next.run.responseId);
      if (owner) this.supervisors.retire(owner);
      if (this.review.diff.peek().open && this.review.diff.peek().sessionId === sessionId)
        void this.review.refreshDiff();
      this.services.schedule(
        () =>
          void this.host.refreshSessionMessages(
            sessionId,
            next.run.finalRev || 0,
            next.run.responseId,
          ),
        0,
      );
      if (next.run.status === 'completed')
        this.scheduleTitleReconciliation(sessionId, continuationId, owner?.generation || 0);
      this.clientTools.finished(sessionId, next);
    }
  }

  scheduleTitleReconciliation(
    sessionId: string,
    responseId = this.sessionStore.sessions.peek().find((entry) => entry.id === sessionId)
      ?.lastResponseId || '',
    streamGeneration = this.supervisors.current(sessionId)?.generation || 0,
  ): void {
    for (const timer of this.titleRefreshTimers.get(sessionId) || []) window.clearTimeout(timer);
    const title =
      this.sessionStore.sessions.peek().find((entry) => entry.id === sessionId)?.title || '';
    const statusGeneration = this.host.statusGeneration();
    const timers = [2_000, 8_000].map((delay, index) =>
      window.setTimeout(() => {
        const session = this.sessionStore.sessions.peek().find((entry) => entry.id === sessionId);
        const currentOwner = this.supervisors.current(sessionId);
        const ownerReplaced = Boolean(currentOwner && currentOwner.generation > streamGeneration);
        if (
          !this.services.isDisposed &&
          (!session ||
            ((!responseId || session.lastResponseId === responseId) && session.title === title)) &&
          !ownerReplaced &&
          this.host.statusGeneration() === statusGeneration &&
          document.visibilityState === 'visible'
        )
          void this.host.reconcile('title', true).catch(() => undefined);
        if (index === 1) this.titleRefreshTimers.delete(sessionId);
      }, delay),
    );
    this.titleRefreshTimers.set(sessionId, timers);
  }

  async refreshSessionMessages(
    sessionId: string,
    targetRev = 0,
    expectedResponseId = '',
    preserveLiveRun = false,
    propagateError = false,
  ): Promise<void> {
    try {
      const steeringRevision = this.steeringRevision;
      const stateRequest = this.services.endpoints.sessionState(sessionId).catch(() => null);
      const [selected, { mergeTranscript }] = await Promise.all([
        this.services.endpoints.selectedSession(sessionId),
        import('./response-recovery'),
      ]);
      if (expectedResponseId && this.runs.peek()[sessionId]?.run.responseId !== expectedResponseId)
        return;
      const projection = this.runs.peek()[sessionId];
      const incoming = mergeTranscript(
        selected,
        sessionId,
        targetRev,
        preserveLiveRun || stoppableRun(projection?.run),
        this.sessionStore,
        this.runs,
        this.retiredResponses,
      );
      if (!incoming) return;
      this.reconcileLoadedIntents(
        sessionId,
        incoming.messages,
        Boolean(projection && ['connecting', 'streaming'].includes(projection.run.status)),
      );
      const state = await stateRequest;
      if (expectedResponseId && this.runs.peek()[sessionId]?.run.responseId !== expectedResponseId)
        return;
      if (state) {
        this.reconcilePendingSteering(sessionId, state, steeringRevision);
        // Omitted legacy fields are not an instruction to erase a known cursor;
        // an explicit empty/null cursor still clears it authoritatively.
        if (state.lastResponseId !== undefined || state.last_response_id !== undefined) {
          const lastResponseId = String(
            state.lastResponseId || state.last_response_id || '',
          ).trim();
          this.sessionStore.patch(sessionId, { lastResponseId: lastResponseId || null });
        }
      }
    } catch (error) {
      if (propagateError) throw error;
      /* Status polling will retry durable reconciliation. */
    }
  }

  /**
   * Attaches to a response unless its transport is already open or opening.
   * Hydration repeats on every selected-session event; forcing recovery there
   * would abort a healthy stream and reconnect it each time.
   */
  async attachResponse(sessionId: string, responseId: string): Promise<void> {
    const current = this.supervisors.current(sessionId);
    if (
      current?.responseId === responseId &&
      (current.recoveryInFlight ||
        current.subscriptionInFlight ||
        this.hasActiveResponseTransport(sessionId, responseId))
    )
      return;
    await this.resumeResponse(sessionId, responseId);
  }

  async resumeResponse(sessionId: string, responseId: string): Promise<void> {
    const admission = this.supervisors.current(sessionId);
    if (
      admission?.responseId.startsWith('pending_') ||
      this.stops.peek()[sessionId] ||
      this.locallyStoppedResponses.has(responseId)
    )
      return;
    if (this.retiredResponses.has(responseId) || !this.followsResponse(sessionId, responseId))
      return;
    const projected = this.runs.peek()[sessionId];
    if (!projected || projected.run.responseId !== responseId) {
      this.runs.value = {
        ...this.runs.peek(),
        [sessionId]: initialProjection({
          responseId,
          sessionId,
          epoch: 1,
          status: 'connecting',
          lastSequence: 0,
          startedRev: 0,
          reconnects: 0,
        }),
      };
    }
    const current = this.supervisors.current(sessionId);
    const owner =
      current && current.responseId === responseId
        ? current
        : this.supervisors.begin(
            sessionId,
            responseId,
            this.runs.peek()[sessionId]?.run.lastSequence || 0,
          );
    await this.recoverSupervisor(owner);
  }

  async reconcileServerIdleResponse(
    sessionId: string,
    responseId: string,
    transcriptRev: number,
  ): Promise<void> {
    if (transcriptRev <= 0 || this.retiredResponses.has(responseId)) return;
    try {
      await this.host.refreshSessionMessages(sessionId, transcriptRev, responseId);
    } catch {
      return;
    }
    const session = this.sessionStore.sessions.peek().find((entry) => entry.id === sessionId);
    const projection = this.runs.peek()[sessionId];
    if (
      !session ||
      session.activeRun ||
      session.activeResponseId ||
      (transcriptRev > 0 && (session.messageBodiesRev || 0) < transcriptRev) ||
      projection?.run.responseId !== responseId ||
      !stoppableRun(projection.run)
    )
      return;

    this.retiredResponses.add(responseId);
    this.clearResponseTransport(sessionId, responseId);
    const owner = this.supervisors.current(sessionId);
    if (owner?.responseId === responseId) this.supervisors.retire(owner);
    const nextRuns = { ...this.runs.peek() };
    delete nextRuns[sessionId];
    batch(() => {
      this.runs.value = nextRuns;
      this.sessionStore.patch(sessionId, {
        activeRun: false,
        activeResponseId: null,
        // Only legacy omission permits a transport fallback; null/empty means
        // the authoritative state deliberately cleared the continuation.
        lastResponseId: session.lastResponseId === undefined ? responseId : session.lastResponseId,
      });
    });
    this.retireIntent(sessionId);
  }

  private async waitForSubscriptionIdle(owner: StreamSupervisor): Promise<boolean> {
    const deadline = Date.now() + 1_000;
    while (this.supervisors.owns(owner) && owner.subscriptionInFlight) {
      if (Date.now() >= deadline) return false;
      await new Promise<void>((resolve) => window.setTimeout(resolve, 10));
    }
    return this.supervisors.owns(owner);
  }

  private async recoverSupervisor(owner: StreamSupervisor): Promise<void> {
    if (!this.followsResponse(owner.sessionId, owner.responseId)) {
      this.parkResponse(owner);
      return;
    }
    if (!this.supervisors.startRecovery(owner)) return;
    this.services.bumpDiagnostic('supervisorRecoveries');
    const abort = this.supervisors.replaceAbort(owner, true);
    const transportGeneration = owner.transportGeneration;
    if (!abort) {
      this.supervisors.finishRecovery(owner);
      return;
    }
    const { sessionId, responseId } = owner;
    const sampledActivity = this.sessionStore.activity.capture();
    try {
      const [snapshot, { projectSnapshot, installSnapshot }] = await Promise.all([
        this.services.endpoints.response(responseId, abort.signal),
        import('./response-recovery'),
      ]);
      if (!this.supervisors.ownsTransport(owner, transportGeneration) || abort.signal.aborted)
        return;
      const activity = recordValue(snapshot.activity);
      if (activity && (snapshot.status === 'in_progress' || activity.status !== 'running'))
        this.sessionStore.activity.observe(sessionId, activity, sampledActivity);
      const result = projectSnapshot(
        snapshot,
        sessionId,
        responseId,
        this.runs.peek()[sessionId],
        this.services.config,
      );
      const { next, terminal } = result;
      if (!this.supervisors.checkpoint(owner, transportGeneration, next.run.lastSequence)) return;
      if (terminal) this.clearResponseTransport(sessionId, responseId);
      installSnapshot(this, snapshot, result);
      if (terminal) this.retireIntent(sessionId);
      this.supervisors.finishRecovery(owner);
      if (!this.supervisors.ownsTransport(owner, transportGeneration)) return;
      if (next.run.status === 'streaming') {
        if (await this.waitForSubscriptionIdle(owner))
          await this.host.streamResponse(responseId, sessionId, owner.lastSequence);
        else this.scheduleSupervisorRetry(owner, new Error('Previous subscription did not stop'));
      } else {
        this.supervisors.retire(owner);
        await this.host.refreshSessionMessages(
          sessionId,
          Number(snapshot.final_rev) || 0,
          responseId,
        );
        if (this.runs.peek()[sessionId]?.run.responseId !== responseId) {
          this.clientTools.abandon(responseId);
          return;
        }
        if (next.run.status === 'completed')
          this.scheduleTitleReconciliation(
            sessionId,
            this.sessionStore.sessions.peek().find((session) => session.id === sessionId)
              ?.lastResponseId || '',
            owner.generation,
          );
        this.clientTools.finished(sessionId, next);
      }
    } catch (error) {
      this.supervisors.finishRecovery(owner);
      if (!this.supervisors.ownsTransport(owner, transportGeneration) || abort.signal.aborted)
        return;
      this.scheduleSupervisorRetry(owner, error);
    }
  }

  private setStop(sessionId: string, stop?: StopRequest): void {
    const next = { ...this.stops.peek() };
    if (stop) next[sessionId] = stop;
    else delete next[sessionId];
    this.stops.value = next;
    this.steeringRevision += 1;
  }

  private admissionStop(owner: StreamSupervisor): StopRequest | undefined {
    const stop = this.stops.peek()[owner.sessionId];
    return stop?.responseId === owner.responseId && owner.responseId.startsWith('pending_')
      ? stop
      : undefined;
  }

  private pauseStoppedAdmission(owner: StreamSupervisor, clientMessageId: string): void {
    const stop = this.admissionStop(owner);
    this.pauseUnconfirmed(owner, clientMessageId);
    if (stop) {
      const unknown = { ...stop, phase: 'unconfirmed' as const };
      this.setStop(owner.sessionId, unknown);
      void this.readSteeringState(owner.sessionId);
    }
  }

  private stoppableRush(
    sessionId: string,
    responseId: string | null | undefined,
    rush: RushOperation | null,
  ): rush is RushOperation {
    return (
      rush?.session_id === sessionId &&
      (rushActive(rush) ||
        (rush.status === 'unconfirmed' && rush.source_response_id === responseId))
    );
  }

  async cancel(): Promise<void> {
    const session = this.sessionStore.activeSession.peek();
    if (!session) return;
    const sessionId = session.id;
    const previousStop = this.stops.peek()[sessionId];
    if (previousStop) {
      if (previousStop.phase !== 'unconfirmed') return;
      if (
        (!previousStop.sessionTarget && !previousStop.responseId) ||
        previousStop.responseId?.startsWith('pending_')
      )
        await this.readSteeringState(sessionId);
      else await this.dispatchStop(sessionId, previousStop);
      return;
    }
    const rush = this.activeRush.peek();
    const projection = this.runs.peek()[sessionId];
    const stoppedTools = this.clientTools.stop(sessionId);
    if (
      this.stoppableRush(sessionId, projection?.run.responseId || session.activeResponseId, rush)
    ) {
      this.markRushStopped(rush);
      await this.dispatchStop(sessionId, {
        phase: 'requesting',
        responseId: projection?.run.responseId || rush.source_response_id,
        sessionTarget: {
          expected_response_id: rush.source_response_id,
          expected_run_epoch: rush.source_run_epoch,
          rush_id: rush.rush_id,
        },
      });
      return;
    }
    const run = projection?.run;
    if (run?.responseId.startsWith('pending_') && stoppableRun(run)) {
      // Let the admission finish, but suppress any retries after Stop. Its
      // predecessor (including a pending client-tool handoff) is never targeted.
      this.setStop(sessionId, {
        phase: 'waiting',
        responseId: run.responseId,
        clientMessageId: run.clientMessageId,
      });
      return;
    }
    const responseId =
      stoppableRun(run) || stoppedTools
        ? run?.responseId
        : session.activeRun
          ? session.activeResponseId
          : undefined;
    if (responseId && !responseId.startsWith('pending_'))
      await this.dispatchStop(sessionId, { phase: 'requesting', responseId });
    else if (this.backgroundStop.peek()[sessionId])
      await this.dispatchStop(sessionId, { phase: 'requesting', sessionTarget: {} });
  }

  private stopProjection(sessionId: string, responseId: string): void {
    const projection = this.runs.peek()[sessionId];
    this.locallyStoppedResponses.add(responseId);
    this.clientTools.abandon(responseId);
    this.supervisors.cancel(sessionId, responseId);
    if (projection?.run.responseId !== responseId) return;
    this.runs.value = {
      ...this.runs.value,
      [sessionId]: {
        ...projection,
        messages: projection.messages.map((message) =>
          message.role !== 'tool-group' || message.toolGroupClosed === true
            ? message
            : {
                ...message,
                status: 'done',
                toolGroupClosed: true,
                tools: message.tools?.map((tool) =>
                  tool.status === 'running' ? { ...tool, status: 'cancelled' as const } : tool,
                ),
              },
        ),
        phase: undefined,
        retry: undefined,
        // A stopped run is no longer switching models; the server's cancelled
        // frame, which would clear this, never arrives on the aborted stream.
        modelSwap: undefined,
        run: { ...projection.run, status: 'cancelled' },
      },
    };
  }

  private async dispatchStop(sessionId: string, target: StopRequest): Promise<void> {
    const request = { ...target, phase: 'requesting' as const };
    this.setStop(sessionId, request);
    const { responseId, sessionTarget } = request;
    if (responseId) this.stopProjection(sessionId, responseId);
    let phase: StopRequest['phase'] = 'settling';
    try {
      const result = sessionTarget
        ? await this.services.endpoints.stopSession(sessionId, sessionTarget)
        : await this.services.endpoints.cancelResponse(responseId!);
      if (this.disposed) return;
      const current = this.runs.peek()[sessionId];
      if (
        current &&
        current.run.responseId === responseId &&
        ['completed', 'cancelled', 'failed'].includes(result.status as string)
      ) {
        this.runs.value = {
          ...this.runs.peek(),
          [sessionId]: {
            ...current,
            run: { ...current.run, status: result.status as ActiveRun['status'] },
          },
        };
      }
      this.host.publishSessionChange('run-changed', sessionId, responseId, undefined, uuid());
    } catch (error) {
      if (this.disposed) return;
      if (responseId) this.locallyStoppedResponses.delete(responseId);
      this.services.toast(`Couldn’t confirm stop: ${errorMessage(error)}`, 'error');
      if (definitiveRejection(error)) {
        this.setStop(sessionId);
        if (responseId && !sessionTarget) void this.host.resumeResponse(sessionId, responseId);
        void this.host.reconcile('cancellation', true).catch(() => undefined);
        return;
      }
      phase = 'unconfirmed';
    }
    const stop = { ...request, phase };
    this.setStop(sessionId, stop);
    void this.readSteeringState(sessionId);
    this.watchSteeringState(sessionId);
  }

  private reconcileStop(sessionId: string, state: Record<string, unknown>): void {
    const stop = this.stops.peek()[sessionId];
    const responseId = typeof state.active_response_id === 'string' ? state.active_response_id : '';
    if (stop?.clientMessageId) {
      if (
        stop.phase === 'unconfirmed' &&
        responseId &&
        state.client_message_id === stop.clientMessageId
      )
        void this.dispatchStop(sessionId, { phase: 'requesting', responseId });
      else if (
        stop.phase === 'unconfirmed' &&
        !this.pendingIntents
          .peek()
          [sessionId]?.some((intent) => intent.clientMessageId === stop.clientMessageId)
      ) {
        if (!responseId && !state.active_run && state.can_stop_background && !state.stopping)
          void this.dispatchStop(sessionId, { phase: 'requesting', sessionTarget: {} });
        else this.setStop(sessionId);
      }
      return;
    }
    if (stop?.phase === 'requesting' || stop?.phase === 'waiting') return;
    if (state.stopping === true) {
      this.clientTools.stop(sessionId);
      if (stop?.phase !== 'settling') this.setStop(sessionId, { ...stop, phase: 'settling' });
      this.watchSteeringState(sessionId);
    } else if (
      stop &&
      (stop.phase === 'settling' ||
        (!responseId && !state.active_run && !state.can_stop_background))
    ) {
      this.setStop(sessionId);
      if (responseId && responseId !== stop.responseId)
        void this.attachResponse(sessionId, responseId);
      else if (!responseId && !state.active_run)
        this.sessionStore.patch(sessionId, { activeRun: false, activeResponseId: null });
      void this.host.refreshSessionMessages(sessionId).catch(() => undefined);
    }
  }

  get isDisposed() {
    return this.disposed;
  }

  retireSteering(sessionId: string, id: string, removed = false) {
    if (removed) this.removedSteering.add(id);
    this.steeringReceipts.delete(id);
    this.retireIntent(sessionId, id);
  }

  async steer(content: string, options: SendOptions = {}): Promise<void> {
    const sessionId = this.sessionStore.activeSessionId.peek();
    const draft = {
      text: this.composer.prompt.peek(),
      revision: this.composer.draftRevision(),
      attachments: this.composer.attachments.peek(),
    };
    if (this.sendBlocked.peek()) return;
    // Reserve Enter before the lazy chunk or attachments can yield. Never send
    // this draft to a different response if Stop wins during the import.
    const source = this.activeProjection.peek()?.run.responseId;
    this.composer.sendPending.value = true;
    try {
      const { steer } = await loadSteeringActions();
      if (
        this.disposed ||
        this.sessionStore.activeSessionId.peek() !== sessionId ||
        this.stops.peek()[sessionId] ||
        this.activeProjection.peek()?.run.responseId !== source
      )
        return;
      return steer(this, content, options, draft);
    } finally {
      this.composer.sendPending.value = false;
    }
  }
  private disposed = false;
  async rush(): Promise<void> {
    const run = this.activeProjection.peek()?.run;
    if (!run || !this.canRush.peek()) return;
    const sessionId = run.sessionId;
    const rushId = uuid();
    const provisional: RushOperation = {
      rush_id: rushId,
      session_id: sessionId,
      source_response_id: run.responseId,
      source_run_epoch: run.epoch,
      status: 'interrupting',
      revision: 0,
    };
    this.setRush(sessionId, provisional);
    this.steeringRevision += 1;
    try {
      const { admitRush } = await loadSteeringActions();
      if (this.disposed || this.stoppedRushes.has(rushId)) return;
      const accepted = await admitRush(this, provisional);
      if (this.disposed) return;
      if (this.stoppedRushes.has(rushId)) {
        if (accepted) this.markRushStopped(accepted);
        return;
      }
      if (this.rushes.peek()[sessionId] === provisional) this.setRush(sessionId, accepted);
    } catch (error) {
      this.setRush(sessionId, null);
      this.services.toast(error, 'error');
      return;
    }
    await this.readSteeringState(sessionId);
    if (rushActive(this.rushes.peek()[sessionId] || null)) this.watchSteeringState(sessionId);
  }

  private markRushStopped(rush: RushOperation): void {
    this.stoppedRushes.add(rush.rush_id);
    if (rush.replacement_response_id)
      this.locallyStoppedResponses.add(rush.replacement_response_id);
  }

  private setRush(sessionId: string, rush: RushOperation | null): void {
    this.rushes.value = { ...this.rushes.peek(), [sessionId]: rush };
  }

  private reconcileRush(
    sessionId: string,
    remote: RushOperation | null,
    activeResponse: unknown,
  ): void {
    const local = this.rushes.peek()[sessionId];
    if (local && this.stoppedRushes.has(local.rush_id)) this.setRush(sessionId, null);
    if (!remote) return;
    if (this.stoppedRushes.has(remote.rush_id)) {
      this.markRushStopped(remote);
      return;
    }
    if (
      local &&
      !this.stoppedRushes.has(local.rush_id) &&
      (local.rush_id === remote.rush_id
        ? local.revision > remote.revision
        : local.source_run_epoch > remote.source_run_epoch ||
          (local.source_run_epoch === remote.source_run_epoch && rushActive(local)))
    )
      return;
    this.setRush(sessionId, remote);
    if (rushActive(remote)) this.watchSteeringState(sessionId);
    else if (
      remote.status === 'started' &&
      typeof activeResponse === 'string' &&
      remote.replacement_response_id === activeResponse &&
      !this.stops.peek()[sessionId]
    )
      void this.attachResponse(sessionId, activeResponse);
  }

  async cancelSteering(id: string): Promise<void> {
    const { cancelSteering } = await loadSteeringActions();
    await cancelSteering(this, id);
  }

  private rollbackOptimisticIntent(sessionId: string, clientMessageId: string): void {
    batch(() => {
      this.sessionStore.update(sessionId, (session) => ({
        ...session,
        messages: session.messages.filter((message) => message.clientMessageId !== clientMessageId),
      }));
      const projection = this.runs.peek()[sessionId];
      if (projection)
        this.runs.value = {
          ...this.runs.peek(),
          [sessionId]: {
            ...projection,
            messages: projection.messages.filter(
              (message) => message.clientMessageId !== clientMessageId,
            ),
          },
        };
      this.retireIntent(sessionId, clientMessageId);
    });
  }

  /**
   * Loads the finished turn that called client tools into the durable
   * transcript, which must hold it before its projection is replaced.
   * Resolves whether `responseId` is still the conversation's latest.
   */
  private async prepareToolContinuation(sessionId: string, responseId: string): Promise<boolean> {
    await this.host.refreshSessionMessages(
      sessionId,
      this.runs.peek()[sessionId]?.run.finalRev || 0,
      responseId,
    );
    // Another send or tab moved the conversation on; these results are stale.
    return !this.disposed && this.runs.peek()[sessionId]?.run.responseId === responseId;
  }

  private async abortToolContinuation(responseId: string): Promise<void> {
    await this.services.endpoints.cancelResponse(responseId);
  }

  /** Continues the handoff without user input; installs a pending run before awaiting. */
  private async continueWithToolOutputs(
    sessionId: string,
    responseId: string,
    outputs: ClientToolOutputItem[],
  ): Promise<void> {
    const previous = this.runs.peek()[sessionId]?.run;
    if (this.disposed || previous?.responseId !== responseId) return;
    // Capture the exact handoff cursor before replacing the run; never sample the session tail.
    const continuationResponseId = previous.continuationResponseId || responseId;
    const session = this.sessionStore.sessions.peek().find((entry) => entry.id === sessionId);
    if (!session) return;
    const requestId = uuid();
    const admissionInstance = this.admissionInstance.peek();
    // First-party requests need an idempotency key even without a user message.
    const clientMessageId = uuid();
    const streamOwner = this.beginAdmission(
      session,
      requestId,
      clientMessageId,
      undefined,
      responseId,
    );
    const requestBody = {
      ...this.responseRequestBody(session),
      previous_response_id: continuationResponseId,
      client_message_id: clientMessageId,
      input: outputs,
    };
    if (
      !this.trackIntent(sessionId, {
        id: `pending_${clientMessageId}`,
        clientMessageId,
        content: '',
        created: Date.now(),
        state: 'checking',
        kind: 'tool-output',
        toolOutputs: outputs,
      })
    ) {
      // The accepted predecessor must not be cancelled just because this tab
      // cannot durably retain its outputs. Keep them visible in memory, paused.
      this.pauseUnconfirmed(streamOwner, clientMessageId);
      return;
    }
    await this.submitResponse(
      streamOwner,
      requestBody,
      requestId,
      clientMessageId,
      admissionInstance,
      { continuationOf: responseId },
    );
  }

  private failRun(sessionId: string, error: unknown): void {
    const projection = this.runs.value[sessionId];
    if (!projection) return;
    const message = errorMessage(error);
    this.runs.value = {
      ...this.runs.value,
      [sessionId]: {
        ...projection,
        run: { ...projection.run, status: 'failed', error: message },
        messages: [
          ...projection.messages,
          { id: `error_${uuid()}`, role: 'error', content: message, created: Date.now() },
        ],
      },
    };
    this.services.toast(message, 'error');
  }

  async discardUnsent(sessionId: string, id: string): Promise<void> {
    await this.services.endpoints.discardUnsent(sessionId, id);
    this.steeringRevision += 1;
    this.unsentSteering.value = {
      ...this.unsentSteering.peek(),
      [sessionId]: (this.unsentSteering.peek()[sessionId] || []).filter((entry) => entry.id !== id),
    };
  }

  retireCommittedIntents(sessionId: string, messages: Message[]): void {
    const committed = new Set(
      messages
        .map((message) => message.clientMessageId)
        .filter((value): value is string => Boolean(value)),
    );
    const queue = this.steering.peek();
    const remaining = queue.filter(
      (entry) => entry.sessionId !== sessionId || !committed.has(entry.id),
    );
    if (remaining.length !== queue.length) this.setSteering(remaining);
    for (const intent of this.pendingIntents.peek()[sessionId] || [])
      if (committed.has(intent.clientMessageId)) {
        if (intent.kind === 'steering') this.acceptSteering(sessionId, intent.clientMessageId);
        else this.retireIntent(sessionId, intent.clientMessageId);
      }
  }

  reconcileLoadedIntents(sessionId: string, messages: Message[], active: boolean): void {
    this.retireCommittedIntents(sessionId, messages);
    if (!active) this.retireIntent(sessionId);
  }

  trackIntent(
    sessionId: string,
    intent: PendingIntentRegistry[string][number],
    required = false,
  ): boolean {
    const persistedIntent = {
      ...intent,
      attachments: intent.attachments?.map(
        ({ file: _file, dataURL: _dataURL, previewURL: _previewURL, ...attachment }) => attachment,
      ),
    };
    const registry = {
      ...this.pendingIntents.value,
      [sessionId]: [
        ...(this.pendingIntents.value[sessionId] || []).filter(
          (entry) => entry.clientMessageId !== intent.clientMessageId,
        ),
        persistedIntent,
      ],
    };
    try {
      persistPendingIntent(
        this.services.storage,
        this.services.keys.pendingIntents,
        sessionId,
        persistedIntent,
      );
    } catch (error) {
      if (!required) this.pendingIntents.value = registry;
      this.services.toast(
        `${required ? 'Message not sent. ' : ''}Could not save the pending message or tool results; keep this tab open: ${errorMessage(error)}`,
        'error',
      );
      return false;
    }
    this.pendingIntents.value = registry;
    return true;
  }
  retireIntent(sessionId: string, clientMessageId = ''): void {
    if (!clientMessageId) {
      // An unrelated response's terminal event is not proof about an uncertain send.
      for (const intent of this.pendingIntents.peek()[sessionId] || [])
        if (
          intent.kind !== 'steering' &&
          !['checking', 'unconfirmed', 'dismissed-unconfirmed'].includes(intent.state || '')
        )
          this.retireIntent(sessionId, intent.clientMessageId);
      return;
    }
    const retiring = this.pendingIntents
      .peek()
      [sessionId]?.find((intent) => intent.clientMessageId === clientMessageId);
    if (
      retiring &&
      retiring.kind !== 'steering' &&
      ['unconfirmed', 'dismissed-unconfirmed'].includes(retiring.state || '')
    ) {
      const projection = this.runs.peek()[sessionId];
      if (
        projection?.run.status === 'unconfirmed' &&
        !this.pendingIntents
          .peek()
          [sessionId]?.some(
            (intent) =>
              intent.clientMessageId !== clientMessageId && intent.state === 'unconfirmed',
          )
      ) {
        const runs = { ...this.runs.peek() };
        delete runs[sessionId];
        this.runs.value = runs;
      }
      this.sessionStore.update(sessionId, (session) => ({
        ...session,
        messages: session.messages.map((message) =>
          message.clientMessageId === clientMessageId
            ? { ...message, pending: false, interruptState: undefined }
            : message,
        ),
      }));
    }
    const stop = this.stops.peek()[sessionId];
    if (retiring && stop?.clientMessageId === clientMessageId && stop.phase === 'unconfirmed')
      void this.readSteeringState(sessionId);
    const registry = { ...this.pendingIntents.value };
    registry[sessionId] = (registry[sessionId] || []).filter(
      (entry) => entry.clientMessageId !== clientMessageId,
    );
    if (!registry[sessionId]?.length) delete registry[sessionId];
    this.pendingIntents.value = registry;
    this.services.storage.removeItem(
      `${this.services.keys.pendingIntents}:${encodeURIComponent(sessionId)}:${encodeURIComponent(clientMessageId)}`,
    );
  }

  dispose(): void {
    this.disposed = true;
    this.disposeParking();
    this.disposeSendGrace();
    this.clientTools.dispose();
    for (const timers of this.titleRefreshTimers.values())
      timers.forEach((timer) => window.clearTimeout(timer));
    this.titleRefreshTimers.clear();
    this.supervisors.dispose();
  }
}
