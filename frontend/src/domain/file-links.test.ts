import { describe, expect, it } from 'vitest';
import {
  fileLinkIconName,
  formatFileLocation,
  formatLineRangeBadge,
  labelHasLineInfo,
  parseFileLink,
} from './file-links';
import { renderMarkdown } from './markdown';
import { markdownDocumentBlocks } from './markdown-document';

describe('parseFileLink', () => {
  it('parses POSIX, localhost, encoded, Windows, and directory file URLs', () => {
    expect(parseFileLink('file:///Users/sam/repo/main.go')).toEqual({
      path: '/Users/sam/repo/main.go',
    });
    expect(parseFileLink('file://localhost/Users/sam/repo/main.go#L12')).toEqual({
      path: '/Users/sam/repo/main.go',
      line: 12,
    });
    expect(parseFileLink('file:///Users/sam/my%20repo/notes.md#L10-L20')).toEqual({
      path: '/Users/sam/my repo/notes.md',
      line: 10,
      endLine: 20,
    });
    expect(parseFileLink('file:///Users/sam/repo/a.ts#L5C3-L9C12')).toEqual({
      path: '/Users/sam/repo/a.ts',
      line: 5,
      endLine: 9,
    });
    expect(parseFileLink('file:///Users/sam/repo/a.go:42')).toEqual({
      path: '/Users/sam/repo/a.go',
      line: 42,
    });
    expect(parseFileLink('file:///Users/sam/repo/a.go:42-50')).toEqual({
      path: '/Users/sam/repo/a.go',
      line: 42,
      endLine: 50,
    });
    expect(parseFileLink('file:///Users/sam/repo/a.go:42:7')).toEqual({
      path: '/Users/sam/repo/a.go',
      line: 42,
    });
    expect(parseFileLink('file:///C:/Users/sam/app.go#L3')).toEqual({
      path: 'C:/Users/sam/app.go',
      line: 3,
    });
    expect(parseFileLink('file:///Users/sam/repo/internal/config/')).toEqual({
      path: '/Users/sam/repo/internal/config',
      isDirHint: true,
    });
  });

  it('rejects remote hosts, NUL bytes, malformed escapes, and non-file schemes', () => {
    expect(parseFileLink('file://evil.example/share/secret.txt')).toBeNull();
    expect(parseFileLink('file:///tmp/bad%00path')).toBeNull();
    expect(parseFileLink('file:///tmp/%ZZinvalid')).toBeNull();
    expect(parseFileLink('https://example.com/file.go')).toBeNull();
    expect(parseFileLink('javascript:alert(1)')).toBeNull();
  });

  it('formats locations, line badges, and file icons', () => {
    expect(formatFileLocation({ path: '/a/b.go' })).toBe('/a/b.go');
    expect(formatFileLocation({ path: '/a/b.go', line: 7 })).toBe('/a/b.go:7');
    expect(formatFileLocation({ path: '/a/b.go', line: 7, endLine: 15 })).toBe('/a/b.go:7-15');
    expect(formatLineRangeBadge(7)).toBe(':7');
    expect(formatLineRangeBadge(7, 15)).toBe(':7–15');
    expect(labelHasLineInfo('b.go:7', 7)).toBe(true);
    expect(labelHasLineInfo('b.go', 7)).toBe(false);
    expect(fileLinkIconName('/a/b.go')).toBe('file-code');
    expect(fileLinkIconName('/a/README.md')).toBe('markdown');
    expect(fileLinkIconName('/a/data.csv')).toBe('file-table');
    expect(fileLinkIconName('/a/dir', true)).toBe('folder');
  });
});

describe('markdown file:// link rendering and security', () => {
  it('renders local file:// links as interactive buttons in chat, streaming, user, and document modes', () => {
    const source =
      'See [notes.md](file:///repo/docs/notes.md#L10-L20) and [dir/](file:///repo/dir/).';
    const outputs = [
      renderMarkdown(source, undefined, 'chat'),
      renderMarkdown(source, undefined, 'streaming'),
      renderMarkdown(source, undefined, 'user'),
      markdownDocumentBlocks(source)
        .map((block) => block.html)
        .join(''),
    ];
    for (const html of outputs) {
      const root = document.createElement('div');
      root.innerHTML = html;
      expect(root.querySelectorAll('a')).toHaveLength(0);
      const buttons = root.querySelectorAll<HTMLButtonElement>('button.file-link');
      expect(buttons).toHaveLength(2);
      expect(buttons[0].dataset.filePath).toBe('/repo/docs/notes.md');
      expect(buttons[0].dataset.fileLine).toBe('10');
      expect(buttons[0].dataset.fileEndLine).toBe('20');
      expect(buttons[0].title).toBe('/repo/docs/notes.md:10-20');
      expect(buttons[0].querySelector('.file-link-label')?.textContent).toBe('notes.md');
      expect(buttons[0].querySelector('.file-link-lines')?.textContent).toBe(':10–20');
      expect(buttons[0].querySelector('[data-icon="markdown"]')).not.toBeNull();
      expect(buttons[1].dataset.filePath).toBe('/repo/dir');
      expect(buttons[1].querySelector('[data-icon="folder"]')).not.toBeNull();
    }
  });

  it('does not duplicate line numbers already present in the link label', () => {
    const root = document.createElement('div');
    root.innerHTML = renderMarkdown('[main.go:42](file:///repo/main.go#L42)');
    const button = root.querySelector<HTMLButtonElement>('button.file-link')!;
    expect(button.querySelector('.file-link-label')?.textContent).toBe('main.go:42');
    expect(button.querySelector('.file-link-lines')).toBeNull();
  });

  it('sanitizes XSS inside labels and blocks spoofed buttons or file-link attributes', () => {
    const raw = [
      '[<img src=x onerror=alert(1)>safe.go](file:///repo/safe.go)',
      '<button class="file-link" data-file-path="/etc/passwd">spoof</button>',
      '<span data-file-link-slot="TERM_LLM_FILE_FAKE_TOKEN" data-file-path="/etc/passwd">fake</span>',
      '`[code.go](file:///repo/code.go)`',
      '[remote](file://evil.example/share/secret.txt)',
    ].join('\n\n');
    const root = document.createElement('div');
    root.innerHTML = renderMarkdown(raw);
    const buttons = root.querySelectorAll<HTMLButtonElement>('button.file-link');
    expect(buttons).toHaveLength(1);
    expect(buttons[0].dataset.filePath).toBe('/repo/safe.go');
    expect(root.querySelector('[onerror]')).toBeNull();
    expect(root.querySelector('[data-file-path="/etc/passwd"]')).toBeNull();
    expect(root.querySelector('code.file-link-fallback')?.textContent).toBe('remote');
    expect(root.querySelector('a')).toBeNull();
  });
});
