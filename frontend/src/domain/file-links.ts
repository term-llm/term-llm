import { iconHTML, type IconName } from '../components/Icon';

export interface ParsedFileLink {
  path: string;
  line?: number;
  endLine?: number;
  isDirHint?: boolean;
}

const FILE_SCHEME = /^file:/i;
const FRAG_LINES = /^L?(\d+)(?:C\d+)?(?:-L?(\d+)(?:C\d+)?)?$/i;
const PATH_LINES = /:(\d+)(?:-(\d+)|:(\d+))?$/;

export const isFileScheme = (href: string): boolean => FILE_SCHEME.test(String(href || '').trim());

function posInt(value: string | undefined): number | undefined {
  if (!value) return undefined;
  const n = Number.parseInt(value, 10);
  return Number.isSafeInteger(n) && n > 0 ? n : undefined;
}

function normalizeRange(a: number | undefined, b: number | undefined) {
  if (!a) return {};
  if (!b || b === a) return { line: a };
  return b > a ? { line: a, endLine: b } : { line: b, endLine: a };
}

/** Parses a local `file://` URL into a filesystem path and optional 1-based line range. */
export function parseFileLink(rawHref: string): ParsedFileLink | null {
  const trimmed = String(rawHref || '').trim();
  if (!isFileScheme(trimmed)) return null;
  let rest = trimmed.slice(5);
  if (!rest.startsWith('//')) return null;
  rest = rest.slice(2);

  const hash = rest.indexOf('#');
  const fragment = hash >= 0 ? rest.slice(hash + 1) : '';
  const beforeHash = hash >= 0 ? rest.slice(0, hash) : rest;
  const query = beforeHash.indexOf('?');
  const authAndPath = query >= 0 ? beforeHash.slice(0, query) : beforeHash;

  const slash = authAndPath.indexOf('/');
  if (slash < 0) return null;
  const host = authAndPath.slice(0, slash).toLowerCase();
  if (host !== '' && host !== 'localhost') return null;

  let decoded: string;
  try {
    decoded = decodeURIComponent(authAndPath.slice(slash));
  } catch {
    return null;
  }
  if (!decoded || decoded.includes('\0')) return null;
  if (/^\/[A-Za-z]:\//.test(decoded)) decoded = decoded.slice(1);

  const isDirHint = decoded.length > 1 && decoded.endsWith('/');
  let path = isDirHint ? decoded.replace(/\/+$/, '') : decoded;
  if (!path) return null;

  const fragMatch = FRAG_LINES.exec(fragment.trim());
  let range = fragMatch ? normalizeRange(posInt(fragMatch[1]), posInt(fragMatch[2])) : {};
  if (range.line === undefined) {
    const suffix = PATH_LINES.exec(path);
    const prefix = suffix ? path.slice(0, suffix.index) : '';
    if (suffix && prefix && !/^[A-Za-z]$/.test(prefix) && !prefix.endsWith('/')) {
      path = prefix;
      range = normalizeRange(posInt(suffix[1]), posInt(suffix[2]));
    }
  }
  return { path, ...range, ...(isDirHint ? { isDirHint: true } : {}) };
}

export function formatFileLocation(
  target: Pick<ParsedFileLink, 'path' | 'line' | 'endLine'>,
): string {
  if (!target.line) return target.path;
  return target.endLine && target.endLine > target.line
    ? `${target.path}:${target.line}-${target.endLine}`
    : `${target.path}:${target.line}`;
}

export function formatLineRangeBadge(line?: number, endLine?: number): string {
  if (!line) return '';
  return endLine && endLine > line ? `:${line}–${endLine}` : `:${line}`;
}

export function labelHasLineInfo(labelText: string, line: number): boolean {
  const text = labelText.trim();
  return (
    Boolean(text) && new RegExp(`(?::|#L?|\\blines?\\s+)${line}(?:\\b|[-–:,])`, 'i').test(text)
  );
}

export function fileLinkIconName(path: string, isDirHint = false): IconName {
  if (isDirHint || path.endsWith('/')) return 'folder';
  const base = path.split(/[\\/]/).pop()?.toLowerCase() || '';
  if (/\.(?:md|markdown|mdx)$/.test(base)) return 'markdown';
  if (/\.(?:csv|tsv)$/.test(base)) return 'file-table';
  if (/\.(?:txt|log|rst|adoc)$/.test(base)) return 'file-text';
  if (/\.[a-z0-9]+$/.test(base) || /^(?:makefile|dockerfile|gemfile|rakefile)/.test(base))
    return 'file-code';
  return 'file';
}

export function hydrateFileLinkSlots(
  root: ParentNode,
  fileLinkSlots: Map<string, ParsedFileLink>,
): void {
  if (!fileLinkSlots.size) return;
  const doc = root instanceof Document ? root : root.ownerDocument || document;
  for (const slot of root.querySelectorAll<HTMLElement>('[data-file-link-slot]')) {
    const token = slot.dataset.fileLinkSlot || '';
    const parsed = fileLinkSlots.get(token);
    if (!parsed || slot.closest('pre,code,textarea,a,button')) continue;
    fileLinkSlots.delete(token);

    const button = doc.createElement('button');
    button.type = 'button';
    button.className = 'file-link';
    button.dataset.filePath = parsed.path;
    if (parsed.line !== undefined) button.dataset.fileLine = String(parsed.line);
    if (parsed.endLine !== undefined) button.dataset.fileEndLine = String(parsed.endLine);
    button.title = formatFileLocation(parsed);
    button.insertAdjacentHTML(
      'beforeend',
      iconHTML(fileLinkIconName(parsed.path, parsed.isDirHint)),
    );

    const label = doc.createElement('span');
    label.className = 'file-link-label';
    while (slot.firstChild) label.append(slot.firstChild);
    if (!(label.textContent || '').trim())
      label.textContent = parsed.path.split(/[\\/]/).pop() || parsed.path;
    button.append(label);

    if (parsed.line !== undefined && !labelHasLineInfo(label.textContent || '', parsed.line)) {
      const lines = doc.createElement('span');
      lines.className = 'file-link-lines';
      lines.textContent = formatLineRangeBadge(parsed.line, parsed.endLine);
      button.append(lines);
    }
    slot.replaceWith(button);
  }
}
