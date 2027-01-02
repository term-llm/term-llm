import type { HLJSApi, Language, Mode } from 'highlight.js';

/** highlight.js grammar for the Blood programming language (.blood). */
export default function blood(hljs: HLJSApi): Language {
  const { regex } = hljs;
  const RAW_IDENT = /(?:r#)?/;
  const IDENT = regex.concat(RAW_IDENT, /[A-Za-z_][A-Za-z0-9_]*/);
  const INT_SUFFIX = /(?:[ui](?:8|16|32|64))?/;

  const BUILT_INS = [
    'Atomic',
    'Box',
    'Bytes',
    'CSize',
    'Channel',
    'Clone',
    'Copy',
    'Discard',
    'Eq',
    'Hash',
    'Map',
    'MutPtr',
    'Mutex',
    'NotFound',
    'Option',
    'Ord',
    'Ordering',
    'Portable',
    'Ptr',
    'Result',
    'Set',
    'Shareable',
    'Shared',
    'Show',
    'Storable',
    'Task',
    'Vec',
    'dbg',
  ];

  const KEYWORDS = {
    $pattern: /[A-Za-z_][A-Za-z0-9_]*/,
    keyword: [
      'assert',
      'break',
      'catch',
      'const',
      'continue',
      'default',
      'defer',
      'else',
      'ensures',
      'enum',
      'errdefer',
      'extern',
      'fail',
      'fails',
      'fn',
      'for',
      'fork',
      'from',
      'if',
      'impl',
      'in',
      'is',
      'layer',
      'let',
      'linear',
      'loop',
      'match',
      'move',
      'mut',
      'namespace',
      'needs',
      'priv',
      'provide',
      'pub',
      'requires',
      'return',
      'scope',
      'service',
      'shareable',
      'struct',
      'test',
      'trait',
      'try',
      'type',
      'view',
      'where',
      'while',
      'with_timeout',
    ],
    type: [
      'bool',
      'buf',
      'f32',
      'f64',
      'i16',
      'i32',
      'i64',
      'i8',
      'simd',
      'str',
      'u16',
      'u32',
      'u64',
      'u8',
    ],
    literal: ['false', 'true'],
    'variable.language': ['self', 'Self'],
    built_in: BUILT_INS,
  };

  const CHAR_ESCAPE: Mode = {
    scope: 'char.escape',
    match: /\\(?:x[0-9a-fA-F]{2}|u\{[0-9a-fA-F_]+\}|[nrt\\'"0])/,
  };

  const ESCAPED_DOLLAR: Mode = {
    scope: 'char.escape',
    match: /\$\$/,
  };

  const INTERP_VAR: Mode = {
    scope: 'subst',
    match: /\$(?:[A-Za-z][A-Za-z0-9_]*|_[A-Za-z0-9_]+)/,
  };

  const INTERP_EXPR: Mode = {
    scope: 'subst',
    begin: /\$\{/,
    end: /\}/,
    keywords: KEYWORDS,
    contains: [],
  };

  const RAW_STRING: Mode = hljs.END_SAME_AS_BEGIN({
    scope: 'string',
    begin: /r(#{0,255})"/,
    end: /"(#{0,255})/,
  });

  const TRIPLE_STRING: Mode = {
    scope: 'string',
    begin: /"""/,
    end: /"""/,
    contains: [CHAR_ESCAPE, ESCAPED_DOLLAR, INTERP_EXPR, INTERP_VAR],
  };

  const BYTE_STRING: Mode = {
    scope: 'string',
    begin: /b"/,
    end: /"/,
    contains: [
      {
        scope: 'char.escape',
        match: /\\(?:x[0-9a-fA-F]{2}|[nrt\\'"0])/,
      },
    ],
  };

  const INTERP_STRING: Mode = {
    scope: 'string',
    begin: /"/,
    end: /"/,
    contains: [CHAR_ESCAPE, ESCAPED_DOLLAR, INTERP_EXPR, INTERP_VAR],
  };

  const CHAR_LITERAL: Mode = {
    scope: 'string',
    begin: /'/,
    end: /'/,
    contains: [CHAR_ESCAPE],
  };

  const NUMBERS: Mode = {
    scope: 'number',
    relevance: 0,
    variants: [
      { match: regex.concat(/\b0x[0-9a-fA-F][0-9a-fA-F_]*/, INT_SUFFIX, /\b/) },
      { match: regex.concat(/\b0b[01][01_]*/, INT_SUFFIX, /\b/) },
      { match: regex.concat(/\b0o[0-7][0-7_]*/, INT_SUFFIX, /\b/) },
      {
        match:
          /\b\d[\d_]*(?:\.\d[\d_]*(?:[eE][+-]?\d[\d_]*)?(?:f(?:32|64))?|[eE][+-]?\d[\d_]*(?:f(?:32|64))?|f(?:32|64))\b/,
      },
      { match: regex.concat(/\b\d[\d_]*/, INT_SUFFIX, /\b/) },
    ],
  };

  const ATTRIBUTE: Mode = {
    scope: 'meta',
    begin: /@[A-Za-z_][A-Za-z0-9_]*/,
  };

  const RAW_IDENTIFIER: Mode = {
    match: /r#[A-Za-z_][A-Za-z0-9_]*/,
    relevance: 0,
  };

  const DOT_VARIANT: Mode = {
    begin: [/(?<![A-Za-z0-9_)\]])\./, /[A-Z][A-Za-z0-9_]*/],
    scope: { 2: 'symbol' },
    relevance: 0,
  };

  const DOT_METHOD_CALL: Mode = {
    begin: [/\./, /[a-z_][A-Za-z0-9_]*/, regex.lookahead(/\s*\(/)],
    scope: { 2: 'title.function.invoke' },
    relevance: 0,
  };

  const DOT_FIELD: Mode = {
    match: /\.[a-z_][A-Za-z0-9_]*/,
    relevance: 0,
  };

  const CONTEXTUAL_CONCURRENCY_BLOCK: Mode = {
    scope: 'keyword',
    match: /\b(?:all|race|race_ok)\b(?=\s*\{)/,
    relevance: 0,
  };

  const FUNCTION_INVOKE: Mode = {
    scope: 'title.function.invoke',
    relevance: 0,
    begin: regex.concat(
      /\b/,
      /(?!(?:assert|break|catch|continue|dbg|defer|else|errdefer|fail|for|if|loop|match|needs|provide|requires|return|scope|test|try|while|with_timeout)\b)/,
      /[a-z_][A-Za-z0-9_]*/,
      regex.lookahead(/\s*\(/),
    ),
  };

  const RESERVED_UPPER = new RegExp(`(?!(?:Self|${BUILT_INS.join('|')})\\b)`);

  const ALL_CAPS_CONST: Mode = {
    scope: 'variable.constant',
    match: /\b[A-Z][A-Z0-9_]{1,}\b/,
    relevance: 0,
  };

  const UPPER_TYPE: Mode = {
    scope: 'title.class',
    match: regex.concat(/\b/, RESERVED_UPPER, /[A-Z][A-Za-z0-9_]*\b/),
    relevance: 0,
  };

  const OPERATORS: Mode = {
    scope: 'operator',
    match: /\.\.=|\.\.|->|=>|\?\?|&&|\|\||==|!=|<=|>=|<<=|>>=|<<|>>|[+\-*/%&|^]=/,
    relevance: 0,
  };

  const EXPR_MODES: Mode[] = [
    hljs.COMMENT('///', '$', { relevance: 0 }),
    hljs.C_LINE_COMMENT_MODE,
    ATTRIBUTE,
    RAW_STRING,
    TRIPLE_STRING,
    BYTE_STRING,
    INTERP_STRING,
    CHAR_LITERAL,
    RAW_IDENTIFIER,
    DOT_VARIANT,
    DOT_METHOD_CALL,
    DOT_FIELD,
    NUMBERS,
    CONTEXTUAL_CONCURRENCY_BLOCK,
    FUNCTION_INVOKE,
    ALL_CAPS_CONST,
    UPPER_TYPE,
    OPERATORS,
  ];

  const INTERP_BRACE: Mode = {
    begin: /\{/,
    end: /\}/,
    keywords: KEYWORDS,
    contains: ['self', ...EXPR_MODES],
  };
  INTERP_EXPR.contains = [INTERP_BRACE, ...EXPR_MODES];

  return {
    name: 'Blood',
    keywords: KEYWORDS,
    contains: [
      hljs.COMMENT('///', '$', { relevance: 0 }),
      hljs.C_LINE_COMMENT_MODE,
      ATTRIBUTE,
      RAW_STRING,
      TRIPLE_STRING,
      BYTE_STRING,
      INTERP_STRING,
      CHAR_LITERAL,
      {
        begin: [/\bnamespace\b/, /\s+/, /[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*/],
        scope: {
          1: 'keyword',
          3: 'title',
        },
      },
      {
        begin: [/\bfn\b/, /\s+/, /[A-Z][A-Za-z0-9_]*/, /\./, IDENT],
        scope: {
          1: 'keyword',
          3: 'title.class',
          5: 'title.function',
        },
      },
      {
        begin: [/\bfn\b/, /\s+/, IDENT],
        scope: {
          1: 'keyword',
          3: 'title.function',
        },
      },
      {
        begin: [
          /\b(?:struct|enum|trait|service|layer|type)\b/,
          /\s+/,
          /[A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*/,
        ],
        scope: {
          1: 'keyword',
          3: 'title.class',
        },
      },
      {
        begin: [/\bconst\b/, /\s+/, /[A-Za-z_][A-Za-z0-9_]*/],
        scope: {
          1: 'keyword',
          3: 'variable.constant',
        },
      },
      RAW_IDENTIFIER,
      DOT_VARIANT,
      DOT_METHOD_CALL,
      DOT_FIELD,
      NUMBERS,
      CONTEXTUAL_CONCURRENCY_BLOCK,
      FUNCTION_INVOKE,
      ALL_CAPS_CONST,
      UPPER_TYPE,
      OPERATORS,
    ],
  };
}
