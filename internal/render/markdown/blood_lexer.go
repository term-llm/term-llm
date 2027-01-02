package markdown

import (
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

func init() {
	lexers.Register(bloodLexer)
}

var bloodLexer = chroma.MustNewLexer(
	&chroma.Config{
		Name:      "Blood",
		Aliases:   []string{"blood"},
		Filenames: []string{"*.blood"},
		MimeTypes: []string{"text/x-blood"},
	},
	bloodLexerRules,
)

func bloodLexerRules() chroma.Rules {
	return chroma.Rules{
		"root": {
			{Pattern: `\s+`, Type: chroma.TextWhitespace},

			// Comments (Blood supports // and /// doc comments only).
			{Pattern: `///[^\n]*`, Type: chroma.CommentSpecial},
			{Pattern: `//[^\n]*`, Type: chroma.CommentSingle},

			// Attributes / decorators (@derive, @sealed, @overflow, @ptr, etc.).
			{Pattern: `@[A-Za-z_][A-Za-z0-9_]*`, Type: chroma.NameDecorator},

			// Raw strings: r"...", r#"..."#, r##"..."## (before r#ident raw identifiers).
			{Pattern: `(?s)r(#+)"[\s\S]*?"\1`, Type: chroma.LiteralString},
			{Pattern: `r#+"[^\n]*`, Type: chroma.LiteralString},
			{Pattern: `(?s)r"[^"]*"`, Type: chroma.LiteralString},
			{Pattern: `r"[^\n]*`, Type: chroma.LiteralString},

			// Triple-quoted block strings, byte strings, and interpolated strings.
			{Pattern: `"""`, Type: chroma.LiteralStringDouble, Mutator: chroma.Push("triple_string")},
			{Pattern: `b"`, Type: chroma.LiteralStringDouble, Mutator: chroma.Push("byte_string")},
			{Pattern: `"`, Type: chroma.LiteralStringDouble, Mutator: chroma.Push("string")},

			// Character literals.
			{Pattern: `'(?:\\(?:x[0-9a-fA-F]{2}|u\{[0-9a-fA-F_]+\}|[nrt\\'"0])|[^'\\\n])'`, Type: chroma.LiteralStringChar},

			// Declarations.
			{
				Pattern: `(namespace)(\s+)([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)`,
				Type:    chroma.ByGroups(chroma.KeywordNamespace, chroma.TextWhitespace, chroma.NameNamespace),
			},
			{
				Pattern: `(fn)(\s+)([A-Z][A-Za-z0-9_]*)(\.)((?:r#)?[A-Za-z_][A-Za-z0-9_]*)`,
				Type:    chroma.ByGroups(chroma.KeywordDeclaration, chroma.TextWhitespace, chroma.NameClass, chroma.Punctuation, chroma.NameFunction),
			},
			{
				Pattern: `(fn)(\s+)((?:r#)?[A-Za-z_][A-Za-z0-9_]*)`,
				Type:    chroma.ByGroups(chroma.KeywordDeclaration, chroma.TextWhitespace, chroma.NameFunction),
			},
			{
				Pattern: `(struct|enum|trait|service|layer|type)(\s+)([A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*)`,
				Type:    chroma.ByGroups(chroma.KeywordDeclaration, chroma.TextWhitespace, chroma.NameClass),
			},
			{
				Pattern: `(const)(\s+)([A-Za-z_][A-Za-z0-9_]*)`,
				Type:    chroma.ByGroups(chroma.KeywordDeclaration, chroma.TextWhitespace, chroma.NameConstant),
			},

			// Raw identifiers (r#if, r#type, etc.).
			{Pattern: `r#[A-Za-z_][A-Za-z0-9_]*`, Type: chroma.Name},

			// Leading-dot enum variants (.Some, .None, .Blood), methods, and fields (before keywords so .default/.all/.test stay non-keywords).
			{
				Pattern: `(?<![A-Za-z0-9_)\]])(\.)([A-Z][A-Za-z0-9_]*)`,
				Type:    chroma.ByGroups(chroma.Punctuation, chroma.NameConstant),
			},
			{
				Pattern: `(\.)([a-z_][A-Za-z0-9_]*)(?=\s*\()`,
				Type:    chroma.ByGroups(chroma.Punctuation, chroma.NameFunction),
			},
			{
				Pattern: `(\.)([a-z_][A-Za-z0-9_]*)`,
				Type:    chroma.ByGroups(chroma.Punctuation, chroma.Name),
			},

			// Numeric literals (hex, binary, octal, float, integer with optional type suffix).
			{Pattern: `\b0x[0-9a-fA-F][0-9a-fA-F_]*(?:[ui](?:8|16|32|64))?\b`, Type: chroma.LiteralNumberHex},
			{Pattern: `\b0b[01][01_]*(?:[ui](?:8|16|32|64))?\b`, Type: chroma.LiteralNumberBin},
			{Pattern: `\b0o[0-7][0-7_]*(?:[ui](?:8|16|32|64))?\b`, Type: chroma.LiteralNumberOct},
			{Pattern: `\b\d[\d_]*(?:\.\d[\d_]*(?:[eE][+-]?\d[\d_]*)?(?:f(?:32|64))?|[eE][+-]?\d[\d_]*(?:f(?:32|64))?|f(?:32|64))\b`, Type: chroma.LiteralNumberFloat},
			{Pattern: `\b\d[\d_]*(?:[ui](?:8|16|32|64))?\b`, Type: chroma.LiteralNumberInteger},

			// Contextual concurrency block keywords (only when followed by a block).
			{Pattern: `\b(?:all|race|race_ok)\b(?=\s*\{)`, Type: chroma.Keyword},

			// Declaration, visibility, ownership, and modifier keywords.
			{
				Pattern: chroma.Words(`\b`, `\b`,
					"const", "default", "enum", "extern", "fn", "impl", "layer",
					"let", "linear", "move", "mut", "namespace", "priv", "pub",
					"service", "shareable", "struct", "trait", "type", "view",
				),
				Type: chroma.KeywordDeclaration,
			},

			// Control-flow, effect, contract, test, and concurrency keywords.
			{
				Pattern: chroma.Words(`\b`, `\b`,
					"assert", "break", "catch", "continue", "defer", "else",
					"ensures", "errdefer", "fail", "fails", "for", "fork", "from",
					"if", "in", "is", "loop", "match", "needs", "provide",
					"requires", "return", "scope", "test", "try", "where",
					"while", "with_timeout",
				),
				Type: chroma.Keyword,
			},

			// Boolean literals and self references.
			{Pattern: chroma.Words(`\b`, `\b`, "true", "false"), Type: chroma.KeywordConstant},
			{Pattern: `\bself\b`, Type: chroma.NameBuiltinPseudo},
			{Pattern: `\bSelf\b`, Type: chroma.KeywordType},

			// Primitive types.
			{
				Pattern: chroma.Words(`\b`, `\b`,
					"bool", "buf", "f32", "f64",
					"i8", "i16", "i32", "i64",
					"simd", "str",
					"u8", "u16", "u32", "u64",
				),
				Type: chroma.KeywordType,
			},

			// Prelude / standard built-in types, traits, and helpers.
			{
				Pattern: chroma.Words(`\b`, `\b`,
					"Atomic", "Box", "Bytes", "CSize", "Channel", "Clone", "Copy",
					"Discard", "Eq", "Hash", "Map", "MutPtr", "Mutex", "NotFound",
					"Option", "Ord", "Ordering", "Portable", "Ptr", "Result", "Set",
					"Shareable", "Shared", "Show", "Storable", "Task", "Vec", "dbg",
				),
				Type: chroma.NameBuiltin,
			},

			// Function calls.
			{Pattern: `([a-z_][A-Za-z0-9_]*)(?=\s*\()`, Type: chroma.NameFunction},

			// Constants (ALL_CAPS) and UpperCamel type names.
			{Pattern: `\b[A-Z][A-Z0-9_]{1,}\b`, Type: chroma.NameConstant},
			{Pattern: `\b[A-Z][A-Za-z0-9_]*\b`, Type: chroma.NameClass},

			// Plain identifiers.
			{Pattern: `[a-z_][A-Za-z0-9_]*`, Type: chroma.Name},

			// Operators and punctuation.
			{Pattern: `\.\.=|\.\.|->|=>|\?\?|&&|\|\||==|!=|<=|>=|<<=|>>=|<<|>>|[+\-*/%&|^]=`, Type: chroma.Operator},
			{Pattern: `[+\-*/%!~&|^<>=?]`, Type: chroma.Operator},
			{Pattern: `[(){}\[\],;:.]`, Type: chroma.Punctuation},
		},

		"string": {
			{Pattern: `"`, Type: chroma.LiteralStringDouble, Mutator: chroma.Pop(1)},
			{Pattern: `\\(?:x[0-9a-fA-F]{2}|u\{[0-9a-fA-F_]+\}|[nrt\\'"0])`, Type: chroma.LiteralStringEscape},
			{Pattern: `\$\$`, Type: chroma.LiteralStringEscape},
			{Pattern: `\$\{`, Type: chroma.LiteralStringInterpol, Mutator: chroma.Push("interp")},
			{Pattern: `\$[A-Za-z][A-Za-z0-9_]*|\$_[A-Za-z0-9_]+`, Type: chroma.LiteralStringInterpol},
			{Pattern: `[^"\\$\n]+`, Type: chroma.LiteralStringDouble},
			{Pattern: `[\$\\]`, Type: chroma.LiteralStringDouble},
			{Pattern: `\n`, Type: chroma.LiteralStringDouble, Mutator: chroma.Pop(1)},
		},

		"triple_string": {
			{Pattern: `"""`, Type: chroma.LiteralStringDouble, Mutator: chroma.Pop(1)},
			{Pattern: `\\(?:x[0-9a-fA-F]{2}|u\{[0-9a-fA-F_]+\}|[nrt\\'"0])`, Type: chroma.LiteralStringEscape},
			{Pattern: `\$\$`, Type: chroma.LiteralStringEscape},
			{Pattern: `\$\{`, Type: chroma.LiteralStringInterpol, Mutator: chroma.Push("interp")},
			{Pattern: `\$[A-Za-z][A-Za-z0-9_]*|\$_[A-Za-z0-9_]+`, Type: chroma.LiteralStringInterpol},
			{Pattern: `[^"\\$]+`, Type: chroma.LiteralStringDouble},
			{Pattern: `["\\$]`, Type: chroma.LiteralStringDouble},
		},

		"byte_string": {
			{Pattern: `"`, Type: chroma.LiteralStringDouble, Mutator: chroma.Pop(1)},
			{Pattern: `\\(?:x[0-9a-fA-F]{2}|[nrt\\'"0])`, Type: chroma.LiteralStringEscape},
			{Pattern: `[^"\\\n]+`, Type: chroma.LiteralStringDouble},
			{Pattern: `\\`, Type: chroma.LiteralStringDouble},
			{Pattern: `\n`, Type: chroma.LiteralStringDouble, Mutator: chroma.Pop(1)},
		},

		"interp": {
			{Pattern: `\}`, Type: chroma.LiteralStringInterpol, Mutator: chroma.Pop(1)},
			{Pattern: `\{`, Type: chroma.Punctuation, Mutator: chroma.Push("interp_brace")},
			chroma.Include("root"),
		},

		"interp_brace": {
			{Pattern: `\}`, Type: chroma.Punctuation, Mutator: chroma.Pop(1)},
			{Pattern: `\{`, Type: chroma.Punctuation, Mutator: chroma.Push("interp_brace")},
			chroma.Include("root"),
		},
	}
}
