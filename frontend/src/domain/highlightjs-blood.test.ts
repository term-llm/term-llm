import { describe, expect, it } from 'vitest';
import { decorateRichContent, renderMarkdown } from './markdown';
import { highlight, highlightDiffLine, highlightLines, loadLanguage } from './rich-highlight';

describe('Blood syntax highlighting', () => {
  it('loads the Blood grammar on demand and highlights fenced code blocks', async () => {
    const source = [
      'namespace shop.cart',
      '',
      '/// A line item.',
      '@derive(Copy, Eq)',
      'pub struct Line {',
      '    sku: str',
      '    qty: u64 = 16_777_216',
      '}',
      '',
      'const MAX_LINES: u64 = 0x10u64',
      '',
      'pub fn Line.total(l: Line) -> u64 needs { std.sys.Clock } fails { NotFound } {',
      '    // compute total',
      '    let msg = "hi $name (${l.qty + 1}) $$raw\\n"',
      '    let raw = r#"no $interp here"#',
      '    let bytes = b"AB\\x00"',
      "    let ch: u8 = '\\n'",
      '    let kw = r#if',
      '    if l.qty is .Some(v) {',
      '        for i in 0..v {',
      '            if i == 0 { continue }',
      '        }',
      '    }',
      '    l.qty * 3',
      '}',
    ].join('\n');

    const root = document.createElement('div');
    root.innerHTML = renderMarkdown(`\`\`\`blood\n${source}\n\`\`\``);
    await decorateRichContent(root, '');

    const block = root.querySelector('code')!;
    expect(block).toHaveClass('hljs');
    expect(block.dataset.highlighted).toBe('yes');
    expect(block.textContent).toBe(`${source}\n`);

    const byClass = (selector: string) =>
      [...block.querySelectorAll(selector)].map((el) => el.textContent);

    expect(byClass('.hljs-keyword')).toEqual(
      expect.arrayContaining([
        'namespace',
        'pub',
        'struct',
        'const',
        'fn',
        'needs',
        'fails',
        'let',
        'if',
        'is',
        'for',
        'in',
        'continue',
      ]),
    );
    expect(byClass('.hljs-type')).toEqual(expect.arrayContaining(['str', 'u64', 'u8']));
    expect(byClass('.hljs-meta')).toContain('@derive');
    expect(byClass('.hljs-comment')).toEqual(['/// A line item.', '// compute total']);
    expect(byClass('.hljs-title.class_')).toEqual(expect.arrayContaining(['Line']));
    expect(byClass('.hljs-title.function_')).toEqual(expect.arrayContaining(['total']));
    expect(byClass('.hljs-symbol')).toContain('Some');
    expect(byClass('.hljs-number')).toEqual(
      expect.arrayContaining(['16_777_216', '0x10u64', '0', '3']),
    );
    expect(byClass('.hljs-subst')).toEqual(expect.arrayContaining(['$name', '${l.qty + 1}']));
    expect(byClass('.hljs-built_in')).toContain('NotFound');
    // Raw identifier r#if must not be highlighted as a keyword.
    expect(byClass('.hljs-keyword')).not.toContain('r#if');
  });

  it('highlights package.blood, diff lines, and balanced multiline strings', async () => {
    await loadLanguage('blood');
    expect(highlight.getLanguage('blood')).toBeTruthy();

    const diffHtml = highlightDiffLine('pub fn main() -> u8 { 0 }', 'blood');
    expect(diffHtml).toContain('hljs-keyword');
    expect(diffHtml).toContain('hljs-title function_');
    expect(diffHtml).toContain('hljs-type');

    const pkgLines = highlightLines(
      'Package {\n    name: "app"\n    deps: [Dep { name: "http", source: .Blood }]\n}',
      'blood',
    );
    expect(pkgLines).toHaveLength(4);
    expect(pkgLines[0]).toContain('Package');
    expect(pkgLines[1]).toContain('hljs-string');
    expect(pkgLines[2]).toContain('hljs-symbol');

    const tripleLines = highlightLines('let s = """\nhello $name\n"""\nlet ok = true', 'blood');
    expect(tripleLines).toHaveLength(4);
    expect(tripleLines[0]).toContain('hljs-string');
    expect(tripleLines[1]).toContain('hljs-subst');
    expect(tripleLines[3]).toContain('hljs-literal');
  });

  it('handles edge cases without misclassifying dot members or ranges', async () => {
    await loadLanguage('blood');

    const rangeHtml = highlightDiffLine('for i in 0..=10 { x.default }', 'blood');
    expect(rangeHtml).toContain('<span class="hljs-number">0</span>');
    expect(rangeHtml).toContain('<span class="hljs-operator">..=</span>');
    expect(rangeHtml).not.toContain('<span class="hljs-keyword">default</span>');

    const allCall = highlightDiffLine('let all = xs.all { x => x > 0 }', 'blood');
    expect(allCall).not.toContain('<span class="hljs-keyword">all</span>');

    const allBlock = highlightDiffLine('all { a(), b() }', 'blood');
    expect(allBlock).toContain('<span class="hljs-keyword">all</span>');

    const selfHtml = highlightDiffLine('type Percent = u64 where self <= 100', 'blood');
    expect(selfHtml).toContain('<span class="hljs-variable language_">self</span>');
    expect(selfHtml).toContain('<span class="hljs-title class_">Percent</span>');
  });
});
