import '../styles/features/file-preview.css';
import { useEffect, useMemo, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import { APIError } from '../api/client';
import type { SessionFileResponse } from '../api/endpoints';
import { fileLinkIconName, formatFileLocation, formatLineRangeBadge } from '../domain/file-links';
import { renderMarkdown } from '../domain/markdown';
import { errorMessage } from '../domain/text';
import { copyText } from '../platform/clipboard';
import type { FilePreviewTarget } from '../stores/store-types';
import { Icon } from './Icon';
import { Markdown } from './Markdown';
import { Overlay } from './Overlay';

type LineHighlighter = typeof import('../domain/rich-highlight').highlightLines;
let cachedHighlighter: LineHighlighter | null = null;
let loadingHighlighter: Promise<LineHighlighter> | null = null;

const MAX_HIGHLIGHT_LINES = 2_000;
const MAX_HIGHLIGHT_BYTES = 120_000;

function formatBytes(bytes: number | undefined): string {
  if (!bytes || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(bytes < 10 * 1024 ? 1 : 0)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

function splitFileLines(content: string): string[] {
  if (!content) return [];
  const raw = content.replace(/\r\n/g, '\n').split('\n');
  if (raw.length > 1 && raw[raw.length - 1] === '') raw.pop();
  return raw;
}

function fileBasename(path: string): string {
  const cleaned = path.replace(/[\\/]+$/, '');
  return cleaned.split(/[\\/]/).pop() || path || 'File';
}

function applyPreviewMarkdownPolicy(root: HTMLElement): void {
  root.querySelectorAll<HTMLImageElement>('img').forEach((image) => {
    const raw = image.getAttribute('src') || '';
    if (/^https?:\/\//i.test(raw)) {
      image.setAttribute('loading', 'lazy');
      image.setAttribute('referrerpolicy', 'no-referrer');
      return;
    }
    const replacement = document.createElement('span');
    replacement.className = 'markdown-local-asset';
    const alt = image.getAttribute('alt')?.trim();
    replacement.textContent = `${alt ? `${alt} — ` : ''}local asset unavailable in preview`;
    image.replaceWith(replacement);
  });
  root.querySelectorAll<HTMLAnchorElement>('a').forEach((anchor) => {
    const raw = anchor.getAttribute('href') || '';
    if (/^https?:\/\//i.test(raw)) {
      anchor.target = '_blank';
      anchor.rel = 'noopener noreferrer';
      return;
    }
    anchor.removeAttribute('href');
    anchor.removeAttribute('target');
    anchor.classList.add('markdown-relative-link-unavailable');
    anchor.title = 'Relative link unavailable in preview';
  });
}

function useSourceHighlighting(lines: string[], language: string, enabled: boolean): string[] {
  const [highlight, setHighlight] = useState<LineHighlighter | null>(() => cachedHighlighter);

  const withinBudget = useMemo(() => {
    if (!enabled || !language || lines.length === 0 || lines.length > MAX_HIGHLIGHT_LINES)
      return false;
    let total = 0;
    for (const line of lines) {
      total += line.length;
      if (total > MAX_HIGHLIGHT_BYTES) return false;
    }
    return true;
  }, [enabled, language, lines]);

  useEffect(() => {
    if (!withinBudget || highlight) return;
    let live = true;
    loadingHighlighter ||= import('../domain/rich-highlight').then(
      (module) => (cachedHighlighter = module.highlightLines),
    );
    void loadingHighlighter.then(
      (fn) => {
        if (live) setHighlight(() => fn);
      },
      () => {
        loadingHighlighter = null;
      },
    );
    return () => {
      live = false;
    };
  }, [withinBudget, highlight]);

  return useMemo(() => {
    if (!withinBudget || !highlight) return [];
    return highlight(lines.join('\n'), language);
  }, [withinBudget, highlight, lines, language]);
}

type LoadState =
  | { status: 'loading' }
  | { status: 'loaded'; file: SessionFileResponse }
  | { status: 'error'; code: string; message: string };

function errorCodeFrom(reason: unknown): string {
  if (reason instanceof APIError) {
    if (reason.type) return reason.type;
    if (reason.status === 403) return 'outside_workspace';
    if (reason.status === 404) return 'file_not_found';
  }
  return '';
}

function friendlyErrorSummary(code: string, message: string): string {
  if (code === 'outside_workspace')
    return 'This path is outside the session’s authorized workspace, so its contents are not served in the browser.';
  if (code === 'file_not_found')
    return 'This file does not currently exist in the session’s workspace.';
  if (code === 'no_session')
    return 'Open or start a session to preview workspace files. You can still copy the path below.';
  return message || 'Could not load this file.';
}

export function FilePreviewModal() {
  const store = useStore();
  const target = store.filePreviewTarget.value;
  const [history, setHistory] = useState<FilePreviewTarget[]>([]);
  const previousTarget = useRef<FilePreviewTarget | null>(null);
  const [state, setState] = useState<LoadState>({ status: 'loading' });
  const [viewMode, setViewMode] = useState<'rendered' | 'source'>('source');
  const [selection, setSelection] = useState<{ line?: number; endLine?: number }>({});
  const [copied, setCopied] = useState<'' | 'path' | 'content'>('');
  const copyTimer = useRef<number | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);

  // Track navigation history when jumping to another file while the modal stays open.
  useEffect(() => {
    const prev = previousTarget.current;
    if (
      prev &&
      target &&
      (prev.path !== target.path || prev.line !== target.line || prev.endLine !== target.endLine)
    ) {
      setHistory((items) => {
        const top = items[items.length - 1];
        if (top && top.path === target.path && top.line === target.line) return items.slice(0, -1);
        return [...items.slice(-19), prev];
      });
    }
    previousTarget.current = target;
    setSelection({ line: target?.line, endLine: target?.endLine });
  }, [target]);

  useEffect(() => {
    return () => {
      if (copyTimer.current !== null) clearTimeout(copyTimer.current);
    };
  }, []);

  const sessionId = target?.sessionId || store.activeSessionId.value || '';

  useEffect(() => {
    if (!target) return;
    if (!sessionId) {
      setState({
        status: 'error',
        code: 'no_session',
        message: 'No active session.',
      });
      return;
    }
    const controller = new AbortController();
    setState({ status: 'loading' });
    void store.endpoints
      .sessionFile(sessionId, target.path, controller.signal)
      .then((file) => {
        if (controller.signal.aborted) return;
        setViewMode(file.kind === 'text' && file.markdown && !target.line ? 'rendered' : 'source');
        setState({ status: 'loaded', file });
      })
      .catch((reason: unknown) => {
        if (controller.signal.aborted) return;
        setState({
          status: 'error',
          code: errorCodeFrom(reason),
          message: errorMessage(reason),
        });
      });
    return () => controller.abort();
  }, [store, sessionId, target]);

  const loadedFile = state.status === 'loaded' ? state.file : null;
  const lines = useMemo(
    () => (loadedFile?.kind === 'text' ? splitFileLines(loadedFile.content || '') : []),
    [loadedFile],
  );
  const highlightedLines = useSourceHighlighting(
    lines,
    loadedFile?.language || '',
    loadedFile?.kind === 'text' && viewMode === 'source',
  );
  const renderedMarkdownHTML = useMemo(() => {
    if (loadedFile?.kind !== 'text' || !loadedFile.markdown || viewMode !== 'rendered') return '';
    return renderMarkdown(loadedFile.content || '', undefined, 'chat');
  }, [loadedFile, viewMode]);

  // Scroll the targeted line into view once source lines are mounted.
  useEffect(() => {
    if (state.status !== 'loaded' || state.file.kind !== 'text' || viewMode !== 'source') return;
    const focusLine = target?.line;
    if (!focusLine || !scrollRef.current) return;
    const row = scrollRef.current.querySelector<HTMLElement>(`[data-line="${focusLine}"]`);
    if (row && typeof row.scrollIntoView === 'function') row.scrollIntoView({ block: 'center' });
  }, [state, viewMode, target?.line]);

  if (!target) return null;

  const activeLine = selection.line;
  const activeEndLine = selection.endLine;
  const displayName = loadedFile?.name || target.label || fileBasename(target.path);
  const displayPath = loadedFile?.display_path || target.path;
  const copyLocation = formatFileLocation({
    path:
      loadedFile?.display_path && loadedFile.display_path !== '.'
        ? loadedFile.display_path
        : target.path,
    line: activeLine,
    endLine: activeEndLine,
  });
  const lineBadge = formatLineRangeBadge(activeLine, activeEndLine);

  const flashCopy = async (kind: 'path' | 'content', text: string) => {
    try {
      await copyText(text);
      setCopied(kind);
      if (copyTimer.current !== null) clearTimeout(copyTimer.current);
      copyTimer.current = window.setTimeout(() => setCopied(''), 1_500);
    } catch {
      store.toast('Could not copy to clipboard.', 'error');
    }
  };

  const navigateTo = (next: FilePreviewTarget) => {
    store.openFilePreview({ ...next, sessionId });
  };

  const goBack = () => {
    const prev = history[history.length - 1];
    if (!prev) return;
    setHistory((items) => items.slice(0, -1));
    previousTarget.current = prev;
    store.openFilePreview({ ...prev, sessionId });
  };

  const handleLineClick = (lineNumber: number, shiftKey: boolean) => {
    if (shiftKey && activeLine) {
      if (lineNumber === activeLine) {
        setSelection({ line: lineNumber });
      } else {
        setSelection({
          line: Math.min(activeLine, lineNumber),
          endLine: Math.max(activeLine, lineNumber),
        });
      }
      return;
    }
    if (activeLine === lineNumber && !activeEndLine) {
      setSelection({});
      return;
    }
    setSelection({ line: lineNumber });
  };

  const isTargetLine = (lineNumber: number): boolean => {
    if (!activeLine) return false;
    const end = activeEndLine && activeEndLine >= activeLine ? activeEndLine : activeLine;
    return lineNumber >= activeLine && lineNumber <= end;
  };

  return (
    <Overlay
      title={displayName}
      className="file-preview-modal"
      focusContent={false}
      onClose={() => store.closeFilePreview()}
      titleLeading={
        history.length > 0 ? (
          <button
            type="button"
            class="icon-btn file-preview-back"
            aria-label="Back to previous file"
            title="Back"
            onClick={goBack}
          >
            <Icon name="chevron-left" />
          </button>
        ) : undefined
      }
      titleActions={
        <div class="file-preview-actions">
          {loadedFile?.kind === 'text' && loadedFile.markdown && (
            <div class="file-preview-view-toggle" role="group" aria-label="Markdown view mode">
              <button
                type="button"
                aria-pressed={viewMode === 'rendered'}
                onClick={() => setViewMode('rendered')}
              >
                Rendered
              </button>
              <button
                type="button"
                aria-pressed={viewMode === 'source'}
                onClick={() => setViewMode('source')}
              >
                Source
              </button>
            </div>
          )}
          <button
            type="button"
            class="btn file-preview-action-btn"
            title={`Copy ${copyLocation}`}
            onClick={() => void flashCopy('path', copyLocation)}
          >
            <Icon name={copied === 'path' ? 'check' : 'copy'} />
            <span>{copied === 'path' ? 'Copied' : 'Copy path'}</span>
          </button>
          {loadedFile?.kind === 'text' && (
            <button
              type="button"
              class="btn file-preview-action-btn"
              title="Copy file contents"
              onClick={() => void flashCopy('content', loadedFile.content || '')}
            >
              <Icon name={copied === 'content' ? 'check' : 'code'} />
              <span>{copied === 'content' ? 'Copied' : 'Copy file'}</span>
            </button>
          )}
        </div>
      }
    >
      <div class="file-preview-meta" title={loadedFile?.path || target.path}>
        <Icon
          name={
            loadedFile?.kind === 'directory'
              ? 'folder'
              : fileLinkIconName(loadedFile?.path || target.path)
          }
          class="file-preview-meta-icon"
        />
        <code class="file-preview-path">
          {displayPath}
          {lineBadge && <span class="file-preview-path-lines">{lineBadge}</span>}
        </code>
        {loadedFile?.kind === 'text' && (
          <span class="file-preview-stats">
            {loadedFile.line_count ? `${loadedFile.line_count} lines` : 'Empty file'}
            {loadedFile.size ? ` · ${formatBytes(loadedFile.size)}` : ''}
          </span>
        )}
        {loadedFile?.kind === 'directory' && (
          <span class="file-preview-stats">
            {loadedFile.entries?.length || 0}
            {loadedFile.truncated ? '+' : ''} items
          </span>
        )}
      </div>

      <div ref={scrollRef} class="file-preview-body" tabIndex={0}>
        {state.status === 'loading' && (
          <div class="file-preview-status" role="status">
            Loading file…
          </div>
        )}

        {state.status === 'error' && (
          <div class="file-preview-empty" role="alert">
            <p>{friendlyErrorSummary(state.code, state.message)}</p>
            <code class="file-preview-full-path">
              {formatFileLocation({ path: target.path, line: activeLine, endLine: activeEndLine })}
            </code>
          </div>
        )}

        {loadedFile?.kind === 'binary' && (
          <div class="file-preview-empty">
            <p>
              Binary file ({formatBytes(loadedFile.size)}
              {loadedFile.mime_type ? ` · ${loadedFile.mime_type}` : ''}) — text preview is not
              available.
            </p>
            <code class="file-preview-full-path">{loadedFile.path}</code>
          </div>
        )}

        {loadedFile?.kind === 'directory' && (
          <ul class="file-preview-dir" aria-label={`Contents of ${displayPath}`}>
            {loadedFile.parent_path && (
              <li>
                <button
                  type="button"
                  class="file-preview-dir-item"
                  onClick={() => navigateTo({ path: loadedFile.parent_path! })}
                >
                  <Icon name="folder" class="file-preview-dir-icon" />
                  <span class="file-preview-dir-name">..</span>
                  <span class="file-preview-dir-size">Parent directory</span>
                </button>
              </li>
            )}
            {(loadedFile.entries || []).map((entry) => (
              <li key={entry.path}>
                <button
                  type="button"
                  class="file-preview-dir-item"
                  onClick={() => navigateTo({ path: entry.path, label: entry.name })}
                >
                  <Icon
                    name={entry.is_dir ? 'folder' : fileLinkIconName(entry.name)}
                    class="file-preview-dir-icon"
                  />
                  <span class="file-preview-dir-name">
                    {entry.name}
                    {entry.is_dir ? '/' : ''}
                  </span>
                  {!entry.is_dir && (
                    <span class="file-preview-dir-size">{formatBytes(entry.size)}</span>
                  )}
                </button>
              </li>
            ))}
            {(!loadedFile.entries || loadedFile.entries.length === 0) && (
              <li class="file-preview-dir-empty">Directory is empty.</li>
            )}
          </ul>
        )}

        {loadedFile?.kind === 'text' && viewMode === 'rendered' && loadedFile.markdown && (
          <div class="file-preview-markdown">
            <Markdown
              value={loadedFile.content || ''}
              renderedHTML={renderedMarkdownHTML}
              documentPolicy={applyPreviewMarkdownPolicy}
              variant="document"
              className="markdown-body"
            />
          </div>
        )}

        {loadedFile?.kind === 'text' && (viewMode === 'source' || !loadedFile.markdown) && (
          <>
            {lines.length === 0 ? (
              <div class="file-preview-status">This file is empty.</div>
            ) : (
              <div
                class="file-preview-code"
                role="region"
                aria-label={`Source code of ${displayName}`}
              >
                {lines.map((line, index) => {
                  const lineNumber = index + 1;
                  const targetRow = isTargetLine(lineNumber);
                  const html = highlightedLines[index];
                  return (
                    <div
                      key={lineNumber}
                      data-line={lineNumber}
                      class={`file-preview-line${targetRow ? ' is-target' : ''}`}
                    >
                      <button
                        type="button"
                        class="file-preview-gutter"
                        aria-label={`Select line ${lineNumber}`}
                        aria-pressed={targetRow}
                        onClick={(event) => handleLineClick(lineNumber, event.shiftKey)}
                      >
                        {lineNumber}
                      </button>
                      {html ? (
                        <span
                          class="file-preview-code-text"
                          dangerouslySetInnerHTML={{ __html: html }}
                        />
                      ) : (
                        <span class="file-preview-code-text">{line || ' '}</span>
                      )}
                    </div>
                  );
                })}
              </div>
            )}
            {loadedFile.truncated && (
              <div class="file-preview-truncated" role="note">
                Showing the first 512 KiB of {formatBytes(loadedFile.size)}.
              </div>
            )}
          </>
        )}
      </div>
    </Overlay>
  );
}
