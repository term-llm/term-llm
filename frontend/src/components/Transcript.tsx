import { Fragment } from 'preact';
import { forkEdge, forkPlacement } from '../domain/fork';
import { ForkDivider, PathNoteCard, PathNotesPending } from './PathNotesLoader';
import { AuthorByline } from './AuthorByline';
import { thinkingTranscript } from '../domain/thinking-transcript';
import { ThoughtRow } from './ThoughtRow';
import { relativeTime } from '../domain/time';
import { createTranscriptIndexes } from '../domain/transcript-indexes';
import { createMessageMediaResolvers } from '../domain/media-resolvers';
import { computed, signal, type ReadonlySignal } from '@preact/signals';
import { memo } from './memo';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'preact/hooks';
import type { Attachment, Message, ToolCall } from '../domain/types';
import {
  parseAskUserQuestions,
  toolResultPresentation,
  windowTranscript,
} from '../domain/transcript';
import {
  createScriptIndex,
  isCodeModeTool,
  isScriptTool,
  scriptTitle,
  type ScriptRow,
} from '../domain/code-mode';
import { displayLabel } from '../domain/display-label';
import { useStore } from '../app/context';
import { Markdown } from './Markdown';
import { AudioMedia } from './AudioMedia';
import { useAttachmentPreview } from './useAttachmentPreview';
import {
  bindTranscriptMedia,
  canMarkMedia,
  editingInlineMedia,
  gallerySource,
  isMarkableMediaURL,
  mediaWindowLimit,
  mountToolImageMarkup,
  openMediaGallery,
  publishedMediaURL,
} from './transcript-media';
import { lazyComponent } from './lazyComponent';
import { Icon, type IconName } from './Icon';
import { CompactionDivider, LazyCompactionStatus, LazyHistoryTooLarge } from './CompactionDivider';
import { HISTORY_TOO_LARGE } from '../domain/compaction';
import { formatAttachmentSize } from '../domain/attachments';
import { copyText } from '../platform/clipboard';
import { rebaseHubAssetURL } from '../app/config';
import type { MarkdownMediaResolver } from '../domain/markdown';
import { responseActivity } from '../domain/activity';
import {
  agentLifecycleTools,
  soleSubagentTarget,
  subagentTargets,
  subagentTitles,
  type SubagentTarget,
} from '../domain/subagent-targets';
import { SubagentLink } from './SubagentLinks';
import type { AppStore } from '../stores/app-store';
import {
  TRANSCRIPT_SCROLL_TO_DURABLE_EVENT,
  TRANSCRIPT_SCROLL_TO_TAIL_EVENT,
} from './transcript-scroll';
import { formatElapsedDuration, subscribeElapsedClock } from '../platform/elapsed-clock';
import type { ComponentChildren } from 'preact';
import type { CoreVoiceInput } from '../api/generated/types';

// Draft-only controls do not belong in the eager transcript payload.
export const NewChatControls = lazyComponent(() =>
  import('./NewChatControls')
    .then((module) => module.NewChatControls)
    .catch(() => () => (
      <div class="new-chat-pickers" role="alert">
        <button class="btn" type="button" onClick={() => window.location.reload()}>
          Reload chat controls
        </button>
      </div>
    )),
);

// Keep inspection-only UI off the eager transcript path.
export const ToolDetails = lazyComponent(() =>
  import('./ToolDetails')
    .then((module) => module.ToolDetails)
    .catch(() => () => <p role="alert">Tool details could not be loaded. Reload to try again.</p>),
);

// Keep voice receipt formatting and playback off the eager transcript path.
const VoiceInputReceipt = lazyComponent<{ input: CoreVoiceInput }>(() =>
  import('./VoiceInputReceipt').then((module) => module.VoiceInputReceipt).catch(() => () => null),
);

function toolSummary(tool: ToolCall): string {
  if (tool.name === 'ask_user') {
    const questions = parseAskUserQuestions(tool.arguments || '');
    if (questions?.length) {
      const first = questions[0].question.replace(/\s+/g, ' ');
      return questions.length > 1 ? `${questions.length} questions · ${first}` : first;
    }
    if (tool.status === 'running' && !tool.argumentsFinalized) return 'Receiving questions…';
  }
  let args: Record<string, unknown> = {};
  try {
    args = JSON.parse(tool.arguments || '{}') as Record<string, unknown>;
  } catch {
    return tool.arguments || '';
  }
  const preferred: Record<string, string[]> = {
    read_file: ['path'],
    write_file: ['path'],
    edit_file: ['path'],
    glob: ['pattern', 'path'],
    grep: ['pattern', 'path'],
    shell: ['description', 'command'],
    web_search: ['query'],
    read_url: ['url'],
    image_generate: ['prompt', 'size', 'quality'],
  };
  const keys = preferred[tool.name] || Object.keys(args);
  return keys
    .filter((key) => args[key] !== '' && args[key] != null)
    .slice(0, 10)
    .map(
      (key) =>
        `${key}: ${typeof args[key] === 'object' ? JSON.stringify(args[key]) : String(args[key])}`,
    )
    .join('\n');
}
function isAgentTool(name: string): boolean {
  return agentLifecycleTools.has(name) || name === 'queue_agent' || name === 'wait_for_jobs';
}

function toolIcon(name: string): IconName {
  const key = name.toLowerCase();
  // MCP tools are named server__tool (the browser's own, webmcp__tool).
  if (key.includes('__')) return 'plug';
  if (isCodeModeTool(key)) return 'code';
  if (isAgentTool(key) || key === 'list_agents') return 'bot';
  return (
    (
      {
        shell: 'terminal',
        bash: 'terminal',
        read_file: 'file-text',
        write_file: 'file-pen',
        edit_file: 'file-pen',
        web_search: 'search',
        grep: 'text-search',
        glob: 'folder-search',
        read_url: 'globe',
        image_generate: 'image',
        ask_user: 'message-circle-question',
      } as Record<string, IconName>
    )[key] || 'wrench'
  );
}
function formatUsage(message: Message): string {
  const usage = message.usage || {};
  const details =
    usage.input_tokens_details && typeof usage.input_tokens_details === 'object'
      ? (usage.input_tokens_details as Record<string, unknown>)
      : {};
  return `${Number(usage.input_tokens || 0).toLocaleString()} in · ${Number(usage.output_tokens || 0).toLocaleString()} out · ${Number(details.cached_tokens || usage.cached_input_tokens || 0).toLocaleString()} cached`;
}

function toolTimerMinimumMs(name: string): number | undefined {
  const key = name.toLowerCase();
  if (key === 'shell') return 2_000;
  if (isCodeModeTool(key) || agentLifecycleTools.has(key) || key === 'wait_for_jobs') return 1_000;
}

// A receipt can describe a child or cell that's still running. Time only the
// invocation. For a group, report the longest timed call, not a sum that would
// double-count parallel tools or a span that would include gaps between calls.
function completedToolDuration(tools: ToolCall[]): string {
  let longest = 0;
  for (const tool of tools) {
    const minimumMs = toolTimerMinimumMs(tool.name);
    if (!minimumMs || tool.status === 'running') continue;
    const ms =
      tool.durationMs ?? (tool.startedAt && tool.endedAt ? tool.endedAt - tool.startedAt : 0);
    if (Number.isFinite(ms) && ms >= minimumMs) longest = Math.max(longest, ms);
  }
  return longest ? formatElapsedDuration(longest) : '';
}

// A group times its oldest outstanding call only if every running tool is timed.
function runningToolStatus(tools: ToolCall[], active = true) {
  let startedAt = Infinity;
  let minimumMs = Infinity;
  for (const tool of tools) {
    const minimum = toolTimerMinimumMs(tool.name);
    if (!minimum || !tool.startedAt) return 'running…';
    startedAt = Math.min(startedAt, tool.startedAt);
    minimumMs = Math.min(minimumMs, minimum);
  }
  return <ElapsedDuration startedAt={startedAt} minimumMs={minimumMs} active={active} />;
}

function ElapsedDuration({
  startedAt,
  active,
  minimumMs,
}: {
  startedAt: number;
  active: boolean;
  minimumMs: number;
}) {
  const label = useRef<HTMLSpanElement>(null);
  const elapsed = useCallback(() => {
    const ms = Date.now() - startedAt;
    return ms >= minimumMs ? formatElapsedDuration(ms) : '';
  }, [minimumMs, startedAt]);
  useLayoutEffect(() => {
    const update = () => {
      if (label.current) label.current.textContent = elapsed();
    };
    update();
    return active ? subscribeElapsedClock(update) : undefined;
  }, [active, elapsed]);
  return (
    <span class="tool-elapsed" ref={label} aria-hidden="true">
      {elapsed()}
    </span>
  );
}

export function OrderedToolOutput({ tool }: { tool: ToolCall }) {
  if (!tool.contentParts?.length) return <ToolImages tool={tool} />;
  return (
    <div class="tool-ordered-output">
      {tool.contentParts.map((part, index) =>
        part.type === 'image' && part.url ? (
          <ToolImages key={index} tool={tool} images={[part.url]} />
        ) : part.type === 'text' ? (
          <pre class="tool-result" key={index}>
            <code>{part.text}</code>
          </pre>
        ) : null,
      )}
    </div>
  );
}

function ToolImages({
  tool,
  images = tool.images,
  label,
}: {
  tool: ToolCall;
  images?: string[];
  label?: string;
}) {
  const store = useStore();
  const canMark = canMarkMedia(store);
  if (!images?.length) return null;
  return (
    <div class="tool-legacy-images">
      {images.map((raw) => {
        const src = rebaseHubAssetURL(store.config, raw);
        const name = label || `${tool.name} output`;
        const markable = tool.status === 'done' && isMarkableMediaURL(src);
        return (
          <span
            class="frame-markup-media"
            key={src}
            ref={(node) => mountToolImageMarkup(store, node, name, canMark && markable)}
          >
            <button
              class="message-image-button"
              type="button"
              ref={(node) => gallerySource(node, src, 'image', name, markable)}
              onClick={() => openMediaGallery(store, src, 'image')}
            >
              <img src={src} alt={name} loading="lazy" />
            </button>
          </span>
        );
      })}
    </div>
  );
}

const progressPhaseLabels: Record<string, string> = {
  starting: 'Starting',
  thinking: 'Thinking',
  running_tools: 'Running tools',
  responding: 'Responding',
  compacting: 'Compacting',
  queued: 'Queued',
  waiting: 'Waiting',
};

const progressToolLabels: Record<string, string> = {
  grep: 'Searching code',
  glob: 'Searching code',
  read_file: 'Reading files',
  shell: 'Running shell',
  web_search: 'Searching the web',
  edit_file: 'Editing files',
  write_file: 'Editing files',
  spawn_agent: 'Delegating work',
};

const SUBAGENT_QUIET_MS = 15_000;

function SubagentQuietPeriod({
  lastActivityAt,
  running,
  active,
  interrupted,
}: {
  lastActivityAt?: number;
  running: boolean;
  active: boolean;
  interrupted: boolean;
}) {
  const label = useRef<HTMLSpanElement>(null);
  const status = useCallback(() => {
    if (!running) return '';
    if (interrupted) return 'updates interrupted';
    if (!lastActivityAt) return '';
    const quietMs = Math.max(0, Date.now() - lastActivityAt);
    return quietMs >= SUBAGENT_QUIET_MS ? `quiet for ${formatElapsedDuration(quietMs)}` : '';
  }, [interrupted, lastActivityAt, running]);
  useLayoutEffect(() => {
    const update = () => {
      if (label.current) label.current.textContent = status();
    };
    update();
    return running && active && !interrupted && lastActivityAt
      ? subscribeElapsedClock(update)
      : undefined;
  }, [active, interrupted, lastActivityAt, running, status]);
  if (!running || (!lastActivityAt && !interrupted)) return null;
  return (
    <span class="tool-progress-quiet" ref={label}>
      {status()}
    </span>
  );
}

function subagentChildTargets(store: AppStore, tool: ToolCall): SubagentTarget[] {
  return subagentTargets(tool, store.childSessionStore.children.value, store.activeSessionId.value);
}

/** Spawn titles told apart across one group, keyed by call ID. */
function groupSpawnTitles(store: AppStore, tools: ToolCall[]): Map<string, string> {
  const spawns = tools.flatMap((tool) => {
    const target =
      tool.name.toLowerCase() === 'spawn_agent' && subagentChildTargets(store, tool)[0];
    return target ? [{ id: tool.id, target }] : [];
  });
  const titles = subagentTitles(spawns.map((spawn) => spawn.target));
  return new Map(spawns.map((spawn, index) => [spawn.id, titles[index]]));
}

function countLabel(count: number, noun: string): string {
  return count ? `${count} ${noun}${count === 1 ? '' : 's'}` : '';
}

/** Only assignments, counts and recognized modes belong in a closed agent row. */
function agentToolSummary(tool: ToolCall, targets: SubagentTarget[]): string {
  const name = tool.name.toLowerCase();
  if (name !== 'wait_agent' && name !== 'wait_for_jobs' && name !== 'queue_agent') {
    return subagentTitles(targets).join(', ');
  }
  let args: Record<string, unknown> | undefined;
  try {
    args = JSON.parse(tool.arguments || '{}');
  } catch {
    // Streaming or malformed arguments: only use targets already resolved.
  }
  if (name === 'queue_agent') return displayLabel(args?.label) || displayLabel(args?.agent_name);
  if (name === 'wait_for_jobs') {
    const runs = Array.isArray(args?.run_ids) ? args.run_ids.length : 0;
    const jobs = Array.isArray(args?.job_ids) ? args.job_ids.length : 0;
    return countLabel(runs + jobs, 'job');
  }
  const count = Array.isArray(args?.agent_ids) ? args.agent_ids.length : 0;
  const mode =
    args?.mode === 'peek' ? 'Status only' : args?.mode === 'watch' ? 'Completion watch' : '';
  return [countLabel(Math.max(count, targets.length), 'subagent'), mode]
    .filter(Boolean)
    .join(' · ');
}

function subagentActivity(tool: ToolCall): string {
  const progress = tool.subagentProgress;
  if (progress && ['completed', 'failed', 'cancelled'].includes(progress.state)) return '';
  if (progress?.currentTool) {
    const current = progress.currentTool.toLowerCase();
    return progressToolLabels[current] || progress.currentTool;
  }
  if (progress?.phase && progressPhaseLabels[progress.phase])
    return progressPhaseLabels[progress.phase];
  if (tool.status !== 'running') return '';
  const name = tool.name.toLowerCase();
  if (name === 'spawn_agent') return progressToolLabels.spawn_agent;
  return '';
}

function SubagentProgressLine({
  tool,
  tickElapsed,
  target,
  summary,
}: {
  tool: ToolCall;
  tickElapsed: boolean;
  target?: SubagentTarget;
  summary?: string;
}) {
  const store = useStore();
  const name = tool.name.toLowerCase();
  if (name === 'queue_agent') {
    return tool.status === 'done' && tool.resultStatus !== 'error' ? (
      <div class="tool-progress">queued as detached job</div>
    ) : null;
  }
  if (!agentLifecycleTools.has(name) && name !== 'wait_for_jobs') return null;
  const progress = tool.subagentProgress;
  const parts: string[] = [];
  if (name === 'spawn_agent') {
    const heading = summary?.split(' · ');
    for (const value of [target?.agentName, target?.model]) {
      if (value && !heading?.includes(value) && !parts.includes(value)) parts.push(value);
    }
  }
  const activity = subagentActivity(tool);
  if (activity) parts.push(activity);
  if (progress?.callsStarted) {
    const count = `${progress.callsStarted.toLocaleString()}${progress.callsTruncated ? '+' : ''}`;
    parts.push(`${count} tool ${progress.callsStarted === 1 ? 'call' : 'calls'}`);
  }
  if (progress && progress.callsActive > 0) parts.push(`${progress.callsActive} active`);
  if (name === 'wait_for_jobs') parts.push('jobs keep running if stopped');
  const running =
    tool.status === 'running' &&
    (!progress || !['completed', 'failed', 'cancelled'].includes(progress.state));
  const interrupted = running && store.runLivenessUnknown.value;
  if (!parts.length && !(running && (progress?.lastActivityAt || interrupted))) return null;
  return (
    <div class="tool-progress">
      {parts.length > 0 && <span>{parts.join(' · ')}</span>}
      <SubagentQuietPeriod
        lastActivityAt={progress?.lastActivityAt}
        running={running}
        active={tickElapsed}
        interrupted={interrupted}
      />
    </div>
  );
}

const Tool = memo(function Tool({
  tool,
  expanded: controlledExpanded,
  onToggle,
  tickElapsed = true,
  resolveMedia,
  spawnTitle,
  scriptLabel = '',
  pendingCellId,
  nestedTools,
}: {
  tool: ToolCall;
  spawnTitle?: string;
  scriptLabel?: string;
  pendingCellId?: string;
  nestedTools?: ToolCall[];
  expanded?: boolean;
  onToggle?: () => void;
  tickElapsed?: boolean;
  resolveMedia?: MarkdownMediaResolver;
}) {
  const store = useStore();
  const { codeMode, receipt, failed, displayTool, outputInDetails, textResult, hasDetailsResult } =
    toolResultPresentation(tool);
  // Subscribe to the resolved string only: a new roster snapshot with the same label is a no-op.
  const rosterLabel = useMemo(
    () =>
      pendingCellId &&
      computed(() => {
        const snapshot = store.childSessionStore.activity.value;
        return snapshot?.session_id === store.activeSession.value?.id
          ? displayLabel(snapshot?.cells?.find((cell) => cell.cell_id === pendingCellId)?.label)
          : '';
      }),
    [pendingCellId, store],
  );
  const script = isScriptTool(tool.name)
    ? scriptTitle(tool, (rosterLabel && rosterLabel.value) || scriptLabel, receipt?.envelope)
    : null;
  const stopped = tool.status === 'cancelled';
  const unconfirmed = tool.status === 'unconfirmed';
  const [localExpanded, setLocalExpanded] = useState(store.thinking.detailsExpanded.value);
  const detailsEpoch = store.thinking.detailsEpoch.value;
  useEffect(() => setLocalExpanded(store.thinking.detailsExpanded.peek()), [store, detailsEpoch]);
  const expanded = controlledExpanded ?? localExpanded;
  const name = tool.name.toLowerCase();
  const agentTool = isAgentTool(name);
  const lifecycle = agentLifecycleTools.has(name);
  const targets = lifecycle ? subagentChildTargets(store, tool) : [];
  // Only a call naming exactly one resolved child opens it from the row itself.
  const rowTarget = soleSubagentTarget(tool, targets);
  const summary = codeMode
    ? script?.summary
    : (spawnTitle ?? (agentTool ? agentToolSummary(tool, targets) : toolSummary(tool))).split(
        '\n',
      )[0];
  const agentDetailsResult =
    agentTool && Boolean(displayTool.contentParts?.length || displayTool.images?.length);
  const failureReason = failed
    ? String(displayTool.result || tool.subagent?.error || '').trim()
    : '';
  const duration = completedToolDuration([tool]);
  // An observation of a live cell belongs to the summary, not a second clock.
  const observedLive = tool.status === 'done' && !failed && script?.observedLive;
  const transportStatus =
    tool.status === 'running' ? (
      runningToolStatus([tool], tickElapsed)
    ) : observedLive ? (
      <Icon class="glyph-icon" name="clock" />
    ) : failed ? (
      <>
        <Icon class="glyph-icon" name="close" />
        <span class="visually-hidden">Failed</span>
      </>
    ) : unconfirmed ? (
      'Unconfirmed'
    ) : stopped ? (
      'stopped'
    ) : (
      <>
        <Icon class="glyph-icon" name="check" />
        <span class="visually-hidden">Complete</span>
      </>
    );
  const statusLabel = observedLive
    ? undefined // The summary already describes the historical observation.
    : failed
      ? 'Failed'
      : unconfirmed
        ? 'Unconfirmed'
        : stopped
          ? 'Stopped'
          : tool.status === 'done'
            ? 'Complete'
            : 'Running';
  const statusTone = failed ? 'error' : tool.status === 'done' && !observedLive ? 'done' : '';
  if (suppressedTool(tool)) return null;
  const toggle = (
    <button
      class="tool-toggle"
      type="button"
      aria-expanded={expanded}
      onClick={onToggle || (() => setLocalExpanded((value) => !value))}
    >
      <span class="tool-name">{tool.name}</span>
      {summary && (
        <span class="tool-summary" title={script || agentTool ? summary : undefined}>
          {script ? <bdi>{summary}</bdi> : summary}
        </span>
      )}
      <span
        class={`tool-status ${statusTone}`}
        aria-label={statusLabel}
        title={
          unconfirmed
            ? 'No result recorded. Check whether the action took effect before retrying.'
            : undefined
        }
      >
        {duration && (
          <>
            <span class="tool-elapsed" aria-hidden="true">
              {duration}
            </span>{' '}
          </>
        )}
        {transportStatus}
      </span>
    </button>
  );
  return (
    <article class={`message tool tool-${tool.status}`} data-tool-id={tool.id}>
      <div class="tool-card">
        {/* The shortcut is the toggle's sibling, so the row keeps one stable
            toggle while provenance arrives and never nests buttons. */}
        {lifecycle ? (
          <div class="tool-row">
            {toggle}
            {rowTarget && (
              <SubagentLink
                title={spawnTitle ?? subagentTitles(targets)[0]}
                sessionId={rowTarget.sessionId}
                iconOnly
              />
            )}
          </div>
        ) : (
          toggle
        )}
        {!outputInDetails && !agentTool && <OrderedToolOutput tool={tool} />}
        {expanded && (
          <div class="tool-details">
            {agentTool && (
              <SubagentProgressLine
                tool={tool}
                tickElapsed={tickElapsed}
                target={targets[0]}
                summary={summary}
              />
            )}
            <ToolDetails
              tool={tool}
              codeMode={codeMode}
              cellId={script?.id}
              targets={targets}
              rowSessionId={rowTarget?.sessionId}
              resolveMedia={resolveMedia}
              failureReason={failureReason}
              textResult={textResult}
              media={
                tool.name === 'show_media' &&
                tool.media?.map(({ reference }) => {
                  const media = reference && resolveMedia?.(reference);
                  return media && media.type === 'image' ? (
                    <ToolImages
                      key={reference}
                      tool={tool}
                      images={[media.url]}
                      label={media.caption || media.name}
                    />
                  ) : null;
                })
              }
              result={
                (hasDetailsResult || agentDetailsResult) && <OrderedToolOutput tool={displayTool} />
              }
            />
            {nestedTools?.map((child) => (
              <Tool
                key={child.id}
                tool={child}
                resolveMedia={resolveMedia}
                tickElapsed={tickElapsed}
              />
            ))}
          </div>
        )}
      </div>
    </article>
  );
});

function suppressedTool(tool: ToolCall): boolean {
  return tool.name === 'update_plan' && tool.status === 'done' && tool.resultStatus !== 'error';
}

function ToolGroup({
  tools,
  resolveMedia,
  scripts,
}: {
  tools: ToolCall[];
  resolveMedia: MarkdownMediaResolver;
  scripts?: ScriptRow;
}) {
  const visible = tools.filter((tool) => !tool.parentToolCallId && !suppressedTool(tool));
  const store = useStore();
  const [expanded, setExpanded] = useState(store.thinking.detailsExpanded.value);
  const detailsEpoch = store.thinking.detailsEpoch.value;
  useEffect(() => setExpanded(store.thinking.detailsExpanded.peek()), [store, detailsEpoch]);
  const [visited, setVisited] = useState(false);
  const toggle = useCallback(() => {
    setVisited(true);
    setExpanded((value) => !value);
  }, []);
  if (!visible.length) return null;
  const single = visible.length === 1;
  const spawnTitles =
    !single && (expanded || visited) ? groupSpawnTitles(store, visible) : undefined;
  const renderTool = (tool: ToolCall) => {
    const script = scripts?.get(tool);
    return (
      <Tool
        tool={tool}
        resolveMedia={resolveMedia}
        expanded={single ? expanded : undefined}
        onToggle={single ? toggle : undefined}
        tickElapsed={single || expanded}
        spawnTitle={spawnTitles?.get(tool.id)}
        scriptLabel={script?.label}
        pendingCellId={script?.pendingCellId}
        nestedTools={script?.children}
      />
    );
  };
  if (single) return renderTool(visible[0]);
  const names = [...new Set(visible.map((tool) => tool.name))];
  const runningTools = visible.filter((tool) => tool.status === 'running');
  const running = runningTools.length > 0;
  const stopped = !running && visible.some((tool) => tool.status === 'cancelled');
  const duration = running ? '' : completedToolDuration(visible);
  const unconfirmed = visible.some((tool) => tool.status === 'unconfirmed');
  const status = running
    ? 'Running'
    : unconfirmed
      ? 'Unconfirmed'
      : stopped
        ? 'Stopped'
        : 'Complete';
  return (
    <article class="tool-group-card">
      <button class="tool-group-toggle" type="button" aria-expanded={expanded} onClick={toggle}>
        <span class="tool-arrow">
          <Icon name="chevron-right" />
        </span>
        <span class="tool-group-summary">
          {visible.length} tool calls · {names.slice(0, 3).join(', ')}
          {names.length > 3 ? '…' : ''}
        </span>
        <span
          class={`tool-status ${running || stopped || unconfirmed ? '' : 'done'}`}
          aria-label={duration ? `${status}, longest timed call ${duration}` : status}
        >
          {duration && (
            <>
              <span class="tool-elapsed" title="Longest timed call" aria-hidden="true">
                {duration}
              </span>{' '}
            </>
          )}
          {running ? (
            runningToolStatus(runningTools)
          ) : unconfirmed ? (
            'Unconfirmed'
          ) : stopped ? (
            'stopped'
          ) : (
            <>
              <Icon class="glyph-icon" name="check" />
              <span class="visually-hidden">Complete</span>
            </>
          )}
        </span>
      </button>
      <div class="tool-group-details" hidden={!expanded}>
        {(expanded || visited) &&
          visible.map((tool) => (
            <div class="tool-group-entry" key={tool.id}>
              <span class="tool-entry-icon" aria-hidden="true">
                <Icon class="glyph-icon" name={toolIcon(tool.name)} />
              </span>
              <div class="tool-group-entry-body">{renderTool(tool)}</div>
            </div>
          ))}
      </div>
    </article>
  );
}

// Keep file links and their geometry available immediately. Only file-specific
// decoration needs the MIME/extension tables, not text or inline media playback.
const genericFileGlyph = <Icon name="file" class="message-file-icon" />;
type FileGlyphProps = Pick<Attachment, 'type' | 'name'>;
const FileGlyph = lazyComponent<FileGlyphProps>(
  () =>
    import('../domain/attachment-icons')
      .then(({ attachmentIconName }) => ({ type, name }: FileGlyphProps) => (
        <Icon name={attachmentIconName(type, name)} class="message-file-icon" />
      ))
      .catch(() => () => genericFileGlyph),
  genericFileGlyph,
);

function FileChip({
  name,
  type,
  size,
  href,
  reference,
}: {
  name: string;
  type: string;
  size?: number;
  href?: string;
  reference?: boolean;
}) {
  const label = formatAttachmentSize(size);
  // A reference chip is inert: the file's contents are already in the message.
  if (reference)
    return (
      <span
        class="message-file is-reference"
        title="Referenced file — contents are included in this message"
        aria-label={`${name} — referenced file, contents are included in this message`}
      >
        <Icon name="file-link" class="message-file-icon" />
        {name}
      </span>
    );
  const body = (
    <>
      <FileGlyph type={type} name={name} />
      {name}
      {label && (
        <span class="message-file-size" aria-hidden="true">
          {label}
        </span>
      )}
    </>
  );
  // No URL means a pruned or legacy upload: keep the chip honest but inert.
  if (!href)
    return (
      <span class="message-file" title={name}>
        {body}
      </span>
    );
  return (
    <a
      class="message-file"
      href={href}
      download={name}
      target="_blank"
      rel="noopener"
      title={`Download ${name}${label ? ` · ${label}` : ''}`}
      aria-label={`Download ${name}${label ? ` (${label})` : ''}`}
    >
      {body}
    </a>
  );
}

function MessageAttachment({ attachment }: { attachment: Attachment }) {
  const store = useStore();
  const src = useAttachmentPreview(
    attachment.type.startsWith('image/') ? attachment.file : undefined,
    rebaseHubAssetURL(
      store.config,
      attachment.previewURL || attachment.url || attachment.dataURL || '',
    ),
  );
  const file = (
    <FileChip
      name={attachment.name}
      type={attachment.type}
      size={attachment.size}
      reference={attachment.reference}
      href={attachment.downloadURL ? rebaseHubAssetURL(store.config, attachment.downloadURL) : src}
    />
  );
  // A reference, a URL-less chip, and a server-hosted upload are all
  // chips: only the image/video/audio projections below own a preview.
  // An upload keeps its download affordance even when its MIME looks like
  // media, which also avoids a broken <img> for formats the browser
  // cannot decode (image/tiff, image/heic).
  if (attachment.reference || attachment.downloadURL || !src) return file;
  if (attachment.type.startsWith('image/'))
    return (
      <button
        class="message-image-button"
        type="button"
        ref={(node) => gallerySource(node, src, 'image', attachment.name)}
        onClick={() => {
          openMediaGallery(store, src, 'image');
        }}
      >
        <img
          src={src}
          alt={attachment.name}
          width={attachment.width}
          height={attachment.height}
          loading="lazy"
        />
      </button>
    );
  if (attachment.type.startsWith('video/'))
    return (
      <button
        class="message-image-button"
        type="button"
        ref={(node) => gallerySource(node, src, 'video', attachment.name)}
        onClick={() => {
          openMediaGallery(store, src, 'video');
        }}
      >
        <video src={src} playsInline />
      </button>
    );
  if (attachment.type.startsWith('audio/')) return <AudioMedia url={src} name={attachment.name} />;
  return file;
}

function Attachments({ message }: { message: Message }) {
  // Sent parts retain their order, but the server may omit original filenames.
  // A label change must not remount a preview and bypass its decode handoff.
  return (
    <div class="message-attachments">
      {message.attachments?.map((attachment, index) => (
        <MessageAttachment key={index} attachment={attachment} />
      ))}
    </div>
  );
}

function MessageTime({ created, clock }: { created: number; clock: ReadonlySignal<number> }) {
  // The minute clock belongs to the transcript, but only timestamp leaves read it.
  void clock.value;
  if (!created) return null;
  return (
    <time title={new Date(created).toLocaleString()}>
      {relativeTime(created, { compact: true })}
    </time>
  );
}

function MessageMeta({
  message,
  clock,
  children,
}: {
  message: Message;
  clock: ReadonlySignal<number>;
  children?: ComponentChildren;
}) {
  const interrupt = (
    {
      evaluating: ['pending', '', 'evaluating…'],
      checking_send: ['pending', 'clock', 'checking whether this was sent'],
      unconfirmed_send: ['error', 'alert-circle', 'delivery unconfirmed'],
      pending_steer: ['pending', 'clock', 'will incorporate'],
      steer: ['steer', 'check', 'injected'],
      cancel: ['cancel', 'stop', 'cancelled + queued'],
      queue: ['queue', 'clock', 'queued'],
      error: ['error', 'alert-circle', 'failed'],
    } as Record<string, [string, IconName | '', string]>
  )[String(message.interruptState || '')];
  return (
    <div class="message-meta">
      {message.role === 'user' && interrupt && (
        <span class={`interrupt-badge ${interrupt[0]}`}>
          {interrupt[1] ? (
            <Icon class="glyph-icon" name={interrupt[1]} />
          ) : (
            <span class="interrupt-spinner" />
          )}
          {interrupt[2]}
        </span>
      )}
      {message.role === 'user' && message.voiceInput && (
        <VoiceInputReceipt input={message.voiceInput} />
      )}
      <MessageTime created={message.created} clock={clock} />
      {children}
    </div>
  );
}

function TurnCopyButton({
  text,
  label: idleLabel = 'Copy response',
}: {
  text: string;
  label?: string;
}) {
  const [feedback, setFeedback] = useState<'idle' | 'copying' | 'copied' | 'failed'>('idle');
  const resetTimer = useRef<number | undefined>(undefined);
  useEffect(
    () => () => {
      if (resetTimer.current !== undefined) window.clearTimeout(resetTimer.current);
    },
    [],
  );
  const copied = feedback === 'copied';
  const failed = feedback === 'failed';
  const label = copied ? 'Copied' : failed ? 'Copy failed' : idleLabel;
  const copy = async () => {
    setFeedback('copying');
    try {
      await copyText(text);
      setFeedback('copied');
    } catch {
      setFeedback('failed');
    }
    if (resetTimer.current !== undefined) window.clearTimeout(resetTimer.current);
    resetTimer.current = window.setTimeout(() => {
      setFeedback('idle');
      resetTimer.current = undefined;
    }, 1_500);
  };
  return (
    <button
      class={`turn-action-btn turn-copy-btn ${copied ? 'copied' : ''}`}
      type="button"
      title={label}
      aria-label={label}
      disabled={feedback === 'copying'}
      onClick={() => void copy()}
    >
      <Icon name={copied ? 'check' : 'copy'} />
    </button>
  );
}

function modelIdentity(provider: unknown, model: unknown, effort: unknown, showEffort: boolean) {
  const providerText = String(provider || '').trim();
  const modelText = String(model || '').trim();
  const base = providerText && modelText ? `${providerText}:${modelText}` : modelText;
  if (!showEffort) return base;
  return `${base} · ${String(effort || '').trim() || 'auto'}`;
}

function legacyModelSwapText(content: string) {
  return content
    .trim()
    .replace(/^↔\s*/, '')
    .replace(/^Model switch:\s*/i, '');
}

interface ModelSwapPresentation {
  id?: string;
  durableRowId?: number;
  content: string;
  fromProvider?: string;
  fromModel?: string;
  fromEffort?: string;
  toProvider?: string;
  toModel?: string;
  toEffort?: string;
  swapStatus?: string;
  swapStrategy?: string;
}

function ModelSwapBoundary({
  swap,
  transient = false,
}: {
  swap: ModelSwapPresentation;
  transient?: boolean;
}) {
  const fromModel = String(swap.fromModel || '').trim();
  const toModel = String(swap.toModel || '').trim();
  const effortChanged = String(swap.fromEffort || '').trim() !== String(swap.toEffort || '').trim();
  const structured = Boolean(fromModel && toModel);
  const from = structured
    ? modelIdentity(swap.fromProvider, fromModel, swap.fromEffort, effortChanged)
    : '';
  const to = structured
    ? modelIdentity(swap.toProvider, toModel, swap.toEffort, effortChanged)
    : '';
  const failed = swap.swapStatus === 'failed';
  const started = swap.swapStatus === 'started';
  const handover = swap.swapStrategy === 'handover';
  const handoverDetail = handover ? ' using handover' : '';
  const accessibleLabel = structured
    ? failed
      ? `Switch from ${from} to ${to} failed; continuing on ${from}`
      : started
        ? `Switching from ${from} to ${to}${handoverDetail}`
        : `Model changed from ${from} to ${to}${handoverDetail}`
    : legacyModelSwapText(swap.content);
  const classes = ['message', 'model-swap-divider', failed && 'failed', transient && 'transient']
    .filter(Boolean)
    .join(' ');
  const content = (
    <>
      <span class="visually-hidden">{accessibleLabel}</span>
      <span class="model-swap-line" aria-hidden="true" />
      <span class="model-swap-label" aria-hidden="true">
        {structured ? (
          <>
            <span class="model-swap-from">{from}</span>
            <span class="model-swap-arrow" aria-hidden="true">
              <Icon class="glyph-icon" name="arrow-right" />
            </span>
            <span class="model-swap-to">{to}</span>
            {(failed || handover || started) && (
              <span class="model-swap-detail">
                {failed ? 'failed' : handover ? 'handover' : 'switching'}
              </span>
            )}
          </>
        ) : (
          legacyModelSwapText(swap.content)
        )}
      </span>
      <span class="model-swap-line" aria-hidden="true" />
    </>
  );
  return transient ? (
    <div class={classes} role="status">
      {content}
    </div>
  ) : (
    <article class={classes} data-message-id={swap.id} data-durable-id={swap.durableRowId}>
      {content}
    </article>
  );
}

const MessageRow = memo(function MessageRow({
  message,
  streaming,
  responseText,
  copyTarget,
  bylineAuthor,
  resolveMedia,
  clock,
  historical = false,
  scripts,
}: {
  message: Message;
  streaming: boolean;
  responseText: string;
  copyTarget: boolean;
  bylineAuthor?: Message['author'] | null;
  resolveMedia: MarkdownMediaResolver;
  clock: ReadonlySignal<number>;
  historical?: boolean;
  scripts?: ScriptRow;
}) {
  const store = useStore();
  const [expanded, setExpanded] = useState(false);
  const rebase = useCallback(
    (value: string) => rebaseHubAssetURL(store.config, value),
    [store.config],
  );
  const media = (src: string, type: 'image' | 'video', name?: string) => {
    if (!streaming) openMediaGallery(store, src, type, name);
  };
  if (message.role === 'reasoning') return <ThoughtRow message={message} live={streaming} />;
  if (message.role === 'tool-group')
    return (
      <div
        class="tool-group"
        data-message-id={message.id}
        data-durable-id={message.durableRowId}
        data-durable-ids={((message.durableSourceRowIds as Array<string | number>) || []).join(' ')}
      >
        <ToolGroup tools={message.tools || []} resolveMedia={resolveMedia} scripts={scripts} />
      </div>
    );
  if (message.role === 'compaction' || message.role === 'compaction-boundary')
    return <CompactionDivider message={message} />;
  if (message.role === 'error' && message.errorType === HISTORY_TOO_LARGE)
    return <LazyHistoryTooLarge message={message} />;
  if (message.role === 'job-notice') {
    const status = String(message.status || 'finished');
    const failed = !['succeeded', 'completed', 'complete'].includes(status);
    const agent = String(message.agent || '');
    return (
      <article
        class={`message job-notice${failed ? ' job-notice-failed' : ''}`}
        data-message-id={message.id}
        data-durable-id={message.durableRowId}
      >
        <div class="message-body">
          <button
            type="button"
            class="job-notice-toggle"
            onClick={() => setExpanded(!expanded)}
            aria-expanded={expanded}
          >
            <Icon name={failed ? 'alert-circle' : 'check'} class="job-notice-icon" />
            <span>
              Queued job {status}
              {agent ? ` · ${agent}` : ''}
            </span>
            <Icon name={expanded ? 'chevron-down' : 'chevron-right'} class="job-notice-chevron" />
          </button>
          {expanded && (
            <div>
              <div class="job-notice-label">What the agent was told</div>
              <pre class="compaction-raw">{message.content}</pre>
            </div>
          )}
        </div>
      </article>
    );
  }
  if (message.role === 'model-swap') return <ModelSwapBoundary swap={message} />;
  if (message.role === 'phase')
    return (
      <article class="message phase" data-message-id={message.id}>
        <div class="message-body">{message.content}</div>
      </article>
    );
  if (message.role === 'skill-run')
    return (
      <article
        class={`message skill-run skill-${message.status || 'running'}`}
        data-message-id={message.id}
        data-durable-id={message.durableRowId}
      >
        <div class="message-body">
          <strong>{String(message.skill || 'Skill')}</strong>
          <Markdown
            value={message.content}
            className="markdown-body"
            rebase={rebase}
            onMedia={media}
          />
          {!historical &&
            !['complete', 'completed', 'failed', 'cancelled'].includes(String(message.status)) &&
            message.runId && (
              <button
                class="text-action"
                disabled={store.skillStore.cancelling.value.has(String(message.runId))}
                onClick={() => void store.cancelSkill(String(message.runId))}
              >
                {store.skillStore.cancelling.value.has(String(message.runId))
                  ? 'Cancelling…'
                  : 'Cancel'}
              </button>
            )}
          {message.childSessionId && (
            <button
              class="text-action"
              onClick={() =>
                void store.resolveAndSelectSession(String(message.childSessionId || ''), false, {
                  prepend: false,
                })
              }
            >
              Open skill run
            </button>
          )}
        </div>
      </article>
    );
  return (
    <article
      class={`message ${message.role}`}
      data-message-id={message.id}
      data-created={message.created}
      data-durable-id={message.durableRowId}
      dir="auto"
    >
      {message.role === 'user' && <AuthorByline author={bylineAuthor} />}
      <div class="message-body">
        {message.attachments?.length ? <Attachments message={message} /> : null}
        {message.diffComments?.map((comment, index) => (
          <div class="message-diff-comment" key={`${comment.path}-${comment.line}-${index}`}>
            <strong>
              {comment.path}:{comment.line}
            </strong>{' '}
            {comment.body}
          </div>
        ))}
        {message.content &&
          (message.role === 'assistant' ? (
            <Markdown
              value={message.content}
              streaming={streaming}
              className="markdown-body"
              rebase={rebase}
              resolveMedia={resolveMedia}
              onMedia={media}
            />
          ) : message.role === 'user' ? (
            <Markdown value={message.content} variant="user" />
          ) : (
            <div class="message-text">{message.content}</div>
          ))}
      </div>
      {message.usage && (
        <div class="usage-line">
          <Icon class="glyph-icon" name="arrow-down-left" /> {formatUsage(message)}
        </div>
      )}
      {message.role === 'assistant' && message.content && copyTarget && (
        <div class="turn-action-panel">
          <TurnCopyButton text={responseText || message.content} />
          {!historical && !store.linkedDevicesMode.value && !streaming && message.durableRowId && (
            <button
              class="turn-action-btn turn-share-btn"
              type="button"
              title="Share…"
              aria-label="Share…"
              onClick={() => store.openShare(Number(message.durableRowId))}
            >
              <Icon name="share" />
            </button>
          )}
          {!historical && message.durableRowId && (
            <button
              class="turn-action-btn turn-branch-btn"
              type="button"
              title="Branch from here"
              aria-label="Branch from here"
              onClick={() => store.openBranchContext(String(message.durableRowId))}
            >
              <Icon name="fork" />
            </button>
          )}
        </div>
      )}
      <MessageMeta message={message} clock={clock}>
        {message.role === 'user' && message.content && (
          <TurnCopyButton text={message.content} label="Copy message" />
        )}
        {/* A user-message fork keeps the message and drops the reply, so the
            new path can redirect the same ask. Live steering and queued rows
            are not settled branch points yet. */}
        {!historical &&
          message.role === 'user' &&
          message.durableRowId &&
          !message.interruptState && (
            <button
              class="turn-action-btn turn-branch-btn"
              type="button"
              title="Branch after this message"
              aria-label="Branch after this message"
              onClick={() => store.openBranchContext(String(message.durableRowId))}
            >
              <Icon name="fork" />
            </button>
          )}
      </MessageMeta>
    </article>
  );
});

function findDurableRow(element: HTMLElement, id: number) {
  return element.querySelector<HTMLElement>(
    `[data-durable-id="${id}"], [data-durable-ids~="${id}"]`,
  );
}

export function Transcript() {
  const store = useStore();
  const scroll = useRef<HTMLElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const stickToTail = useRef(true);
  const programmaticScrollTops = useRef<number[]>([]);
  function pinTail(element: HTMLElement) {
    element.scrollTop = element.scrollHeight;
    const pinnedTop = element.scrollTop;
    const recentTops = programmaticScrollTops.current;
    if (recentTops.at(-1) !== pinnedTop) {
      programmaticScrollTops.current = [...recentTops.slice(-7), pinnedTop];
    }
  }
  const touchY = useRef<number | null>(null);
  const [nearTail, setNearTail] = useState(true);
  const [turnLimit, setTurnLimit] = useState(80);
  const clock = useMemo(() => signal(Date.now()), []);
  useEffect(() => {
    const timer = window.setInterval(() => {
      clock.value = Date.now();
    }, 60_000);
    return () => clearInterval(timer);
  }, [clock]);
  const historySentinel = useRef<HTMLButtonElement>(null);
  const localExpanding = useRef(false);
  const settlePrepend = useRef<(() => void) | null>(null);
  const prependAnchor = useRef<{ id: string; durableId?: number; top: number } | null>(null);
  const anchorAdjustedScrollTop = useRef<number | null>(null);
  const suppressAutoEarlier = useRef(false);
  const lastCanonicalScrollTop = useRef<number | null>(null);
  const sessionId = store.activeSession.value?.id;
  const activeJump = store.selectionStore.transcriptJump.value;
  const jumpWindow = activeJump && activeJump.sessionId === sessionId ? activeJump : null;
  const prevJumpWindow = useRef(jumpWindow);
  if (prevJumpWindow.current && !jumpWindow && !stickToTail.current) {
    suppressAutoEarlier.current = true;
    lastCanonicalScrollTop.current = null;
  } else if (jumpWindow) {
    suppressAutoEarlier.current = false;
  }
  prevJumpWindow.current = jumpWindow;
  const sourceMessages = jumpWindow
    ? (jumpWindow.messages as Message[])
    : store.visibleMessages.value;
  const thinkingPolicy = store.thinking.policy.value;
  const messages = useMemo(
    () => thinkingTranscript(sourceMessages, thinkingPolicy),
    [sourceMessages, thinkingPolicy],
  );
  // Attention is only acknowledged while the completed outcome is in view.
  useEffect(() => {
    if (!sessionId) return;
    store.attentionAck.setAtTail(sessionId, !jumpWindow && nearTail);
    return () => store.attentionAck.setAtTail(sessionId, false);
  }, [store, sessionId, nearTail, jumpWindow]);
  useLayoutEffect(() => {
    const root = scroll.current;
    if (root) return bindTranscriptMedia(root);
  }, [sessionId, store]);
  const hydratingTranscript = Boolean(
    sessionId && store.selectionStore.transcriptLoading.value === sessionId,
  );
  const wasHydratingTranscript = useRef(hydratingTranscript);
  const resolverCache = useRef<{
    sessionId: string | undefined;
    store: AppStore;
    resolve: ReturnType<typeof createMessageMediaResolvers>;
    index: ReturnType<typeof createTranscriptIndexes>;
    scriptIndex: ReturnType<typeof createScriptIndex>;
  } | null>(null);
  if (
    !resolverCache.current ||
    resolverCache.current.sessionId !== sessionId ||
    resolverCache.current.store !== store
  ) {
    resolverCache.current = {
      sessionId,
      store,
      resolve: createMessageMediaResolvers(),
      index: createTranscriptIndexes((url, type) => publishedMediaURL(store, url, type)),
      scriptIndex: createScriptIndex(),
    };
  }
  const resolverForMessage = resolverCache.current.resolve;
  const { index, scriptIndex } = resolverCache.current;
  const scripts = useMemo(() => scriptIndex(messages), [scriptIndex, messages]);
  const {
    contexts: rowContexts,
    media: mediaByReference,
    bylines,
  } = useMemo(() => index(messages), [index, messages]);
  const editingInline = editingInlineMedia(store);
  useLayoutEffect(() => {
    const el = scroll.current;
    if (!editingInline || !el) return;
    // Opening a local editor is a reading gesture, not new transcript output.
    // Drop the old pin before the capture/editor resizes the message. Don't
    // replay scrollTop on close: the reader may have moved in the meantime.
    stickToTail.current = false;
    programmaticScrollTops.current = [];
    return () => {
      stickToTail.current = el.scrollHeight - el.clientHeight - el.scrollTop <= 1;
    };
  }, [editingInline]);
  const mediaLimit = mediaWindowLimit(store, messages, turnLimit);
  const runs = useMemo(
    () =>
      jumpWindow
        ? [{ type: 'messages' as const, key: `jump-${jumpWindow.targetId}`, messages }]
        : windowTranscript(messages, mediaLimit, nearTail),
    [jumpWindow, messages, mediaLimit, nearTail],
  );
  const localGap = jumpWindow ? undefined : runs.find((run) => run.type === 'gap');
  const olderAnchors = jumpWindow ? undefined : store.activeSession.value?.olderTranscriptAnchors;
  const hasEarlier = Boolean(!jumpWindow && (localGap || olderAnchors?.length));
  const historyLoading = store.selectionStore.historyLoading.value === sessionId;
  const historyError = store.selectionStore.historyError.value === sessionId;
  const capturePrependAnchor = useCallback((explicitRow?: HTMLElement | null) => {
    const element = scroll.current;
    if (!element) return;
    stickToTail.current = false;
    programmaticScrollTops.current = [];
    const top = element.getBoundingClientRect().top;
    const row =
      explicitRow !== undefined
        ? explicitRow
        : [...element.querySelectorAll<HTMLElement>('[data-message-id]')].find(
            (candidate) => candidate.getBoundingClientRect().bottom >= top,
          ) || null;
    const rawDurableId = Number(row?.dataset.durableId);
    prependAnchor.current = row?.dataset.messageId
      ? {
          id: row.dataset.messageId,
          ...(Number.isSafeInteger(rawDurableId) && rawDurableId > 0
            ? { durableId: rawDurableId }
            : {}),
          top: row.getBoundingClientRect().top,
        }
      : null;
  }, []);
  const loadEarlier = useCallback(() => {
    if (historyLoading || localExpanding.current) return;
    if (localGap) {
      localExpanding.current = true;
      capturePrependAnchor();
      setTurnLimit((value) => value + 80);
    } else if (olderAnchors?.length) {
      void store.selectionStore.loadOlderMessages((turns) => {
        capturePrependAnchor();
        // Keep the newly fetched turns mounted even after crossing the local window limit.
        setTurnLimit((value) => value + turns);
      });
    }
  }, [capturePrependAnchor, historyLoading, localGap, olderAnchors, store]);
  const maybeLoadEarlier = useCallback(() => {
    const sentinel = historySentinel.current;
    const element = scroll.current;
    if (stickToTail.current || suppressAutoEarlier.current || historyError || !sentinel || !element)
      return;
    const sentinelRect = sentinel.getBoundingClientRect();
    const top = element.getBoundingClientRect().top;
    if (sentinelRect.bottom >= top - 240 && sentinelRect.top <= top + 240) loadEarlier();
  }, [historyError, loadEarlier]);
  useEffect(() => {
    const sentinel = historySentinel.current;
    const root = scroll.current;
    if (
      !sentinel ||
      !root ||
      historyLoading ||
      historyError ||
      typeof IntersectionObserver !== 'function'
    )
      return;
    let active = true;
    const observer = new IntersectionObserver(
      (entries) => {
        if (
          active &&
          !stickToTail.current &&
          !suppressAutoEarlier.current &&
          entries.some((entry) => entry.isIntersecting)
        )
          loadEarlier();
      },
      { root, rootMargin: '240px 0px 0px 0px' },
    );
    observer.observe(sentinel);
    return () => {
      active = false;
      observer.disconnect();
    };
  }, [hasEarlier, historyLoading, historyError, loadEarlier]);
  useEffect(() => {
    setTurnLimit(80);
  }, [sessionId]);
  const liveActive = store.liveStore.active.value;
  const fadedSession = useRef('');
  useLayoutEffect(() => {
    const element = scroll.current;
    const session = sessionId || '';
    const previous = fadedSession.current;
    fadedSession.current = session;
    // A live call can swap the session under this transcript without a reload.
    // Fade the transcript in so the swap is legible; a call starting or ending,
    // or ordinary navigation, must not blink it.
    if (!element || !liveActive || !previous || previous === session) return;
    element.classList.remove('transcript-live-swap');
    // Reflow between the classes so a repeated switch restarts the fade.
    void element.offsetWidth;
    element.classList.add('transcript-live-swap');
  }, [sessionId, liveActive]);
  useLayoutEffect(() => {
    const element = scroll.current;
    const contents = content.current;
    if (!element || !contents) return;

    prependAnchor.current = null;
    localExpanding.current = false;
    suppressAutoEarlier.current = false;
    lastCanonicalScrollTop.current = null;
    stickToTail.current = true;
    setNearTail(true);
    const settleScroll = () => {
      if (stickToTail.current) pinTail(element);
      else settlePrepend.current?.();
    };
    const forceScrollToTail = () => {
      settlePrepend.current = null;
      stickToTail.current = true;
      setNearTail(true);
      settleScroll();
    };
    const scrollToDurable = (event: Event) => {
      const durableId = Number((event as CustomEvent<unknown>).detail);
      if (!Number.isSafeInteger(durableId) || durableId <= 0) return;
      const row = findDurableRow(element, durableId);
      if (!row) return;
      settlePrepend.current = null;
      stickToTail.current = false;
      programmaticScrollTops.current = [];
      element.scrollTop +=
        row.getBoundingClientRect().top - element.getBoundingClientRect().top - 16;
      setNearTail(false);
    };
    settleScroll();
    element.addEventListener(TRANSCRIPT_SCROLL_TO_TAIL_EVENT, forceScrollToTail);
    element.addEventListener(TRANSCRIPT_SCROLL_TO_DURABLE_EVENT, scrollToDurable);

    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(settleScroll) : null;
    observer?.observe(contents);
    return () => {
      observer?.disconnect();
      element.removeEventListener(TRANSCRIPT_SCROLL_TO_TAIL_EVENT, forceScrollToTail);
      element.removeEventListener(TRANSCRIPT_SCROLL_TO_DURABLE_EVENT, scrollToDurable);
    };
  }, [sessionId]);
  useLayoutEffect(() => {
    // The empty startup placeholder can pin at zero. Once bodies arrive,
    // that old pin must not disguise a user scroll to the history sentinel.
    if (wasHydratingTranscript.current && !hydratingTranscript) programmaticScrollTops.current = [];
    wasHydratingTranscript.current = hydratingTranscript;
    const element = scroll.current;
    if (element && stickToTail.current && !jumpWindow) {
      pinTail(element);
    }
  }, [messages, hydratingTranscript, jumpWindow]);
  const scrollRequest = store.selectionStore.transcriptScrollRequest.value;
  useLayoutEffect(() => {
    const element = scroll.current;
    if (!element || !scrollRequest || scrollRequest.sessionId !== sessionId) return;
    if (scrollRequest.kind === 'tail') {
      stickToTail.current = true;
      setNearTail(true);
      pinTail(element);
    } else {
      const durableId = scrollRequest.id;
      const row = findDurableRow(element, durableId);
      stickToTail.current = false;
      programmaticScrollTops.current = [];
      if (row) {
        const banner = element.querySelector<HTMLElement>('.transcript-jump-banner');
        const clearance = (banner ? banner.getBoundingClientRect().height : 0) + 16;
        element.scrollTop +=
          row.getBoundingClientRect().top - element.getBoundingClientRect().top - clearance;
      }
      setNearTail(false);
    }
    store.selectionStore.consumeTranscriptScroll(scrollRequest.seq);
  }, [scrollRequest, sessionId, messages, store]);
  useLayoutEffect(() => {
    const element = scroll.current;
    const anchor = prependAnchor.current;
    settlePrepend.current = null;
    if (element && anchor) {
      const candidates = [...element.querySelectorAll<HTMLElement>('[data-message-id]')];
      const row =
        candidates.find((candidate) => candidate.dataset.messageId === anchor.id) ||
        (anchor.durableId ? findDurableRow(element, anchor.durableId) : null);
      if (row) {
        // Keep the reading position until pending Markdown replaces its
        // placeholders. Content coordinates preserve subsequent wheel motion.
        let offset = anchor.top + element.scrollTop;
        const adjust = () => {
          const next = row.getBoundingClientRect().top + element.scrollTop;
          element.scrollTop += next - offset;
          offset = next;
          anchorAdjustedScrollTop.current = element.scrollTop;
          if (!jumpWindow) lastCanonicalScrollTop.current = element.scrollTop;
          settlePrepend.current = element.querySelector('.markdown-body[aria-busy="true"]')
            ? adjust
            : null;
        };
        adjust();
      }
    }
    prependAnchor.current = null;
    localExpanding.current = false;
  }, [turnLimit, messages, jumpWindow, sessionId, scrollRequest]);
  const activeRun = store.activeProjection.value;
  const activity = activeRun
    ? responseActivity(
        activeRun,
        store.currentPlan.value,
        activeRun.run.status,
        store.thinking.policy.value,
      )
    : null;
  const activeOutput = activeRun?.messages.at(-1);
  const streamingText = Boolean(
    activeRun?.run.status === 'streaming' &&
    activeOutput?.role === 'assistant' &&
    activeOutput.responseId === activeRun.run.responseId,
  );
  // A visible live thought row already says what the model is doing; the
  // indicator below it only repeats that when thought rows are hidden.
  const thoughtShown = Boolean(
    activeOutput?.role === 'reasoning' &&
    activeOutput.content &&
    store.thinking.visible(activeOutput),
  );
  const livenessUnknown = store.runLivenessUnknown.value;
  const compacting = store.runEngine.compacting.value;
  const compaction = store.sessionStore.activity.snapshots.value[sessionId || ''];
  const compactionFailed = compaction?.status === 'failed' && !compaction.automatic;
  const showActivity = Boolean(
    store.streaming.value &&
    !livenessUnknown &&
    activity &&
    !(streamingText && activity.kind === 'working') &&
    !(thoughtShown && activity.kind === 'thinking'),
  );
  const edge = forkEdge(store.branchTree.value, sessionId);
  const placement = edge && forkPlacement(messages, edge);
  const divider = edge && (
    <ForkDivider
      source={edge.source}
      count={placement?.count}
      hasNote={!!placement?.before}
      pending={store.branchStore.pending(sessionId || '')}
    />
  );
  const lastTurn = useMemo(
    () =>
      messages.reduce(
        (last, message, index) =>
          message.role === 'user' || message.role === 'assistant' ? index : last,
        -1,
      ),
    [messages],
  );
  const livenessText = activeRun?.run.responseId.startsWith('pending_')
    ? 'Waiting for server confirmation…'
    : 'Response stream interrupted — reconnecting…';
  return (
    <section
      class="chat-scroll"
      id="chatScroll"
      ref={scroll}
      onWheel={(event) => {
        if (event.deltaY < 0) {
          stickToTail.current = false;
          programmaticScrollTops.current = [];
          suppressAutoEarlier.current = false;
          maybeLoadEarlier();
        }
      }}
      onTouchStart={(event) => {
        touchY.current = event.touches[0]?.clientY ?? null;
      }}
      onTouchMove={(event) => {
        const nextY = event.touches[0]?.clientY;
        if (nextY !== undefined && touchY.current !== null && nextY > touchY.current) {
          stickToTail.current = false;
          programmaticScrollTops.current = [];
          suppressAutoEarlier.current = false;
          maybeLoadEarlier();
        }
        touchY.current = nextY ?? null;
      }}
      onTouchEnd={() => {
        touchY.current = null;
      }}
      onScroll={(event) => {
        const element = event.currentTarget;
        const distanceFromTail = element.scrollHeight - element.scrollTop - element.clientHeight;
        const programmatic = programmaticScrollTops.current.some(
          (requested) => Math.abs(element.scrollTop - requested) <= 1,
        );

        if (programmatic) {
          // Keep recent markers until an actual move disagrees with all of them.
          // Chromium may emit delayed scroll events for older pins after streamed
          // content briefly shrinks and then grows again.
          stickToTail.current = true;
        } else if (distanceFromTail > 1) {
          programmaticScrollTops.current = [];
          stickToTail.current = false;
        } else if (distanceFromTail <= 0 && !jumpWindow) stickToTail.current = true;

        if (!jumpWindow) {
          const isAnchorEcho =
            anchorAdjustedScrollTop.current !== null &&
            Math.abs(element.scrollTop - anchorAdjustedScrollTop.current) <= 2;
          if (isAnchorEcho) {
            anchorAdjustedScrollTop.current = null;
          } else if (suppressAutoEarlier.current) {
            const scrolledUp =
              lastCanonicalScrollTop.current !== null &&
              element.scrollTop < lastCanonicalScrollTop.current - 1;
            const sentinel = historySentinel.current;
            const pastTopZone =
              sentinel != null &&
              sentinel.getBoundingClientRect().bottom < element.getBoundingClientRect().top - 240;
            if (scrolledUp || pastTopZone) suppressAutoEarlier.current = false;
          }
          lastCanonicalScrollTop.current = element.scrollTop;
        }

        setNearTail(distanceFromTail < 96);
        maybeLoadEarlier();
      }}
    >
      <div
        class="messages"
        id="messages"
        ref={content}
        data-session-id={sessionId || ''}
        role={hydratingTranscript ? 'status' : undefined}
        aria-busy={hydratingTranscript || undefined}
        aria-label={hydratingTranscript ? 'Loading conversation' : undefined}
      >
        {!messages.length && !hydratingTranscript && !jumpWindow && (
          <div class="empty-chat">
            <h2>{store.config.title || 'How can I help?'}</h2>
            <p>Start a conversation with your agent.</p>
            {store.draftActive.value && <NewChatControls />}
          </div>
        )}
        {placement?.top && !hasEarlier && divider}
        {jumpWindow?.TopEdge && (
          <jumpWindow.TopEdge
            scrollRef={scroll}
            jumpWindow={jumpWindow}
            turnLimit={mediaLimit}
            captureAnchor={capturePrependAnchor}
            anchorAdjustedRef={anchorAdjustedScrollTop}
            stickToTailRef={stickToTail}
            programmaticScrollTopsRef={programmaticScrollTops}
            setNearTail={setNearTail}
          />
        )}
        {hasEarlier && (
          <button
            ref={historySentinel}
            class="transcript-gap"
            style={{ height: `${localGap?.height || 72}px` }}
            disabled={historyLoading}
            onClick={() => {
              suppressAutoEarlier.current = false;
              loadEarlier();
            }}
          >
            <span>
              {historyLoading
                ? 'Loading earlier messages…'
                : historyError
                  ? 'Couldn’t load earlier messages. Retry'
                  : 'Load earlier messages'}
            </span>
          </button>
        )}
        {runs.map((run) =>
          run.type === 'gap'
            ? null
            : run.messages?.map((message) => {
                const context = rowContexts.get(message);
                const messageStreaming = Boolean(
                  store.streaming.value &&
                  activeRun &&
                  (message.role === 'assistant' ||
                    (message.role === 'reasoning' &&
                      message.id === activeRun.messages.at(-1)?.id)) &&
                  message.responseId === activeRun.run.responseId &&
                  ['connecting', 'streaming'].includes(activeRun.run.status),
                );
                if (message.role === 'path-note')
                  return (
                    <Fragment key={`${sessionId}:${message.id}`}>
                      {placement?.before === message && divider}
                      <PathNoteCard message={message} latest={(context?.index ?? 0) >= lastTurn} />
                    </Fragment>
                  );
                return (
                  <Fragment key={message.clientMessageId || message.id}>
                    <MessageRow
                      message={message}
                      streaming={messageStreaming}
                      responseText={
                        context?.copyTarget ? context.responseText || message.content : ''
                      }
                      copyTarget={context?.copyTarget === true}
                      bylineAuthor={
                        localGap && run.messages?.[0] === message
                          ? message.author
                          : bylines.get(message)
                      }
                      resolveMedia={resolverForMessage(message.id, mediaByReference)}
                      clock={clock}
                      historical={Boolean(jumpWindow)}
                      scripts={message.tools && scripts.get(message.tools)}
                    />
                    {placement?.after === message && divider}
                  </Fragment>
                );
              }),
        )}
        {jumpWindow?.BottomEdge && (
          <jumpWindow.BottomEdge
            scrollRef={scroll}
            jumpWindow={jumpWindow}
            turnLimit={mediaLimit}
            captureAnchor={capturePrependAnchor}
            anchorAdjustedRef={anchorAdjustedScrollTop}
            stickToTailRef={stickToTail}
            programmaticScrollTopsRef={programmaticScrollTops}
            setNearTail={setNearTail}
          />
        )}
        {!jumpWindow && sessionId && store.branchStore.notesJobs.value.has(sessionId) && (
          <PathNotesPending sessionId={sessionId} />
        )}
        {!jumpWindow && (compacting || compactionFailed) && <LazyCompactionStatus />}
        {!jumpWindow && activeRun?.phase && !compacting && (
          <div class="message phase transient" role="status">
            {activeRun.phase}
          </div>
        )}
        {!jumpWindow && activeRun?.modelSwap && (
          <ModelSwapBoundary swap={activeRun.modelSwap} transient />
        )}
        {!jumpWindow && livenessUnknown && (
          <div
            class="streaming-indicator streaming-indicator-unknown"
            role="status"
            aria-live="polite"
            aria-label="Response status is unknown"
          >
            <span class="streaming-indicator-text">{livenessText}</span>
          </div>
        )}
        {!jumpWindow && showActivity && activity && !compacting && (
          <div
            class={`streaming-indicator streaming-indicator-${activity.kind}`}
            role={activity.kind === 'thinking' ? undefined : 'status'}
            aria-live={activity.kind === 'thinking' ? 'off' : 'polite'}
            aria-atomic="true"
            aria-label={
              activity.kind === 'stopping'
                ? 'Stopping response'
                : `Assistant is responding: ${activity.text}`
            }
          >
            <span class="streaming-indicator-text" key={`${activity.kind}:${activity.text}`}>
              {activity.text}
            </span>
          </div>
        )}
      </div>
    </section>
  );
}
