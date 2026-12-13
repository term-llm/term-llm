import { effect, untracked } from '@preact/signals';
import type { AppStore } from '../stores/app-store';
import { extensionPost } from './extension-post';

interface TitleSnapshot {
  id: string;
  title: string;
  agent: string;
  projectId: string;
  responseId: string;
}

interface RefreshTitleOptions {
  /** Omit for no time cutoff. An equally long idle gap permits one new turn. */
  lookbackHours?: number;
  /** Context size and cadence are independent; both default to two. */
  maxTurns?: number;
  minNewTurns?: number;
}

/** Only expose saved titles, never a prompt-derived preview or the live session object. */
export function extensionTitles(store: AppStore) {
  return {
    watchTitle(id: string, callback: (snapshot: Readonly<TitleSnapshot> | null) => void) {
      let previous: string | undefined;
      return effect(() => {
        const s = store.sessions.value.find((row) => row.id === id);
        const next =
          s && !s.archived && !s.delegated
            ? Object.freeze({
                id,
                title: s.name || s.generatedShortTitle || '',
                agent: s.agent || '',
                projectId: s.projectId || '',
                responseId:
                  s.origin === 'web' &&
                  s.mode === 'chat' &&
                  !s.parentSessionId &&
                  !s.name &&
                  s.generatedShortTitle &&
                  !s.activeRun &&
                  s.attentionOutcome === 'completed'
                    ? s.attentionResponseId || ''
                    : '',
              })
            : null;
        // This fixed-order projection contains only strings. Don't notify on
        // an unrelated store change (including pinning or activity updates).
        const key = JSON.stringify(next);
        if (key === previous) return;
        previous = key;
        // A broken extension must not interrupt a native session store update.
        untracked(async () => callback(next)).catch(console.error);
      });
    },
    async refreshTitle(
      snapshot: TitleSnapshot | null | undefined,
      { lookbackHours, maxTurns, minNewTurns }: RefreshTitleOptions = {},
    ) {
      if (!snapshot?.responseId || !snapshot.id) return false;
      const { id, responseId, agent, projectId } = snapshot;
      const result = await extensionPost<{ updated: boolean }>(
        store,
        `/v1/sessions/${encodeURIComponent(id)}/title/refresh`,
        {
          response_id: responseId,
          agent,
          project_id: projectId,
          lookback_hours: lookbackHours,
          max_turns: maxTurns,
          min_new_turns: minNewTurns,
        },
      );
      return result.updated;
    },
  };
}
