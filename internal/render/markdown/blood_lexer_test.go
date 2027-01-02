package markdown

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBloodLexerRegistration(t *testing.T) {
	for _, lookup := range []string{"blood", "Blood"} {
		if l := lexers.Get(lookup); l == nil {
			t.Fatalf("lexers.Get(%q) = nil, want Blood lexer", lookup)
		} else if got := l.Config().Name; got != "Blood" {
			t.Fatalf("lexers.Get(%q).Config().Name = %q, want Blood", lookup, got)
		}
	}
	for _, filename := range []string{"main.blood", "src/app.blood", "package.blood", "workspace.blood"} {
		if l := lexers.Match(filename); l == nil {
			t.Fatalf("lexers.Match(%q) = nil, want Blood lexer", filename)
		} else if got := l.Config().Name; got != "Blood" {
			t.Fatalf("lexers.Match(%q).Config().Name = %q, want Blood", filename, got)
		}
	}
}

func TestBloodLexerTokenisation(t *testing.T) {
	const sample = `namespace shop.cart

/// A line item.
@derive(Copy, Eq)
pub struct Line {
    sku: str
    qty: u64 = 16_777_216
}

const MAX_LINES: u64 = 0x10u64

pub fn Line.total(l: Line) -> u64 needs { std.sys.Clock } fails { NotFound } {
    // compute total
    let msg = "hi $name (${l.qty + 1}) $$raw\n"
    let raw = r#"no $interp here"#
    let bytes = b"AB\x00"
    let ch: u8 = '\n'
    let kw = r#if
    if l.qty is .Some(v) {
        for i in 0..v {
            if i == 0 { continue }
        }
    }
    l.qty * 3
}
`
	lexer := chroma.Coalesce(lexers.Get("blood"))
	iter, err := lexer.Tokenise(nil, sample)
	must.NoErr(t, err)

	var tokens []chroma.Token
	var rebuilt strings.Builder
	for tok := iter(); tok != chroma.EOF; tok = iter() {
		if tok.Type == chroma.Error {
			t.Errorf("unexpected Error token %q", tok.Value)
		}
		tokens = append(tokens, tok)
		rebuilt.WriteString(tok.Value)
	}
	if rebuilt.String() != sample {
		t.Fatalf("token stream did not reconstruct input")
	}

	hasToken := func(typ chroma.TokenType, value string) bool {
		for _, tok := range tokens {
			if tok.Type == typ && tok.Value == value {
				return true
			}
		}
		return false
	}

	want := []struct {
		typ   chroma.TokenType
		value string
	}{
		{chroma.KeywordNamespace, "namespace"},
		{chroma.NameNamespace, "shop.cart"},
		{chroma.CommentSpecial, "/// A line item."},
		{chroma.NameDecorator, "@derive"},
		{chroma.KeywordDeclaration, "pub"},
		{chroma.KeywordDeclaration, "struct"},
		{chroma.NameClass, "Line"},
		{chroma.KeywordType, "str"},
		{chroma.KeywordType, "u64"},
		{chroma.LiteralNumberInteger, "16_777_216"},
		{chroma.NameConstant, "MAX_LINES"},
		{chroma.LiteralNumberHex, "0x10u64"},
		{chroma.NameFunction, "total"},
		{chroma.Keyword, "needs"},
		{chroma.Keyword, "fails"},
		{chroma.NameBuiltin, "NotFound"},
		{chroma.CommentSingle, "// compute total"},
		{chroma.LiteralStringInterpol, "$name"},
		{chroma.LiteralStringInterpol, "${"},
		{chroma.LiteralStringEscape, "$$"},
		{chroma.LiteralStringEscape, `\n`},
		{chroma.LiteralString, `r#"no $interp here"#`},
		{chroma.LiteralStringEscape, `\x00`},
		{chroma.LiteralStringChar, `'\n'`},
		{chroma.Name, "r#if"},
		{chroma.Keyword, "is"},
		{chroma.NameConstant, "Some"},
		{chroma.Operator, ".."},
	}
	for _, tc := range want {
		if !hasToken(tc.typ, tc.value) {
			t.Errorf("missing token (%v, %q)", tc.typ, tc.value)
		}
	}
}

func TestBloodLexerEdgeCases(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  chroma.TokenType
		value string
	}{
		{"range does not eat float", "for i in 0..n {}", chroma.LiteralNumberInteger, "0"},
		{"inclusive range", "for i in 1..=n {}", chroma.Operator, "..="},
		{"float literal", "let pi: f64 = 3.14_15e0f64", chroma.LiteralNumberFloat, "3.14_15e0f64"},
		{"dot member named default", "x.default", chroma.Name, "default"},
		{"dot member named test", "std.test.TempDir", chroma.Name, "test"},
		{"null coalesce", "a ?? b", chroma.Operator, "??"},
		{"contextual all block", "all { a(), b() }", chroma.Keyword, "all"},
		{"non-block all ident", "let all = 1", chroma.Name, "all"},
		{"triple quoted string", "\"\"\"\nhi $name\n\"\"\"", chroma.LiteralStringInterpol, "$name"},
		{"nested braces in interp", `"x=${f({ a => a + 1 })}"`, chroma.Operator, "=>"},
	}

	lexer := chroma.Coalesce(lexers.Get("blood"))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iter, err := lexer.Tokenise(nil, tc.input)
			must.NoErr(t, err)
			found := false
			for tok := iter(); tok != chroma.EOF; tok = iter() {
				if tok.Type == chroma.Error {
					t.Errorf("unexpected Error token %q in %q", tok.Value, tc.input)
				}
				if tok.Type == tc.want && tok.Value == tc.value {
					found = true
				}
			}
			if !found {
				t.Errorf("input %q: missing token (%v, %q)", tc.input, tc.want, tc.value)
			}
		})
	}
}

func TestRenderBloodCodeBlockANSIAndContrast(t *testing.T) {
	md := "```blood\nnamespace app\n/// doc\npub fn main() -> u8 {\n    let x: u64 = 42\n    0\n}\n```\n"
	out, err := RenderString(md, Config{Width: 80})
	must.NoErr(t, err)

	plain := xansi.Strip(out)
	for _, want := range []string{"namespace app", "pub fn main() -> u8 {", "let x: u64 = 42"} {
		if !strings.Contains(plain, want) {
			t.Errorf("rendered output missing %q:\n%s", want, plain)
		}
	}

	fgRe := regexp.MustCompile(`\x1b\[(?:[0-9;]*;)?38;2;(\d+);(\d+);(\d+)(?:;[0-9;]*)?m`)
	matches := fgRe.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		t.Fatalf("expected ANSI syntax colors in Blood code block, got:\n%q", out)
	}
	for _, m := range matches {
		red, _ := strconv.Atoi(m[1])
		green, _ := strconv.Atoi(m[2])
		blue, _ := strconv.Atoi(m[3])
		colour := chroma.NewColour(uint8(red), uint8(green), uint8(blue))
		if contrast := codeColourContrast(colour); contrast < 4.5 {
			t.Errorf("%s contrast %.2f < 4.5", colour, contrast)
		}
	}
}
