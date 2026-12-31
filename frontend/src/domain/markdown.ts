import {
  isDocumentMedia,
  publishedMediaDownloadURL,
  trustedPublishedMediaURL,
  type DocumentMediaKind,
} from './published-media';
import DOMPurify from 'dompurify';
import { Marked, Renderer } from 'marked';

import {
  createLinkRenderer,
  escapeHTML,
  externalLink,
  markdownHooks,
  scrollableTable,
} from './markdown-hooks';
import { hydrateFileLinkSlots, type ParsedFileLink } from './file-links';
import { audioMediaHTML } from './audio-media';
import { iconHTML } from '../components/Icon';

const chatMarkdown = new Marked({ gfm: true, breaks: true, ...markdownHooks });

// User prompts are Markdown, not HTML documents. Keep pasted tags visible and
// turn images into explicit links so displaying history never fetches user media.
const userMarkdown = new Marked(markdownHooks, {
  gfm: true,
  breaks: true,
  tokenizer: { html: () => undefined, tag: () => undefined },
  renderer: {
    html: ({ text }) => escapeHTML(text),
    image: externalLink,
  },
  walkTokens(this: Marked, token) {
    if (token.type !== 'link' || !token.tokens) return;
    // A linked badge should keep its outer destination, not create nested links.
    this.walkTokens(token.tokens, (child) => {
      if (child.type === 'image')
        Object.assign(child, { type: 'text', text: child.text || child.href, tokens: undefined });
    });
  },
});

// Keep math delimiters intact until the optional KaTeX pass. Placeholders are
// escaped text, never HTML, so sanitizer policy remains authoritative.
function protectMath(source: string): { source: string; values: string[] } {
  const values: string[] = [];
  const protectedSource = source.replace(
    /^\$\$[ \t]*\n[\s\S]*?\n[ \t]*\$\$(?=\n|$)|\\\([\s\S]*?\\\)|\\\[[\s\S]*?\\\]/gm,
    (value) => {
      const index = values.push(value) - 1;
      return `TERM_LLM_MATH_${index}_TOKEN`;
    },
  );
  return { source: protectedSource, values };
}

// A table column can't be narrower than its longest unbreakable text. Long tokens
// (paths, URLs, hashes) get optional break points (<wbr>, which copies as nothing),
// so their column can narrow to one chunk instead of the whole token, while words
// stay whole. Short hyphenated runs (IDs, dates) are kept on one line instead, so a
// narrow column doesn't wrap "T-101" at its hyphen. Only printable ASCII runs count:
// tokens are ASCII, and cutting other text could split a character (an emoji) in half.
const TABLE_RUN = /[!-~]+/g;
const TABLE_TOKEN_LENGTH = 20;
const TABLE_TOKEN_CHUNK = 20;
// The token's own boundaries: after a separator, hyphen or underscore (never inside
// "//"), before a dot, and at camelCase humps.
const TABLE_TOKEN_BOUNDARY = /(?<=[/?&#=_-])(?!\/)|(?<=[a-z\d])(?=\.)|(?<=[a-z])(?=[A-Z])/;

function tableTokenPieces(token: string): string[] {
  const pieces: string[] = [];
  // Prefer the token's own boundaries, then split what is still long into even chunks.
  for (const segment of token.split(TABLE_TOKEN_BOUNDARY)) {
    const count = Math.ceil(segment.length / TABLE_TOKEN_CHUNK);
    const size = Math.ceil(segment.length / count);
    for (let start = 0; start < segment.length; start += size)
      pieces.push(segment.slice(start, start + size));
  }
  return pieces;
}

function addTableTokenBreaks(cell: Element): void {
  const doc = cell.ownerDocument;
  const walker = doc.createTreeWalker(cell, NodeFilter.SHOW_TEXT);
  const nodes: Text[] = [];
  while (walker.nextNode()) nodes.push(walker.currentNode as Text);
  for (const node of nodes) {
    // Math is matched as text when it is typeset later; a break inside would stop that.
    if (/\\\(|\\\[|\$\$/.test(node.data)) continue;
    const runs = [...node.data.matchAll(TABLE_RUN)].filter(
      ([run]) => run.length >= TABLE_TOKEN_LENGTH || run.includes('-'),
    );
    if (!runs.length) continue;
    const fragment = doc.createDocumentFragment();
    let last = 0;
    for (const match of runs) {
      fragment.append(node.data.slice(last, match.index));
      if (match[0].length < TABLE_TOKEN_LENGTH) {
        const keep = doc.createElement('span');
        keep.className = 'markdown-table-nowrap';
        keep.textContent = match[0];
        fragment.append(keep);
      } else {
        tableTokenPieces(match[0]).forEach((piece, index) => {
          if (index) fragment.append(doc.createElement('wbr'));
          fragment.append(piece);
        });
      }
      last = match.index + match[0].length;
    }
    fragment.append(node.data.slice(last));
    node.replaceWith(fragment);
  }
}

export function sanitizeMarkdownHTML(
  source: string,
  variant: 'chat' | 'document' = 'chat',
): string {
  const sanitized = DOMPurify.sanitize(source, {
    USE_PROFILES: { html: true },
    ADD_ATTR: ['target', 'rel', 'data-language'],
    FORBID_TAGS: [
      'style',
      'script',
      'iframe',
      'object',
      'embed',
      'form',
      'input',
      'button',
      ...(variant === 'chat' ? ['audio', 'source'] : []),
    ],
    FORBID_ATTR: [
      'style',
      'srcdoc',
      'onerror',
      'onload',
      'data-frame-markup-reference',
      'data-frame-markup-active',
      'data-frame-markup-hidden',
      'data-file-path',
      'data-file-line',
      'data-file-end-line',
    ],
    ALLOW_UNKNOWN_PROTOCOLS: false,
  });
  if (!/<(?:ol|table)\b/i.test(sanitized)) return sanitized;

  // Only add trusted layout values after sanitization; model-provided styles stay forbidden.
  const root = document.createElement('template');
  root.innerHTML = sanitized;
  for (const cell of root.content.querySelectorAll('th, td')) addTableTokenBreaks(cell);
  for (const list of root.content.querySelectorAll('ol')) {
    const items = [...list.children].filter(
      (child): child is HTMLLIElement => child.tagName === 'LI',
    );
    const step = list.reversed ? -1 : 1;
    let number = list.hasAttribute('start') ? list.start : list.reversed ? items.length : 1;
    let characters = 1;
    for (const item of items) {
      if (item.hasAttribute('value')) number = item.value;
      characters = Math.max(characters, String(number).length);
      number += step;
    }
    // Allow for the decimal suffix and the space between marker and content.
    list.style.setProperty('--list-marker-width', `${characters + 2}ch`);
  }
  return root.innerHTML;
}

export interface MarkdownMediaTarget {
  url: string;
  type: 'image' | 'video' | 'audio' | DocumentMediaKind;
  name?: string;
  caption?: string;
}

export type MarkdownMediaResolver = (reference: string) => MarkdownMediaTarget | undefined;

function mediaRenderer(
  resolveMedia: MarkdownMediaResolver,
  mediaSlots: Map<string, string>,
  streaming: boolean,
): Renderer {
  const renderer = new Renderer();
  renderer.link = externalLink;
  renderer.table = scrollableTable;
  const defaultImage = renderer.image.bind(renderer);
  renderer.image = function (token) {
    const prefix = 'term-llm-media://';
    if (!token.href.startsWith(prefix)) return defaultImage(token);
    const label = token.text.trim() || 'Media';
    const reference = token.href.slice(prefix.length).trim().toLowerCase();
    const media = /^[a-f0-9]{32}$/.test(reference) ? resolveMedia(reference) : undefined;
    const kind = media?.type;
    const card = kind === 'audio' || isDocumentMedia(kind) ? kind : undefined;
    const trusted = media && trustedPublishedMediaURL(media.url, card);
    if (!media || (card && !trusted))
      return `<span class="media-reference-missing">[${escapeHTML(label)} unavailable]</span>`;
    let content: string;
    if (kind === 'image' || kind === 'video') {
      const src = escapeHTML(media.url);
      const escapedLabel = escapeHTML(label);
      const video = kind === 'video';
      const player = video
        ? `<video src="${src}" controls playsinline preload="metadata" aria-label="${escapedLabel}"></video>`
        : `<img src="${src}" alt="${escapedLabel}">`;
      if (!trusted) return player;
      // Upgrade only published video toolbars, before any copy/share gesture.
      if (video) void import('../components/video-file-toolbar').catch(() => {});
      const actions = video
        ? `<video-file-toolbar class="inline-video-actions" role="group" aria-label="Video actions"><a class="icon-btn" href="${escapeHTML(publishedMediaDownloadURL(media.url, media.name || ''))}" download aria-label="Download video" title="Download video">${iconHTML('download')}</a></video-file-toolbar>`
        : '';
      content = `<span${video ? ' class="inline-video-media"' : ''} data-frame-markup-reference="${reference}">${player}${actions}</span>`;
    } else if (kind === 'audio') {
      content = audioMediaHTML({ ...media, label: token.text });
    } else {
      content = `<button type="button" class="btn"${streaming ? ' disabled' : ''}${kind !== 'html' ? ' data-auto-preview' : ''} data-media-reference="${reference}">Preview: ${escapeHTML(token.text.trim() || media.caption || media.name || 'Document')}</button>`;
    }
    // Slot contents (including app-owned SVG icons) are restored after sanitization.
    const placeholder = `TERM_LLM_MEDIA_${crypto.getRandomValues(new Uint32Array(4)).join('-')}_TOKEN`;
    mediaSlots.set(placeholder, content);
    return `<span data-media-placeholder="${placeholder}"></span>`;
  };
  return renderer;
}

export function renderMarkdown(
  source: string,
  resolveMedia?: MarkdownMediaResolver,
  variant: 'chat' | 'streaming' | 'user' = 'chat',
): string {
  const math = protectMath(source || '');
  const mediaSlots = new Map<string, string>();
  const fileLinkSlots = new Map<string, ParsedFileLink>();
  const linkRenderer = createLinkRenderer(fileLinkSlots);
  let renderer: Renderer;
  if (resolveMedia && variant !== 'user') {
    renderer = mediaRenderer(resolveMedia, mediaSlots, variant === 'streaming');
    renderer.link = linkRenderer;
  } else {
    renderer = new Renderer();
    renderer.link = linkRenderer;
    renderer.table = scrollableTable;
    if (variant === 'user') {
      renderer.html = ({ text }) => escapeHTML(text);
      renderer.image = linkRenderer;
    }
  }
  let rendered = (variant === 'user' ? userMarkdown : chatMarkdown).parse(math.source, {
    async: false as const,
    renderer,
  });
  rendered = rendered.replace(/TERM_LLM_MATH_(\d+)_TOKEN/g, (_match, index: string) =>
    escapeHTML(math.values[Number(index)] || ''),
  );
  const sanitized = sanitizeMarkdownHTML(rendered);
  if (!mediaSlots.size && !fileLinkSlots.size) return sanitized;
  // Template contents stay inert: ordinary images must not fetch during this pass.
  const root = document.createElement('template');
  root.innerHTML = sanitized;
  const linkedCards = new Map<HTMLAnchorElement, ChildNode>();
  for (const slot of root.content.querySelectorAll<HTMLElement>('[data-media-placeholder]')) {
    const placeholder = slot.dataset.mediaPlaceholder || '';
    const card = mediaSlots.get(placeholder);
    if (!card || slot.closest('pre,code,textarea')) continue;
    const template = document.createElement('template');
    template.innerHTML = card;
    const anchor = slot.closest('a');
    if (anchor && !template.content.querySelector('[data-frame-markup-reference] > img')) {
      // Do not create nested anchors or let native controls activate the model link.
      // Keep multiple cards from the same link in their original occurrence order.
      const lastCard = template.content.lastChild!;
      (linkedCards.get(anchor) || anchor).after(template.content);
      linkedCards.set(anchor, lastCard);
      slot.remove();
    } else slot.replaceWith(template.content);
    // Each generated placeholder can be consumed only once.
    mediaSlots.delete(placeholder);
  }
  hydrateFileLinkSlots(root.content, fileLinkSlots);
  return root.innerHTML;
}

// Bound synchronous highlighting work; larger blocks retain their full plain text.
// Measured in UTF-16 code units, including the rendered code's trailing newline.
const MAX_HIGHLIGHT_CHARACTERS = 50_000;
let highlightPromise: Promise<typeof import('./rich-highlight')> | null = null;
let katexPromise: Promise<typeof import('./rich-katex')> | null = null;

function highlightLanguage(block: HTMLElement): string {
  if (block.dataset.highlighted) return '';
  const language = [...block.classList]
    .map((name) => /^language-(.+)$/.exec(name)?.[1] || '')
    .find(Boolean);
  if (!language) return '';
  const source = block.textContent || '';
  if (source.length > MAX_HIGHLIGHT_CHARACTERS) return '';
  // A compact array can produce thousands of spans even under the line
  // length limit. Cap per-line separators as a cheap proxy for token count.
  if (language.toLowerCase() === 'json' && source.length > 1024) {
    for (const line of source.split('\n')) {
      if (
        line.length > 16 * 1024 ||
        (line.length > 1024 && (line.match(/[,:]/g)?.length ?? 0) > 1024)
      )
        return '';
    }
  }
  return language;
}

export function needsHighlight(root: HTMLElement): boolean {
  return [...root.querySelectorAll<HTMLElement>('pre code')].some((block) =>
    Boolean(highlightLanguage(block)),
  );
}
export function needsKatex(value: string): boolean {
  return /\$\$[\s\S]+?\$\$|\\\[[\s\S]+?\\\]|\\\(.+?\\\)/.test(value);
}

export async function decorateRichContent(
  root: HTMLElement,
  source: string,
  current: () => boolean = () => true,
): Promise<void> {
  // Wait for every dependency before touching the DOM, so code and math do not
  // arrive as independent visual layers. A failed optional renderer falls back
  // to sanitized plain content, rather than leaving the presentation pending.
  const [code, math] = await Promise.all([
    needsHighlight(root)
      ? (highlightPromise ||= import('./rich-highlight'))
          .then(({ prepareCode }) => prepareCode(root, highlightLanguage))
          .catch(() => null)
      : null,
    needsKatex(source) ? (katexPromise ||= import('./rich-katex')).catch(() => null) : null,
  ]);
  if (!current()) return;
  code?.();
  math?.decorateMath(root);
}

export function isVideoPreviewLink(anchor: HTMLAnchorElement): boolean {
  return (
    !anchor.hasAttribute('download') &&
    !anchor.closest('.audio-media-card') &&
    /\.(?:mp4|webm|mov|ogv)(?:[?#].*)?$/i.test(anchor.href)
  );
}
export function decorateRenderedAssets(
  root: HTMLElement,
  rebase?: (value: string) => string,
): void {
  if (rebase)
    root
      .querySelectorAll<HTMLImageElement | HTMLMediaElement>('img[src],audio[src],video[src]')
      .forEach((asset) => {
        const raw = asset.getAttribute('src') || asset.src;
        const next = rebase(raw);
        if (next !== raw) asset.src = next;
      });
  root.querySelectorAll<HTMLAnchorElement>('a[href]').forEach((anchor) => {
    const raw = anchor.getAttribute('href') || '';
    if (rebase && /^(?:\/|https?:)/i.test(raw)) anchor.href = rebase(raw);
    if (isVideoPreviewLink(anchor)) {
      anchor.classList.add('video-link');
      if (!anchor.querySelector('[data-icon="play"]'))
        anchor.insertAdjacentHTML('beforeend', iconHTML('play'));
    }
  });
}
