import '../styles/features/steering-queue.css';
import { useState } from 'preact/hooks';
import { PendingAuthor } from './AuthorByline';
import { useStore } from '../app/context';
import { rushActive, type UnsentSteering, type UnsentSteeringContent } from '../domain/steering';

export function SteeringQueuePreview({ selectedSteering }: { selectedSteering: string | null }) {
  const store = useStore();
  const sessionId = store.activeSessionId.value;
  const pending = store.steering.value.filter((entry) => entry.sessionId === sessionId);
  const unsent = store.runEngine.unsentSteering.value[sessionId] || [];
  const stopping = Boolean(store.runEngine.stops.value[sessionId]);
  if (!pending.some((entry) => entry.id === selectedSteering)) selectedSteering = null;
  const activeRush = store.activeRush.value;
  const transitioning = rushActive(activeRush);
  const accepted = pending.filter((entry) => entry.state === 'pending');
  const canRush = store.runEngine.canRush.value;
  return (
    <>
      {unsent.length > 0 && (
        <section class="pending-steering-banner" aria-label="Unsent steering">
          <div class="steering-queue-footer">Unsent steering — not queued for delivery</div>
          {unsent.map((entry) => (
            <UnsentRow key={`${sessionId}:${entry.id}`} sessionId={sessionId} entry={entry} />
          ))}
        </section>
      )}
      {pending.length > 0 && (
        <div
          class="pending-steering pending-steering-banner"
          role="list"
          aria-label="Pending messages"
        >
          {pending.map((entry) => (
            <div
              class={`pending-steering-row ${entry.state} ${selectedSteering === entry.id ? 'selected' : ''}`}
              role="listitem"
              key={entry.id}
            >
              <span class="pending-steering-icon" aria-hidden="true">
                …
              </span>
              <PendingAuthor author={entry.author} />
              <span class="pending-steering-text">{entry.content}</span>
              <span class="pending-steering-label">
                ({entry.state === 'unconfirmed' ? 'delivery unconfirmed' : entry.state})
              </span>
              {entry.state !== 'committed' && (
                <div class="steering-actions">
                  {canRush && entry.id === accepted.at(-1)?.id && (
                    <button
                      class="pending-steering-action"
                      type="button"
                      onClick={() => void store.rush()}
                    >
                      {accepted.length > 1 ? 'Steer all now' : 'Steer now'}
                    </button>
                  )}
                  <button
                    class="pending-steering-action"
                    type="button"
                    disabled={transitioning || stopping || entry.state === 'removing'}
                    aria-label={`Remove pending steering: ${entry.content}`}
                    onClick={() => void store.cancelSteering(entry.id)}
                  >
                    Remove
                  </button>
                </div>
              )}
            </div>
          ))}
        </div>
      )}
      {transitioning && !stopping && (
        <div class="steering-queue-footer" role="status" aria-live="polite">
          {activeRush?.status === 'starting' ? 'Starting steered run…' : 'Interrupting…'}
        </div>
      )}
    </>
  );
}

function UnsentRow({ sessionId, entry }: { sessionId: string; entry: UnsentSteering }) {
  const store = useStore();
  const [recovered, setRecovered] = useState<UnsentSteeringContent | null>(null);
  const [busy, setBusy] = useState(false);
  const saved = store.pendingIntents.value[sessionId]?.find(
    (intent) => intent.clientMessageId === entry.id,
  );
  const label = entry.text || entry.attachment_summary || 'Steering message';
  const runAction = async (action: () => Promise<void>) => {
    setBusy(true);
    try {
      await action();
    } catch (error) {
      store.toast(error, 'error');
    } finally {
      setBusy(false);
    }
  };
  return (
    <div class="pending-steering-row">
      <span class="unsent-steering-text">{recovered?.text || label}</span>
      {entry.attachment_summary && entry.text && <span>{entry.attachment_summary}</span>}
      {saved ? (
        <span role="status">Recovery send unconfirmed</span>
      ) : recovered ? (
        <>
          <button
            class="pending-steering-action"
            type="button"
            disabled={
              busy ||
              store.runActive.value ||
              store.sendBlocked.value ||
              store.liveStore.active.value
            }
            onClick={() =>
              store.activeSessionId.peek() === sessionId &&
              void runAction(() =>
                store.send({
                  recoveredSteeringId: entry.id,
                  inputText: recovered.content.length ? '' : recovered.text,
                  displayContent: recovered.text || label,
                  contentParts: recovered.content,
                  preserveComposer: true,
                }),
              )
            }
          >
            Send recovered
          </button>
          <button
            class="pending-steering-action"
            type="button"
            disabled={busy}
            onClick={() => setRecovered(null)}
          >
            Close preview
          </button>
        </>
      ) : (
        <button
          class="pending-steering-action"
          type="button"
          disabled={busy}
          onClick={() =>
            void runAction(async () => {
              const recovered = await store.endpoints.recoverUnsent(sessionId, entry.id);
              if (typeof recovered.text !== 'string' || !Array.isArray(recovered.content))
                throw new Error('The server did not return recoverable steering content.');
              if (store.activeSessionId.peek() === sessionId) setRecovered(recovered);
            })
          }
        >
          Recover
        </button>
      )}
      <button
        class="pending-steering-action"
        type="button"
        disabled={busy}
        aria-label={`Discard unsent steering: ${label}`}
        onClick={() => void runAction(() => store.runEngine.discardUnsent(sessionId, entry.id))}
      >
        Discard
      </button>
    </div>
  );
}
