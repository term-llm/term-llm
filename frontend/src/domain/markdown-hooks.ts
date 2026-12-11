import { Renderer, type MarkedExtension, type Tokens } from 'marked';
import { isFileScheme, parseFileLink, type ParsedFileLink } from './file-links';

export const escapeHTML = (value: unknown): string =>
  String(value || '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');

export function createLinkRenderer(fileLinkSlots?: Map<string, ParsedFileLink>) {
  return function linkRenderer(
    this: Renderer,
    { href, title, tokens }: Pick<Tokens.Link, 'href' | 'title' | 'tokens'>,
  ): string {
    const label = this.parser.parseInline(tokens) || escapeHTML(href);
    const safeTitle = title ? ` title="${escapeHTML(title)}"` : '';
    if (isFileScheme(href)) {
      const parsed = parseFileLink(href);
      if (parsed && fileLinkSlots) {
        const token = `TERM_LLM_FILE_${crypto.getRandomValues(new Uint32Array(4)).join('-')}_TOKEN`;
        fileLinkSlots.set(token, parsed);
        return `<span data-file-link-slot="${token}">${label}</span>`;
      }
      return `<code class="file-link-fallback"${safeTitle}>${label}</code>`;
    }
    return `<a href="${escapeHTML(href)}"${safeTitle} target="_blank" rel="noopener noreferrer">${label}</a>`;
  };
}

export const externalLink = createLinkRenderer();

// Wide tables scroll sideways inside their own box instead of being clipped by
// the message, so columns can size to their content.
export const scrollableTable: Renderer['table'] = function (this: Renderer, token) {
  return `<div class="markdown-table-scroll">${Renderer.prototype.table.call(this, token)}</div>\n`;
};

// Share only rendering policy. Chat and source-mapped documents retain their
// own parser instances, line-break settings, and math protection.
export const markdownHooks: MarkedExtension = {
  renderer: { link: externalLink, table: scrollableTable },
  walkTokens(token) {
    if (token.type === 'del' && !token.raw.startsWith('~~')) {
      const mutable = token as unknown as {
        type: string;
        text: string;
        raw: string;
        tokens?: unknown;
      };
      mutable.type = 'text';
      mutable.text = mutable.raw;
      delete mutable.tokens;
    }
  },
};
