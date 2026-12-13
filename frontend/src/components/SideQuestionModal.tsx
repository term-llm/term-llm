import '../styles/features/side-question-modal.css';
import { memo } from './memo';
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import { Icon } from './Icon';
import { Menu } from './Menu';
import type { SideAction, SideQuestionState, SideReceipt } from '../stores/store-types';
import { Overlay } from './Overlay';
import { Markdown } from './Markdown';

const actions = {
  notify: {
    icon: 'steer',
    name: 'Notify main session',
    short: 'Notify main',
    hint: 'What should main know?',
  },
  start: {
    icon: 'arrow-up-right',
    name: 'Start new session',
    short: 'Start new session',
    hint: 'What should the new session do?',
  },
} as const;
const receipts = {
  queued: ['Queued for main', 'clock', 'pending'],
  delivered: ['Delivered to main', 'check', 'steer'],
  removed: ['Removed before delivery', 'close', ''],
  failed: ['Not delivered', 'alert-circle', 'cancel'],
  started: ['Session started', 'check', 'steer'],
} as const;

function Receipt({ receipt }: { receipt: SideReceipt }) {
  const store = useStore();
  const [label, icon, style] = receipts[receipt.status] ?? receipts.failed;
  const id = receipt.session_id;
  return (
    <div class="side-receipt">
      <span class={`interrupt-badge ${style}`}>
        <Icon class="glyph-icon" name={icon} />
        {label}
      </span>
      {id && receipt.status === 'started' ? (
        <button type="button" class="session-link" onClick={() => void store.openSideSession(id)}>
          {receipt.text}
          <Icon class="glyph-icon" name="arrow-up-right" />
        </button>
      ) : (
        <span>{receipt.text}</span>
      )}
    </div>
  );
}

// Loaded on demand: the side question opens only from an explicit /side.
const SideQuestionHistory = memo(function SideQuestionHistory({
  history,
}: {
  history: SideQuestionState['history'];
}) {
  return (
    <>
      {history.map((entry, index) => (
        <section class="side-question-exchange" key={`${index}-${entry.question}`}>
          <article class="message user">
            <div class="message-body">{entry.question}</div>
          </article>
          <article class="message assistant">
            <div class="message-body">
              {entry.receipt ? (
                <Receipt receipt={entry.receipt} />
              ) : (
                <Markdown value={entry.response} className="markdown-body" />
              )}
            </div>
          </article>
        </section>
      ))}
    </>
  );
});

export function SideQuestion() {
  const store = useStore();
  const state = store.sideQuestion.value;
  const session = store.activeSession.value;
  const transcript = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const stickToBottom = useRef(true);
  const [menu, setMenu] = useState(false);
  const [selection, setSelection] = useState<{ key: SideAction; responseId?: string }>();
  const trigger = useRef<HTMLButtonElement>(null);
  const allowActions = !store.linkedDevicesMode.value;
  const canStart = session?.origin === 'web' && !session.delegated && !session.parentSessionId;
  useLayoutEffect(() => {
    setMenu(false);
    setSelection(undefined);
  }, [state.sessionId, allowActions]);
  const responseId = store.canSteer.value
    ? store.activeProjection.value?.run.responseId || session?.activeResponseId || undefined
    : undefined;
  const action = selection && actions[selection.key];
  const stale =
    selection?.key === 'notify' && (!responseId || responseId !== selection.responseId)
      ? responseId
        ? 'Main changed'
        : 'Main finished'
      : selection?.key === 'start' && !canStart
        ? 'Unavailable'
        : '';
  const choose = (key?: SideAction) => {
    setSelection(key ? { key, responseId: key === 'notify' ? responseId : undefined } : undefined);
    setMenu(false);
    requestAnimationFrame(() => input.current?.focus({ preventScroll: true }));
  };
  const lastReceipt = state.history.at(-1)?.receipt;
  const hasCurrent = Boolean(state.question);
  const hasConversation = state.history.length > 0 || hasCurrent;

  useLayoutEffect(() => {
    const element = transcript.current;
    if (element && stickToBottom.current) element.scrollTop = element.scrollHeight;
  }, [state.history, state.response, state.running, selection]);
  useEffect(() => {
    if (!state.loading && !state.running) input.current?.focus({ preventScroll: true });
  }, [state.loading, state.running]);

  if (!session || state.sessionId !== session.id) return null;

  const submit = () => {
    const question = state.draft.trim();
    if (!question || state.running || state.loading || stale || (selection && !allowActions))
      return;
    setSelection(undefined);
    setMenu(false);
    void store.askSideQuestion(question, selection?.key, selection?.responseId);
  };
  const escape = () => {
    if (menu) setMenu(false);
    else if (selection) choose();
    else if (state.running) store.cancelSideQuestion();
    else if (state.draft) store.setSideQuestionDraft('');
    else store.closeSideQuestion();
  };
  const starters = [
    'Summarise what we decided',
    "What's still unresolved?",
    'Explain the last change',
  ];

  return (
    <Overlay
      title="Side question"
      wide
      className="side-question-modal"
      onClose={() => store.closeSideQuestion()}
      onEscape={escape}
    >
      <div
        class={`side-question-transcript ${hasConversation ? '' : 'empty'}`}
        ref={transcript}
        onScroll={(event) => {
          const element = event.currentTarget;
          stickToBottom.current =
            element.scrollHeight - element.scrollTop - element.clientHeight < 96;
        }}
      >
        {state.loading && !hasConversation && (
          <div class="side-question-loading" role="status">
            <span class="side-question-loading-dot" />
            Loading side questions…
          </div>
        )}
        {!state.loading && !hasConversation && (
          <div class="side-question-empty">
            <div class="side-question-empty-mark" aria-hidden="true">
              <Icon class="glyph-icon" name="arrow-up-right" />
            </div>
            <h3>Ask about this conversation</h3>
            <p>
              {allowActions
                ? 'Ask privately, or use + to notify main or start a new session.'
                : 'Answers use the transcript as context but are never added to it.'}
            </p>
            <div class="side-question-starters" aria-label="Suggested side questions">
              {starters.map((starter) => (
                <button
                  type="button"
                  key={starter}
                  onClick={() => {
                    store.setSideQuestionDraft(starter);
                    requestAnimationFrame(() => input.current?.focus());
                  }}
                >
                  {starter}
                </button>
              ))}
            </div>
          </div>
        )}
        <SideQuestionHistory history={state.history} />
        {hasCurrent && (
          <section class="side-question-exchange side-question-current">
            <article class="message user">
              <div class="message-body">{state.question}</div>
            </article>
            {(state.response || state.running) && (
              <article class="message assistant" aria-busy={state.running}>
                <div class="message-body">
                  {state.response ? (
                    <Markdown
                      value={state.response}
                      streaming={state.running}
                      className="markdown-body"
                    />
                  ) : (
                    <span class="side-question-thinking">
                      Thinking<span aria-hidden="true">…</span>
                    </span>
                  )}
                </div>
              </article>
            )}
          </section>
        )}
      </div>

      {state.error && (
        <div class="side-question-error" role="alert">
          <span>{state.error}</span>
          {state.question && !state.running && !state.draft && (
            <button
              type="button"
              onClick={() => {
                store.setSideQuestionDraft(state.question);
                input.current?.focus();
              }}
            >
              Edit message
            </button>
          )}
        </div>
      )}

      <div class="side-question-status" role="status" aria-live="polite" aria-atomic="true">
        {state.loading
          ? 'Loading side questions…'
          : state.running
            ? 'Answering side question…'
            : stale
              ? `${stale}. Clear the action to continue.`
              : lastReceipt
                ? receipts[lastReceipt.status]?.[0]
                : ''}
      </div>

      {state.running ? (
        <button class="side-question-stop" type="button" onClick={() => store.cancelSideQuestion()}>
          <span aria-hidden="true" />
          Stop answering
        </button>
      ) : (
        <form
          class="side-question-composer"
          onKeyDown={(event) => {
            // The menu already handled Escape; don't also dismiss the dialog.
            if (event.key === 'Escape' && event.defaultPrevented) event.stopPropagation();
          }}
          data-tool={selection?.key}
          data-private={!allowActions || undefined}
          onSubmit={(event) => {
            event.preventDefault();
            submit();
          }}
        >
          {allowActions &&
            (!action ? (
              <>
                <button
                  class="composer-icon-btn"
                  ref={trigger}
                  type="button"
                  aria-label="Side actions"
                  title="Side actions"
                  aria-expanded={menu}
                  aria-controls={menu ? 'sideActions' : undefined}
                  aria-haspopup="menu"
                  disabled={state.loading}
                  onClick={() => setMenu(!menu)}
                >
                  <Icon name="add" />
                </button>
                <Menu
                  className="composer-add-menu"
                  id="sideActions"
                  label="Side actions"
                  open={menu}
                  onClose={() => setMenu(false)}
                  triggerRef={trigger}
                >
                  {(['notify', 'start'] as const).map((key) => {
                    const unavailable =
                      key === 'notify'
                        ? !responseId && 'Main isn’t running'
                        : !canStart && 'Top-level web chats only';
                    return (
                      <button
                        key={key}
                        type="button"
                        role="menuitem"
                        disabled={Boolean(unavailable)}
                        title={unavailable || undefined}
                        onClick={() => choose(key)}
                      >
                        <span class="composer-add-menu-icon">
                          <Icon name={actions[key].icon} />
                        </span>
                        <span>
                          {actions[key].name}
                          {unavailable && <small>{unavailable}</small>}
                        </span>
                      </button>
                    );
                  })}
                </Menu>
              </>
            ) : (
              <span class="side-target" data-stale={stale || undefined}>
                <Icon name={action.icon} />
                {stale || action.short}
                <button
                  type="button"
                  aria-label={`Clear ${action.name}`}
                  title="Clear action and keep your text (Esc)"
                  onClick={() => choose()}
                >
                  <Icon name="close" />
                </button>
              </span>
            ))}
          <label class="visually-hidden" for="sideQuestionInput">
            {action?.name ?? 'Ask a side question'}
          </label>
          <input
            ref={input}
            id="sideQuestionInput"
            autoFocus
            autoComplete="off"
            value={state.draft}
            placeholder={action?.hint ?? 'Ask about this conversation…'}
            onKeyDown={(event) => {
              if (
                selection &&
                event.key === 'Backspace' &&
                !event.isComposing &&
                !event.currentTarget.value
              )
                choose();
            }}
            disabled={state.loading}
            onInput={(event) => store.setSideQuestionDraft(event.currentTarget.value)}
          />
          <button
            class="side-question-send"
            type="submit"
            aria-label={action?.name ?? 'Send side question'}
            disabled={state.loading || Boolean(stale) || !state.draft.trim()}
          >
            <Icon name={action?.icon ?? 'send'} />
          </button>
        </form>
      )}
    </Overlay>
  );
}
