import '../styles/features/syntax-highlight.css';
import type { LanguageFn } from 'highlight.js';
import highlight from 'highlight.js/lib/core';
import javascript from 'highlight.js/lib/languages/javascript';
import typescript from 'highlight.js/lib/languages/typescript';
import json from 'highlight.js/lib/languages/json';
import bash from 'highlight.js/lib/languages/bash';
import go from 'highlight.js/lib/languages/go';
import plaintext from 'highlight.js/lib/languages/plaintext';
import xml from 'highlight.js/lib/languages/xml';
import python from 'highlight.js/lib/languages/python';
import ruby from 'highlight.js/lib/languages/ruby';
import rust from 'highlight.js/lib/languages/rust';
import yaml from 'highlight.js/lib/languages/yaml';
import markdown from 'highlight.js/lib/languages/markdown';
import css from 'highlight.js/lib/languages/css';
import sql from 'highlight.js/lib/languages/sql';
import dockerfile from 'highlight.js/lib/languages/dockerfile';
import ini from 'highlight.js/lib/languages/ini';
import graphql from 'highlight.js/lib/languages/graphql';
import diff from 'highlight.js/lib/languages/diff';

// These languages ship with the highlighter: they cover most chat code, and
// every grammar embedded by another one here (CSS and GraphQL in JavaScript,
// Ruby in YAML) must be present for it to render the same way each time.
highlight.registerLanguage('javascript', javascript);
highlight.registerAliases('js', { languageName: 'javascript' });
highlight.registerLanguage('typescript', typescript);
highlight.registerAliases('ts', { languageName: 'typescript' });
highlight.registerLanguage('json', json);
highlight.registerLanguage('bash', bash);
highlight.registerAliases('sh', { languageName: 'bash' });
highlight.registerLanguage('go', go);
highlight.registerLanguage('plaintext', plaintext);
highlight.registerAliases('text', { languageName: 'plaintext' });
highlight.registerAliases('txt', { languageName: 'plaintext' });
highlight.registerAliases('gitattributes', { languageName: 'plaintext' });
highlight.registerLanguage('xml', xml);
highlight.registerLanguage('python', python);
highlight.registerAliases('py', { languageName: 'python' });
highlight.registerLanguage('ruby', ruby);
highlight.registerAliases('rb', { languageName: 'ruby' });
highlight.registerLanguage('rust', rust);
highlight.registerAliases('rs', { languageName: 'rust' });
highlight.registerLanguage('yaml', yaml);
highlight.registerAliases('yml', { languageName: 'yaml' });
highlight.registerLanguage('markdown', markdown);
highlight.registerAliases('md', { languageName: 'markdown' });
highlight.registerLanguage('css', css);
highlight.registerLanguage('sql', sql);
highlight.registerLanguage('dockerfile', dockerfile);
highlight.registerLanguage('ini', ini);
highlight.registerLanguage('graphql', graphql);
highlight.registerLanguage('diff', diff);

// The default stops at punctuation, reading "c++" and "c#" labels as C.
highlight.configure({ languageDetectRe: /\blanguage-(\S+)/i });

interface OnDemandLanguage {
  name: string;
  load: () => Promise<{ default: LanguageFn }>;
  loading?: Promise<void>;
}

// Every other language is its own small chunk, fetched when code first uses it.
// Each row lists the language's name, then its aliases: highlight.js only learns
// a grammar's aliases once that grammar is registered.
const ON_DEMAND_LANGUAGES: [names: string, load: OnDemandLanguage['load']][] = [
  ['cpp cc c++ h++ hpp hh hxx cxx', () => import('highlight.js/lib/languages/cpp')],
  ['c h', () => import('highlight.js/lib/languages/c')],
  ['csharp cs c#', () => import('highlight.js/lib/languages/csharp')],
  ['java jsp', () => import('highlight.js/lib/languages/java')],
  ['kotlin kt kts ktm ktx', () => import('highlight.js/lib/languages/kotlin')],
  ['php', () => import('highlight.js/lib/languages/php')],
  ['swift', () => import('highlight.js/lib/languages/swift')],
  ['scss', () => import('highlight.js/lib/languages/scss')],
  ['less', () => import('highlight.js/lib/languages/less')],
  ['makefile mk mak make', () => import('highlight.js/lib/languages/makefile')],
  ['lua pluto', () => import('highlight.js/lib/languages/lua')],
  ['powershell pwsh ps ps1', () => import('highlight.js/lib/languages/powershell')],
  ['properties', () => import('highlight.js/lib/languages/properties')],
  ['protobuf proto', () => import('highlight.js/lib/languages/protobuf')],
  ['dart', () => import('highlight.js/lib/languages/dart')],
  ['scala', () => import('highlight.js/lib/languages/scala')],
  ['r', () => import('highlight.js/lib/languages/r')],
  ['elixir ex exs', () => import('highlight.js/lib/languages/elixir')],
  ['erlang erl', () => import('highlight.js/lib/languages/erlang')],
  ['haskell hs', () => import('highlight.js/lib/languages/haskell')],
  [
    'objectivec mm objc obj-c obj-c++ objective-c++',
    () => import('highlight.js/lib/languages/objectivec'),
  ],
  ['cmake cmake.in', () => import('highlight.js/lib/languages/cmake')],
  ['nix nixos', () => import('highlight.js/lib/languages/nix')],
  ['nginx nginxconf', () => import('highlight.js/lib/languages/nginx')],
  ['apache apacheconf', () => import('highlight.js/lib/languages/apache')],
  ['perl pl pm', () => import('highlight.js/lib/languages/perl')],
  ['clojure clj edn', () => import('highlight.js/lib/languages/clojure')],
  ['fsharp fs f#', () => import('highlight.js/lib/languages/fsharp')],
  ['ocaml ml', () => import('highlight.js/lib/languages/ocaml')],
  ['julia', () => import('highlight.js/lib/languages/julia')],
  ['matlab', () => import('highlight.js/lib/languages/matlab')],
  ['fortran f90 f95', () => import('highlight.js/lib/languages/fortran')],
  ['groovy', () => import('highlight.js/lib/languages/groovy')],
  ['gradle', () => import('highlight.js/lib/languages/gradle')],
  ['latex tex', () => import('highlight.js/lib/languages/latex')],
  [
    'handlebars hbs html.hbs html.handlebars htmlbars',
    () => import('highlight.js/lib/languages/handlebars'),
  ],
  ['django jinja', () => import('highlight.js/lib/languages/django')],
  ['twig craftcms', () => import('highlight.js/lib/languages/twig')],
  ['erb', () => import('highlight.js/lib/languages/erb')],
  ['wasm', () => import('highlight.js/lib/languages/wasm')],
  ['x86asm', () => import('highlight.js/lib/languages/x86asm')],
  ['armasm arm', () => import('highlight.js/lib/languages/armasm')],
  ['verilog v sv svh', () => import('highlight.js/lib/languages/verilog')],
  ['vhdl', () => import('highlight.js/lib/languages/vhdl')],
  ['glsl', () => import('highlight.js/lib/languages/glsl')],
  ['awk', () => import('highlight.js/lib/languages/awk')],
  ['tcl tk', () => import('highlight.js/lib/languages/tcl')],
  ['vim', () => import('highlight.js/lib/languages/vim')],
  ['scheme scm', () => import('highlight.js/lib/languages/scheme')],
  ['lisp', () => import('highlight.js/lib/languages/lisp')],
  ['prolog', () => import('highlight.js/lib/languages/prolog')],
  ['elm', () => import('highlight.js/lib/languages/elm')],
  ['crystal cr', () => import('highlight.js/lib/languages/crystal')],
  ['nim', () => import('highlight.js/lib/languages/nim')],
  ['ada', () => import('highlight.js/lib/languages/ada')],
  ['vbnet vb', () => import('highlight.js/lib/languages/vbnet')],
  ['coffeescript coffee cson iced', () => import('highlight.js/lib/languages/coffeescript')],
  [
    'terraform tf hcl',
    () => import('@taga3s/highlightjs-terraform').then(({ definer }) => ({ default: definer })),
  ],
  ['blood', () => import('./highlightjs-blood')],
];

// A Map, because fence labels are model output: "constructor" is not a language.
const onDemand = new Map<string, OnDemandLanguage>();
for (const [names, load] of ON_DEMAND_LANGUAGES) {
  const [name, ...aliases] = names.split(' ');
  const language = { name, load };
  for (const key of [name, ...aliases]) onDemand.set(key, language);
}

/** Whether highlighting can run now; unknown languages have nothing to wait for. */
export function languageReady(language: string): boolean {
  return !onDemand.has(language.toLowerCase()) || Boolean(highlight.getLanguage(language));
}

/**
 * Fetches a language's grammar if it isn't registered yet. Never rejects: code
 * without its grammar stays plain, and the next use tries the download again.
 */
export async function loadLanguage(language: string): Promise<void> {
  if (languageReady(language)) return;
  const entry = onDemand.get(language.toLowerCase())!;
  await (entry.loading ||= entry.load().then(
    (grammar) => highlight.registerLanguage(entry.name, grammar.default),
    () => {
      entry.loading = undefined;
    },
  ));
}

const DIFF_LANGUAGE_ALIASES: Record<string, string> = {
  jsx: 'javascript',
  mjs: 'javascript',
  cjs: 'javascript',
  tsx: 'typescript',
  zsh: 'bash',
  cc: 'cpp',
  cxx: 'cpp',
  hpp: 'cpp',
  h: 'c',
};
export function highlightDiffLine(source: string, language: string): string {
  const name = DIFF_LANGUAGE_ALIASES[language] || language;
  if (!source || !highlight.getLanguage(name)) return '';
  try {
    return highlight.highlight(source, { language: name, ignoreIllegals: true }).value;
  } catch {
    return '';
  }
}

/** Highlights a whole source file and splits into balanced per-line HTML. */
export function highlightLines(source: string, language: string): string[] {
  const html = highlightDiffLine(source, language);
  if (!html) return [];
  const openTags: string[] = [];
  return html.split('\n').map((line) => {
    const prefix = openTags.join('');
    for (const match of line.matchAll(/<(\/?)span\b[^>]*>/g)) {
      if (match[1]) openTags.pop();
      else openTags.push(match[0]);
    }
    return `${prefix}${line}${'</span>'.repeat(openTags.length)}`;
  });
}
export { highlight };

/**
 * Resolves once every grammar these blocks need has settled, to a function that
 * applies the highlighting synchronously.
 */
export async function prepareCode(
  root: HTMLElement,
  highlightLanguage: (block: HTMLElement) => string,
): Promise<() => void> {
  const blocks = [...root.querySelectorAll<HTMLElement>('pre code')];
  await Promise.all(blocks.map((block) => loadLanguage(highlightLanguage(block))));
  return () => decorateCode(root, highlightLanguage);
}

function decorateCode(root: HTMLElement, highlightLanguage: (block: HTMLElement) => string): void {
  root.querySelectorAll<HTMLElement>('pre code').forEach((block) => {
    if (block.dataset.highlighted) return;
    const language = highlightLanguage(block);
    // Never auto-detect unlabelled code or spend highlighting work on huge blocks.
    if (!language || !highlight.getLanguage(language)) {
      block.dataset.highlighted = 'yes';
      return;
    }
    highlight.highlightElement(block);
  });
}
