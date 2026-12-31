import { moveNode, preparedHTML, publishMarkdown } from '../domain/markdown-publication';
import { formatFileLocation } from '../domain/file-links';
import { iconHTML } from './Icon';
import { StoreContext } from '../app/context';
import type { AppStore } from '../stores/app-store';
import {
  canMarkMedia,
  mediaMarkupButton,
  syncPreviewMarkup,
  videoCommentButton,
} from './transcript-media';
import { copyText } from '../platform/clipboard';
import {
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from 'preact/hooks';
import {
  analyzeStreamingMarkdown,
  canStreamPlainTextTailIncremental,
  createStreamingState,
  elasticStreamingFrameDelay,
  elasticStreamingStep,
  findNextFencedCodeBlock,
  hasIncrementalGlobalMarkdownSyntax,
  inspectFencedCodeBlock,
  type ActiveFencedCodeBlock,
  type StreamingMarkdownState,
} from '../domain/markdown-streaming';
import {
  decorateRichContent,
  needsHighlight,
  needsKatex,
  decorateRenderedAssets,
  renderMarkdown,
  isVideoPreviewLink,
  type MarkdownMediaResolver,
} from '../domain/markdown';

interface MarkdownProps {
  value: string;
  className?: string;
  streaming?: boolean;
  rebase?: (value: string) => string;
  resolveMedia?: MarkdownMediaResolver;
  onMedia?: (source: string, type: 'image' | 'video', markableName?: string) => void;
  variant?: 'chat' | 'document' | 'user';
  renderedHTML?: string;
  documentPolicy?: (root: HTMLElement) => void;
}

function addCodeCopyButtons(root: HTMLElement): void {
  const blocks = root.matches('pre')
    ? [root as HTMLPreElement, ...root.querySelectorAll('pre')]
    : [...root.querySelectorAll('pre')];
  blocks.forEach((pre) => {
    if (pre.querySelector('.code-copy-btn')) return;
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'code-copy-btn';
    button.title = 'Copy';
    button.setAttribute('aria-label', 'Copy code');
    button.innerHTML = iconHTML('copy');
    pre.append(button);
  });
}

function safePrefixEnd(value: string, requested: number): number {
  let end = Math.max(0, Math.min(value.length, requested));
  const previous = value.charCodeAt(end - 1);
  const next = value.charCodeAt(end);
  if (
    end > 0 &&
    end < value.length &&
    previous >= 0xd800 &&
    previous <= 0xdbff &&
    next >= 0xdc00 &&
    next <= 0xdfff
  )
    end += 1;
  return end;
}

function useAdaptiveStreamingValue(value: string, streaming: boolean): string {
  const [rendered, setRendered] = useState(value);
  const renderedRef = useRef(value);
  const latest = useRef(value);
  latest.current = value;
  const timer = useRef<number | null>(null);
  const lastTick = useRef(performance.now());
  const remainder = useRef(0);

  const publish = useCallback((next: string) => {
    renderedRef.current = next;
    setRendered(next);
  }, []);
  const cancel = useCallback(() => {
    if (timer.current !== null) clearTimeout(timer.current);
    timer.current = null;
  }, []);
  const schedule = useCallback(() => {
    if (timer.current !== null) return;
    timer.current = window.setTimeout(() => {
      timer.current = null;
      const target = latest.current;
      const current = renderedRef.current;
      if (target === current) {
        remainder.current = 0;
        lastTick.current = performance.now();
        return;
      }
      if (!target.startsWith(current)) {
        remainder.current = 0;
        lastTick.current = performance.now();
        publish(target);
        return;
      }

      const now = performance.now();
      const step = elasticStreamingStep(
        target.length - current.length,
        now - lastTick.current,
        remainder.current,
      );
      lastTick.current = now;
      remainder.current = step.remainder;
      const end = safePrefixEnd(target, current.length + step.characters);
      publish(target.slice(0, end));
      if (end < target.length) schedule();
    }, elasticStreamingFrameDelay(latest.current.length));
  }, [publish]);

  useEffect(() => {
    latest.current = value;
    if (!streaming) {
      cancel();
      remainder.current = 0;
      lastTick.current = performance.now();
      if (renderedRef.current !== value) publish(value);
      return;
    }
    if (document.hidden) {
      cancel();
      return;
    }
    if (!value.startsWith(renderedRef.current)) {
      cancel();
      remainder.current = 0;
      lastTick.current = performance.now();
      publish(value);
      return;
    }
    if (value !== renderedRef.current) schedule();
  }, [value, streaming, cancel, publish, schedule]);
  useEffect(() => {
    if (!streaming) return;
    const flushVisibilityTransition = () => {
      cancel();
      remainder.current = 0;
      lastTick.current = performance.now();
      if (renderedRef.current !== latest.current) publish(latest.current);
    };
    document.addEventListener('visibilitychange', flushVisibilityTransition);
    return () => document.removeEventListener('visibilitychange', flushVisibilityTransition);
  }, [streaming, cancel, publish]);
  useEffect(() => () => cancel(), [cancel]);
  return streaming ? rendered : value;
}

// Hide layout whitespace that pre-wrap would draw around an unfinished paragraph.
// Unlike trimEnd()/\s, these ranges preserve content such as non-breaking spaces.
function plainTailDisplayText(source: string): string {
  return source.replace(/^(?:[ \t]*\r?\n)+/, '').replace(/[ \t\r\n]+$/, '');
}

interface ActiveCodeDOM {
  block: ActiveFencedCodeBlock;
  pre: HTMLPreElement;
  code: HTMLElement;
  text: Text;
  renderedThrough: number;
}

/** Publish completed rich content once, prepared off-DOM. Streaming stays incremental. */
function prepareContent(
  root: HTMLElement,
  source: string,
  html: string,
  commit: (prepared: HTMLElement) => void,
  decorate = true,
) {
  const prepared = preparedHTML(html);
  let live = true;
  let deadline: ReturnType<typeof setTimeout> | undefined;
  const publish = () => {
    if (!live) return;
    live = false;
    clearTimeout(deadline);
    commit(prepared);
    root.removeAttribute('aria-busy');
  };
  if (decorate && (needsHighlight(prepared) || needsKatex(source))) {
    root.setAttribute('aria-busy', 'true');
    if (!root.hasChildNodes()) root.textContent = 'Rendering…';
    // Optional chunks must never hold the actual content hostage. A slow
    // dependency publishes a plain fallback once; it does not upgrade later.
    deadline = setTimeout(publish, 250);
    void decorateRichContent(prepared, source, () => live).then(publish, publish);
  } else publish();
  return () => {
    live = false;
    clearTimeout(deadline);
    root.removeAttribute('aria-busy');
  };
}

const loadDocumentPreview = () => import('./html-preview');

class AssistantStreamRenderer {
  readonly root: HTMLDivElement;
  private cancelStatic = () => {};
  private disconnectPreviews?: () => void;
  private revision = 0;
  private markupStore: AppStore | null = null;

  setMarkupStore(store: AppStore | null): void {
    if (this.markupStore === store) return;
    this.markupStore = store;
    if (!this.finalized) return;
    this.syncMarkupButtons(this.root);
    syncPreviewMarkup(this.root, Boolean(store));
  }

  private syncMarkupButtons(root: HTMLElement): void {
    for (const anchor of root.querySelectorAll<HTMLElement>('[data-frame-markup-reference]')) {
      const actions = anchor.querySelector(':scope > .inline-video-actions') || anchor;
      const buttons = actions.querySelectorAll(
        ':scope > :is(.frame-markup-pencil, .video-comment)',
      );
      if (!this.markupStore) {
        buttons.forEach((button) => button.remove());
        continue;
      }
      const source = anchor.querySelector<HTMLVideoElement>(':scope > video');
      if (buttons.length || anchor.closest('a')) continue;
      const media = this.resolveMedia?.(anchor.dataset.frameMarkupReference || '');
      if (!source || !media) continue;
      const name = media.name || source.getAttribute('aria-label') || 'Media';
      actions.prepend(
        mediaMarkupButton(this.markupStore, { source, name, anchor }),
        videoCommentButton(this.markupStore, source, name),
      );
    }
  }

  cancelPending(): void {
    this.cancelStatic();
    this.disconnectPreviews?.();
    this.disconnectPreviews = undefined;
    this.revision += 1;
    this.root.removeAttribute('aria-busy');
  }
  committed: HTMLDivElement | null = null;
  tail: HTMLDivElement | null = null;
  activeCode: ActiveCodeDOM | null = null;
  scanState: StreamingMarkdownState = createStreamingState();
  latestSource = '';
  committedLength = 0;
  tailSource = '';
  tailPlain = false;
  unsafe = false;
  fallback = false;
  finalized = false;
  rebase?: (value: string) => string;
  resolveMedia?: MarkdownMediaResolver;

  constructor(
    root: HTMLDivElement,
    rebase?: (value: string) => string,
    resolveMedia?: MarkdownMediaResolver,
  ) {
    this.root = root;
    this.rebase = rebase;
    this.resolveMedia = resolveMedia;
  }

  setRebase(rebase?: (value: string) => string): void {
    if (this.rebase === rebase) return;
    this.rebase = rebase;
    if (!this.finalized || this.root.querySelector('[data-frame-markup-reference] > video')) {
      // Resolve from the original URL, not a previous callback's rebased path.
      this.unsafe = true;
      this.finalized = false;
    } else if (rebase) decorateRenderedAssets(this.root, rebase);
  }

  setMediaResolver(resolveMedia?: MarkdownMediaResolver): void {
    if (this.resolveMedia === resolveMedia) return;
    this.resolveMedia = resolveMedia;
    this.unsafe = true;
    this.finalized = false;
  }

  private mountDocumentPreviews(root: HTMLElement): void {
    const revision = this.revision;
    if (root.querySelector('[data-auto-preview]'))
      void loadDocumentPreview()
        .then(({ observeDocumentPreviews }) => {
          if (revision !== this.revision) return;
          this.disconnectPreviews?.();
          this.disconnectPreviews = observeDocumentPreviews(root);
        })
        .catch(() => {});
  }

  private decorate(root: HTMLElement, source: string): void {
    addCodeCopyButtons(root);
    this.mountDocumentPreviews(root);
    const revision = this.revision;
    void decorateRichContent(root, source, () => revision === this.revision);
  }

  private createRegions(): void {
    this.cancelPending();
    const committed = document.createElement('div');
    committed.className = 'streaming-stable';
    const tail = document.createElement('div');
    tail.className = 'streaming-tail';
    this.root.replaceChildren(committed, tail);
    this.root.classList.add('streaming-markdown');
    this.root.removeAttribute('data-streaming-fallback');
    this.root.style.removeProperty('white-space');
    this.committed = committed;
    this.tail = tail;
  }

  private finishRegions(): void {
    this.root.classList.remove('streaming-markdown', 'streaming-over-budget');
    this.root.removeAttribute('data-streaming-fallback');
    this.root.style.removeProperty('white-space');
    this.committed = this.tail = this.activeCode = null;
  }

  private renderCanonical(source: string, decorate: boolean): void {
    this.cancelPending();
    const html = renderMarkdown(source, this.resolveMedia, decorate ? 'chat' : 'streaming');
    this.cancelStatic = prepareContent(
      this.root,
      source,
      html,
      (prepared) => {
        decorateRenderedAssets(prepared, this.rebase);
        if (decorate) addCodeCopyButtons(prepared);
        const keepAudio = this.fallback && !this.unsafe && source.startsWith(this.latestSource);
        publishMarkdown(this.root, prepared, keepAudio);
        this.finishRegions();
        if (decorate) {
          this.syncMarkupButtons(this.root);
          this.mountDocumentPreviews(this.root);
        }
      },
      decorate,
    );
  }

  private appendCommittedMarkdown(source: string): void {
    if (!source || !this.committed) return;
    const piece = preparedHTML(renderMarkdown(source, this.resolveMedia, 'streaming'));
    piece.className = 'streaming-stable-piece';
    decorateRenderedAssets(piece, this.rebase);
    publishMarkdown(this.tail!, piece, true, this.committed);
    this.decorate(piece, source);
  }

  private renderTail(source: string): void {
    if (!this.tail) return;
    const plain = canStreamPlainTextTailIncremental(this.scanState, source);
    const text = plain ? plainTailDisplayText(source) : '';
    const node = this.tail.firstChild;
    if (
      plain &&
      this.tailPlain &&
      node?.nodeType === Node.TEXT_NODE &&
      this.tail.childNodes.length === 1
    ) {
      const shown = node as Text;
      if (text.startsWith(shown.data)) shown.appendData(text.slice(shown.data.length));
      else shown.data = text;
    } else if (plain) {
      this.tail.replaceChildren(document.createTextNode(text));
    } else {
      const prepared = preparedHTML(renderMarkdown(source, this.resolveMedia, 'streaming'));
      decorateRenderedAssets(prepared, this.rebase);
      publishMarkdown(this.tail, prepared, true);
    }
    this.tail.className = `streaming-tail${plain ? ' streaming-tail-plain' : ''}`;
    this.tail.style.whiteSpace = plain ? 'pre-wrap' : '';
    this.tailSource = source;
    this.tailPlain = plain;
  }

  private beginCode(block: ActiveFencedCodeBlock): void {
    if (!this.committed || !this.tail) return;
    this.tail.replaceChildren();
    this.tailSource = '';
    const pre = document.createElement('pre');
    const code = document.createElement('code');
    if (block.language) code.classList.add(`language-${block.language}`);
    const text = document.createTextNode('');
    code.append(text);
    pre.append(code);
    this.committed.append(pre);
    this.activeCode = { block, pre, code, text, renderedThrough: block.contentStart };
  }

  private updateActiveCode(source: string, finalized: boolean): boolean {
    const active = this.activeCode;
    if (!active) return false;
    const inspection = inspectFencedCodeBlock(source, active.block, finalized);
    const contentEnd = inspection.closeStart ?? inspection.contentEnd;
    if (contentEnd < active.renderedThrough) {
      this.enterUnsafe(source);
      return true;
    }
    active.text.appendData(source.slice(active.renderedThrough, contentEnd));
    active.renderedThrough = contentEnd;
    if (inspection.closeStart === null || inspection.closeEnd === null) return true;

    this.decorate(active.pre, source.slice(active.block.sourceStart, inspection.closeEnd));
    this.committedLength = inspection.closeEnd;
    this.activeCode = null;
    return false;
  }

  private enterUnsafe(source: string): void {
    this.unsafe = true;
    this.renderCanonical(source, false);
  }

  private renderPlainFallback(source: string): void {
    if (!this.tail) return;
    // Keep already-rendered nodes (including players in the mutable tail). Only
    // new text becomes plain; subsequent tokens never rebuild this snapshot.
    const delta = source.slice(this.committedLength + this.tailSource.length);
    const last = this.tail.lastChild;
    if (last?.nodeType === Node.TEXT_NODE) (last as Text).appendData(delta);
    else this.tail.append(document.createTextNode(delta));
    this.tail.style.whiteSpace = 'pre-wrap';
    this.tailSource = source.slice(this.committedLength);
  }

  private renderIncremental(source: string, finalized = false): void {
    if (this.updateActiveCode(source, finalized)) return;
    if (hasIncrementalGlobalMarkdownSyntax(source)) {
      this.enterUnsafe(source);
      return;
    }
    const analysis = analyzeStreamingMarkdown(source, 1024);

    if (analysis.overBudget) {
      this.fallback = true;
      this.root.classList.add('streaming-markdown', 'streaming-over-budget');
      this.root.dataset.streamingFallback = 'plain';
      this.root.style.whiteSpace = 'pre-wrap';
      this.renderPlainFallback(source);
      return;
    }

    // A buffered answer may close hundreds of fences in one update. Scope
    // full-source analysis to the update, not each fence we consume.
    while (true) {
      const block = findNextFencedCodeBlock(source, this.committedLength) || analysis.activeBlock;
      if (block?.indent) {
        this.enterUnsafe(source);
        return;
      }
      if (!block || block.sourceStart < this.committedLength) break;
      this.appendCommittedMarkdown(source.slice(this.committedLength, block.sourceStart));
      this.committedLength = block.sourceStart;
      this.beginCode(block);
      if (this.updateActiveCode(source, finalized)) return;
    }

    if (analysis.boundary > this.committedLength) {
      this.appendCommittedMarkdown(source.slice(this.committedLength, analysis.boundary));
      this.committedLength = analysis.boundary;
      this.tailSource = '';
    }
    this.renderTail(source.slice(this.committedLength));
  }

  update(source: string): void {
    if (this.finalized) this.unsafe = true;
    this.finalized = false;
    if (!this.unsafe && !this.committed) this.createRegions();
    if (!source.startsWith(this.latestSource)) this.unsafe = true;
    if (this.unsafe) this.renderCanonical(source, false);
    else if (this.fallback) this.renderPlainFallback(source);
    else this.renderIncremental(source);
    this.latestSource = source;
  }

  finalize(source: string): void {
    if (this.finalized && source === this.latestSource) return;
    if (!source.startsWith(this.latestSource)) this.unsafe = true;
    if (
      !this.unsafe &&
      !this.fallback &&
      this.committed &&
      (this.activeCode || source !== this.latestSource)
    )
      this.renderIncremental(source, true);
    if (this.unsafe || this.fallback || !this.committed || !this.tail) {
      this.renderCanonical(source, true);
    } else {
      for (const child of [...this.committed.childNodes]) {
        if (child instanceof HTMLElement && child.classList.contains('streaming-stable-piece'))
          for (const node of [...child.childNodes]) moveNode(this.root, node);
        else moveNode(this.root, child);
      }
      for (const node of [...this.tail.childNodes]) moveNode(this.root, node);
      this.committed.remove();
      this.tail.remove();
      this.finishRegions();
      // Incremental finalization adopts the streaming nodes. Canonical finalization
      // instead publishes fresh, enabled launchers from prepareContent.
      this.root
        .querySelectorAll<HTMLButtonElement>('button[data-media-reference]:disabled')
        .forEach((button) => {
          button.disabled = false;
        });
      this.decorate(this.root, source);
      this.syncMarkupButtons(this.root);
    }
    this.latestSource = source;
    this.finalized = true;
  }
}

export function Markdown({
  value,
  className = 'markdown-body',
  streaming = false,
  rebase,
  resolveMedia,
  onMedia,
  variant = 'chat',
  renderedHTML,
  documentPolicy,
}: MarkdownProps) {
  const renderValue = useAdaptiveStreamingValue(value, variant === 'chat' && streaming);
  const store = useContext(StoreContext);
  const markupAllowed =
    store && resolveMedia && variant === 'chat' && !streaming && canMarkMedia(store);
  const root = useRef<HTMLDivElement>(null);
  const renderer = useRef<AssistantStreamRenderer | null>(null);
  const copyTimers = useRef(new Map<HTMLButtonElement, number>());

  useLayoutEffect(() => {
    const element = root.current;
    if (!element) return;
    if (variant !== 'chat') {
      renderer.current?.cancelPending();
      return prepareContent(
        element,
        renderValue,
        variant === 'user' ? renderMarkdown(renderValue, undefined, 'user') : renderedHTML || '',
        (prepared) => {
          documentPolicy?.(prepared);
          decorateRenderedAssets(prepared);
          addCodeCopyButtons(prepared);
          element.replaceChildren(...prepared.childNodes);
        },
      );
    }
    renderer.current ||= new AssistantStreamRenderer(element, rebase, resolveMedia);
    renderer.current.setMarkupStore(markupAllowed ? store : null);
    renderer.current.setRebase(rebase);
    renderer.current.setMediaResolver(resolveMedia);
    if (streaming) renderer.current.update(renderValue);
    else renderer.current.finalize(renderValue);
  }, [
    renderValue,
    streaming,
    rebase,
    resolveMedia,
    variant,
    renderedHTML,
    documentPolicy,
    store,
    markupAllowed,
  ]);

  useLayoutEffect(() => () => renderer.current?.cancelPending(), []);

  useEffect(() => {
    const timers = copyTimers.current;
    return () => {
      timers.forEach((timer) => clearTimeout(timer));
      timers.clear();
    };
  }, []);

  const handleCodeCopy = async (button: HTMLButtonElement): Promise<void> => {
    const code = button.closest('pre')?.querySelector('code');
    if (!code) return;
    const existingTimer = copyTimers.current.get(button);
    if (existingTimer !== undefined) clearTimeout(existingTimer);
    try {
      await copyText(code.textContent || '');
      if (!button.isConnected) return;
      button.classList.add('copied');
      button.classList.remove('copy-failed');
      button.title = 'Copied';
      button.setAttribute('aria-label', 'Copied');
      button.innerHTML = iconHTML('check');
    } catch {
      if (!button.isConnected) return;
      button.classList.remove('copied');
      button.classList.add('copy-failed');
      button.title = 'Copy failed';
      button.setAttribute('aria-label', 'Copy failed');
    }
    const timer = window.setTimeout(() => {
      button.classList.remove('copied', 'copy-failed');
      button.title = 'Copy';
      button.setAttribute('aria-label', 'Copy code');
      button.innerHTML = iconHTML('copy');
      copyTimers.current.delete(button);
    }, 1_500);
    copyTimers.current.set(button, timer);
  };

  return (
    <div
      ref={root}
      class={className}
      onClick={(event) => {
        const target = event.target as HTMLElement;
        // Raw Markdown buttons are forbidden. Resolve the app-owned button's
        // opaque reference again; never take a preview URL from model markup.
        if (
          variant === 'chat' &&
          !streaming &&
          target instanceof HTMLButtonElement &&
          target.matches('[data-media-reference]')
        ) {
          if (target.disabled) return;
          const media = resolveMedia?.(target.dataset.mediaReference || '');
          if (!media) return;
          const automatic =
            target.hasAttribute('data-auto-opening') && document.activeElement !== target;
          const label = target.textContent;
          target.disabled = true;
          target.setAttribute('aria-busy', 'true');
          void loadDocumentPreview()
            .then(({ openDocumentPreview }) => openDocumentPreview(target, media, automatic, store))
            .catch(() => {
              if (!target.isConnected) return;
              target.disabled = false;
              target.removeAttribute('aria-busy');
              target.textContent = `${label} — failed to load. Click to retry.`;
              target.onclick = () => {
                target.textContent = label;
              };
            });
          return;
        }
        const copyButton = target.closest<HTMLButtonElement>('.code-copy-btn');
        if (copyButton && event.currentTarget.contains(copyButton)) {
          event.preventDefault();
          event.stopPropagation();
          void handleCodeCopy(copyButton);
          return;
        }
        const fileLink = target.closest<HTMLButtonElement>('button.file-link[data-file-path]');
        if (fileLink && event.currentTarget.contains(fileLink)) {
          event.preventDefault();
          event.stopPropagation();
          const path = fileLink.dataset.filePath || '';
          if (!path) return;
          const rawLine = Number.parseInt(fileLink.dataset.fileLine || '', 10);
          const rawEndLine = Number.parseInt(fileLink.dataset.fileEndLine || '', 10);
          const line = Number.isSafeInteger(rawLine) && rawLine > 0 ? rawLine : undefined;
          const endLine =
            line && Number.isSafeInteger(rawEndLine) && rawEndLine > line ? rawEndLine : undefined;
          const label =
            fileLink.querySelector('.file-link-label')?.textContent?.trim() || undefined;
          if (store) store.openFilePreview({ path, line, endLine, label });
          else void copyText(formatFileLocation({ path, line, endLine })).catch(() => {});
          return;
        }
        const audioCard = target.closest('.audio-media-card');
        if (audioCard) {
          const link = target.closest('a');
          if (link && !audioCard.contains(link)) {
            event.preventDefault();
            event.stopPropagation();
          }
          return;
        }
        const image = target.closest('img');
        if (image && onMedia) {
          event.preventDefault();
          event.stopPropagation();
          const src = image.currentSrc || image.src;
          const reference =
            variant === 'chat' && !streaming
              ? image.parentElement?.dataset.frameMarkupReference
              : undefined;
          const media = reference ? resolveMedia?.(reference) : undefined;
          if (media?.type === 'image') onMedia(src, 'image', media.name || image.alt);
          else onMedia(src, 'image');
          return;
        }
        const link = target.closest('a');
        if (link && onMedia && isVideoPreviewLink(link)) {
          event.preventDefault();
          onMedia(link.href, 'video');
        }
      }}
    />
  );
}
