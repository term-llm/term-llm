package csp

import (
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"testing"
)

// hashOf is an independent reference: sha256 of the browser-visible text.
func hashOf(visible string) string {
	sum := sha256.Sum256([]byte(visible))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// Unicode case mapping changes byte lengths for these, which used to shift
// every offset after the title.
const lengthChangingTitle = "<title>İstanbul Kelvin Ωhm \xff\xfe</title>"

func TestInlineScriptHashesMatchBrowserText(t *testing.T) {
	page := []byte("<!doctype html><html><head>" + lengthChangingTitle +
		"<script>window.A=\"İKΩ\";</script>" +
		"<SCRIPT >window.B=\"a\xffb\";</SCRIPT >" +
		"<script>window.C=\"\xe2\x82x\xed\xa0\x80\";</script>" +
		"<script>x\r\ny\rz\x00</script>" +
		"<script data-src=\"no\">window.D=1</script>" +
		"<script type=\"module\"\nsrc=\"dist/app.js\"></script>" +
		"<script\tsrc=x></script>" +
		"<scripts>not a script</scripts>" +
		"</head></html>")
	want := []string{
		hashOf("window.A=\"İKΩ\";"),
		hashOf("window.B=\"a�b\";"),
		hashOf("window.C=\"�x���\";"),
		hashOf("x\ny\nz�"),
		hashOf("window.D=1"),
	}
	if got := InlineScriptHashes(page); !slices.Equal(got, want) {
		t.Fatalf("hashes =\n%v\nwant\n%v", got, want)
	}
}

func TestHasAttribute(t *testing.T) {
	for attrs, want := range map[string]bool{
		` src="a"`:               true,
		"\nsrc=a":                true,
		` type=module src`:       true,
		` data-src="a"`:          false,
		` title="x src=y"`:       false,
		` type='a src=b' async`:  false,
		` srcdoc="x"`:            false,
		` integrity="x"/ src=y`:  true,
		` nonce=abc  SRC=upper`:  false, // callers pass ASCII-lowered tags
		` nonce=abc  src = "x" `: true,
	} {
		if got := hasAttribute([]byte(attrs), "src"); got != want {
			t.Errorf("hasAttribute(%q) = %v, want %v", attrs, got, want)
		}
	}
}
