import { signal, type ReadonlySignal, type Signal } from '@preact/signals';
import { errorMessage } from '../domain/text';
import type { Session } from '../domain/types';
import type { Modal, SideAction, SideQuestionState } from './store-types';
import type { AppStoreServices } from './app-store-services';

export interface SideQuestionOptions {
  activeSession: ReadonlySignal<Session | null>;
  activeSessionId: ReadonlySignal<string>;
  draftActive: ReadonlySignal<boolean>;
  modal: Signal<Modal>;
  currentResponseId(): string | undefined;
  refreshSteering(): Promise<void>;
  refreshSessions(): Promise<void>;
}

export interface SideTask {
  controller: AbortController;
  generation: number;
  submitting: boolean;
  pollTimer?: ReturnType<typeof setTimeout>;
}

/** Owns the independent side-question stream and its stale-result guards. */
export class SideQuestionStore {
  readonly state = signal<SideQuestionState>({
    sessionId: '',
    loading: false,
    running: false,
    draft: '',
    question: '',
    response: '',
    error: '',
    history: [],
  });

  private task?: SideTask;

  constructor(
    private readonly services: AppStoreServices,
    private readonly options: SideQuestionOptions,
  ) {}

  private stop(owner: string, running: boolean): void {
    const pending = this.task;
    this.dispose();
    const generation = pending?.generation;
    if (!running || !owner) return;
    // Before headers, abort the POST itself. An unscoped DELETE could stop
    // somebody else's turn if this request never reached the server.
    if (generation) {
      // Cancellation after admission cannot undo an action. Reconcile the
      // receipt, but never displace a subsequent turn or reopen the overlay.
      void this.services.endpoints
        .cancelSideQuestion(owner, generation)
        .catch(() => undefined)
        .then(() => {
          if (
            !this.task &&
            this.options.modal.peek() === 'side' &&
            this.state.peek().sessionId === owner
          )
            void this.recover(owner);
        });
    } else if (!pending?.submitting)
      void this.services.endpoints.cancelSideQuestion(owner).catch(() => undefined);
  }

  reset(): void {
    const state = this.state.peek();
    this.stop(state.sessionId, state.running);
    if (this.options.modal.peek() === 'side') this.options.modal.value = '';
    this.state.value = {
      sessionId: '',
      loading: false,
      running: false,
      draft: '',
      question: '',
      response: '',
      error: '',
      history: [],
    };
  }

  open(question = ''): boolean {
    const session = this.options.activeSession.peek();
    if (!session || this.options.draftActive.peek()) {
      this.services.toast('Start the conversation before asking a side question.', 'error');
      return false;
    }
    const value = question.trim();
    if (this.state.peek().sessionId !== session.id) this.reset();
    this.options.modal.value = 'side';
    if (value) {
      void this.ask(value);
      return true;
    }
    if (this.state.peek().running && this.task) return true;
    this.state.value = {
      ...this.state.peek(),
      sessionId: session.id,
      loading: true,
      error: '',
    };
    void this.recover(session.id);
    return true;
  }

  setDraft(value: string): void {
    if (this.state.peek().draft !== value)
      this.state.value = { ...this.state.peek(), draft: value };
  }

  async recover(sessionId = this.options.activeSession.peek()?.id || ''): Promise<void> {
    if (!sessionId || (this.task && this.state.peek().running)) return;
    await this.exchange(sessionId);
  }

  private async exchange(
    sessionId: string,
    question?: string,
    action?: SideAction,
    target?: string,
  ): Promise<void> {
    this.dispose();
    const task: SideTask = {
      controller: new AbortController(),
      generation: 0,
      submitting: Boolean(question),
    };
    this.task = task;
    try {
      const { SideExchange } = await import('./side-question-exchange');
      if (this.task !== task || this.options.activeSessionId.peek() !== sessionId) return;
      const exchange = new SideExchange(this.services, this.options, this.state, sessionId, task);
      if (question) await exchange.send(question, action, target);
      else await exchange.readState();
    } catch (error) {
      if (this.task === task)
        this.state.value = {
          ...this.state.peek(),
          loading: false,
          running: false,
          error: errorMessage(error),
        };
    }
  }

  async ask(question: string, action?: SideAction, expectedResponseId?: string): Promise<void> {
    const session = this.options.activeSession.peek();
    const value = question.trim();
    if (!session || !value) return;
    if (this.state.peek().running) {
      this.state.value = { ...this.state.peek(), error: 'A side question is already running.' };
      return;
    }
    this.state.value = {
      ...this.state.peek(),
      sessionId: session.id,
      loading: false,
      running: true,
      draft: '',
      question: value,
      response: '',
      error: '',
    };
    // Explicit notify is pinned when armed, never retargeted at send time.
    const target = action ? expectedResponseId : this.options.currentResponseId();
    await this.exchange(session.id, value, action, target);
  }

  cancel(): void {
    const state = this.state.peek();
    const owner = state.sessionId;
    this.stop(owner, state.running);
    this.state.value = {
      ...state,
      loading: false,
      running: false,
      question: '',
      response: '',
      error: '',
    };
    if (
      this.options.modal.peek() === 'side' &&
      state.history.some((entry) => entry.receipt?.status === 'queued')
    )
      void this.recover(owner);
  }

  close(): void {
    if (this.options.modal.peek() === 'side') this.options.modal.value = '';
    if (this.state.peek().running || this.state.peek().loading) this.cancel();
    else this.dispose();
  }

  dispose(): void {
    clearTimeout(this.task?.pollTimer);
    this.task?.controller.abort();
    this.task = undefined;
  }
}
