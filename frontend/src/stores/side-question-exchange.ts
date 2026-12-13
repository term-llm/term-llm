import type { Signal } from '@preact/signals';
import { decodeSSE, responseError } from '../api/client';
import { errorMessage } from '../domain/text';
import type { SideAction, SideQuestionState, SideReceipt } from './store-types';
import { recordValue } from './store-utils';
import type { AppStoreServices } from './app-store-services';
import type { SideQuestionOptions, SideTask } from './side-question-store';

function queued(history: SideQuestionState['history']): number {
  return history.filter((entry) => entry.receipt?.status === 'queued').length;
}

/** Loaded only for /side. One owner spans the POST, history read and receipt polls. */
export class SideExchange {
  constructor(
    private readonly services: AppStoreServices,
    private readonly options: SideQuestionOptions,
    private readonly state: Signal<SideQuestionState>,
    private readonly sessionId: string,
    private readonly task: SideTask,
  ) {}

  private current(): boolean {
    return (
      !this.task.controller.signal.aborted &&
      this.options.activeSessionId.peek() === this.sessionId &&
      this.state.peek().sessionId === this.sessionId
    );
  }

  // Poll receipts and recovered in-flight turns, never a live SSE stream.
  // Keep draft and error state intact during background receipt polls.
  private poll(attempt = 0): void {
    clearTimeout(this.task.pollTimer);
    if (
      attempt >= 60 ||
      !this.current() ||
      this.options.modal.peek() !== 'side' ||
      (!queued(this.state.peek().history) && !this.state.peek().running)
    )
      return;
    this.task.pollTimer = setTimeout(
      () => {
        if (this.options.modal.peek() === 'side' && this.current())
          void this.readState({ attempt: attempt + 1 });
      },
      Math.min(1000 * (attempt + 1), 5000),
    );
  }

  async readState({
    attempt = 0,
    action,
    receipt,
    streamError = '',
    synthetic = '',
  }: {
    attempt?: number;
    action?: SideAction;
    receipt?: SideReceipt;
    streamError?: string;
    synthetic?: string;
  } = {}): Promise<void> {
    try {
      const value = await this.services.endpoints.sideQuestionState(this.sessionId);
      if (!this.current() || (attempt && this.options.modal.peek() !== 'side')) return;
      const state = this.state.peek();
      const history =
        Array.isArray(value.history) && (!receipt || value.history.length)
          ? (value.history as SideQuestionState['history'])
          : state.history;
      const last = history.at(-1);
      if (attempt && !state.running) {
        this.state.value = { ...state, history };
      } else {
        const running = Boolean(value.running);
        // A dropped final frame may still have committed an action. Match the
        // receipt by generation, not just repeated text or history length.
        const confirmed =
          receipt ||
          history.some((entry) => {
            const r = entry.receipt;
            if (!r || entry.question !== state.question || (action && r.action !== action))
              return false;
            if (r.generation) return r.generation === this.task.generation;
            return !state.history.some(
              (old) =>
                old.receipt &&
                (r.session_id
                  ? old.receipt.session_id === r.session_id
                  : old.receipt.steering_id === r.steering_id),
            );
          });
        this.task.generation = running ? Number(value.generation || 0) : 0;
        const error =
          running || confirmed
            ? ''
            : String(
                value.error || streamError || (action ? 'Side action was not confirmed.' : ''),
              );
        // Synthetic replies and failed attempts aren't appended to history.
        const current = running || (!action && (value.synthetic || synthetic));
        const question = error
          ? state.question || value.question
          : value.question || state.question;
        this.state.value = {
          ...state,
          loading: false,
          running,
          question: error || current ? String(question || '') : '',
          response: current ? String(value.response || synthetic) : '',
          error,
          history,
        };
      }
      if (
        last?.receipt?.status === 'started' &&
        last.receipt.session_id !== state.history.at(-1)?.receipt?.session_id
      )
        void this.options.refreshSessions().catch(() => undefined);
      if (queued(history) !== queued(state.history) || (!attempt && !receipt && queued(history)))
        void this.options.refreshSteering();
    } catch (error) {
      if (!this.current() || attempt) return;
      // A failed history read doesn't undo a successful action. Reconcile the
      // affected surface independently, without ever replaying the POST.
      if (!receipt && (action === 'notify' || (!action && streamError)))
        void this.options.refreshSteering();
      if (!receipt && (action === 'start' || (!action && streamError)))
        void this.options.refreshSessions().catch(() => undefined);
      this.state.value = {
        ...this.state.peek(),
        loading: false,
        running: false,
        error: streamError || errorMessage(error),
      };
    } finally {
      this.poll(attempt);
    }
  }

  async send(value: string, action?: SideAction, target?: string): Promise<void> {
    const controller = this.task.controller;
    let rejected = false;
    try {
      const response = await this.services.endpoints.startSideQuestion(
        this.sessionId,
        value,
        action,
        action === 'start' ? undefined : target,
        controller.signal,
      );
      if (!this.current()) return;
      if (!response.ok || !response.body) {
        rejected = !response.ok;
        throw responseError(
          await response.text(),
          response.status,
          `Side question failed (${response.status})`,
        );
      }
      let streamError = 'Side question stream ended before completion.';
      let answer = '';
      let synthetic = '';
      let receipt: SideReceipt | undefined;
      this.task.generation = Number(response.headers.get('x-side-generation') || 0);
      for await (const frame of decodeSSE(response.body, controller.signal)) {
        if (!this.current()) return;
        let event: Record<string, unknown>;
        try {
          event = JSON.parse(frame.data) as Record<string, unknown>;
        } catch {
          continue;
        }
        const eventGeneration = Number(event.generation || 0);
        if (!this.task.generation && eventGeneration) this.task.generation = eventGeneration;
        if (this.task.generation && eventGeneration && eventGeneration !== this.task.generation)
          continue;
        if (event.type === 'text_delta') answer += String(event.text || '');
        else if (event.type === 'attempt_discard') answer = '';
        else if (event.type === 'done' || event.type === 'error') {
          streamError = String(
            event.error || (event.type === 'error' ? event.text || 'Side question failed.' : ''),
          );
          const result = recordValue(event.result);
          receipt = result?.receipt as SideReceipt | undefined;
          if (!action && !receipt && !streamError) {
            answer = String(result?.response || answer);
            if (result?.synthetic) synthetic = answer;
            this.state.value = { ...this.state.peek(), response: answer };
          }
          break;
        }
        if (!action && this.state.peek().response !== answer)
          this.state.value = { ...this.state.peek(), response: answer };
      }
      if (!this.current()) return;
      // Keep the server receipt visible even if the follow-up GET fails. The
      // action result's response is a wire summary, not a second answer.
      if (receipt && !streamError) {
        const state = this.state.peek();
        this.state.value = {
          ...state,
          question: '',
          response: '',
          history: [...state.history, { question: value, response: '', receipt }],
        };
        if (receipt.status === 'started')
          void this.options.refreshSessions().catch(() => undefined);
        if (receipt.status === 'queued') void this.options.refreshSteering();
      }
      await this.readState({ action, receipt, streamError, synthetic });
    } catch (error) {
      if (this.current()) {
        if (!rejected) {
          await this.readState({ action, streamError: errorMessage(error) });
          return;
        }
        this.state.value = {
          ...this.state.peek(),
          loading: false,
          running: false,
          error: errorMessage(error),
        };
        this.poll();
      }
    }
  }
}
