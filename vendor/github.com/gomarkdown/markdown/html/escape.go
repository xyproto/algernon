package html

import (
	"bytes"
	"html"
	"io"
	"regexp"

	"github.com/gomarkdown/markdown/internal/textutil"
)

const (
	htmlTag               = "(?:" + openTag + "|" + closeTag + "|" + htmlComment + "|" + processingInstruction + "|" + declaration + "|" + cdata + ")"
	closeTag              = "</" + tagName + "\\s*[>]"
	openTag               = "<" + tagName + attribute + "*" + "\\s*/?>"
	attribute             = "(?:\\s+" + attributeName + attributeValueSpec + "?)"
	attributeValue        = "(?:" + unquotedValue + "|" + singleQuotedValue + "|" + doubleQuotedValue + ")"
	attributeValueSpec    = "(?:\\s*=\\s*" + attributeValue + ")"
	attributeName         = "[a-zA-Z_:][a-zA-Z0-9:._-]*"
	cdata                 = "<!\\[CDATA\\[[\\s\\S]*?\\]\\]>"
	declaration           = "<![A-Z]+\\s+[^>]*>"
	doubleQuotedValue     = `"[^\"]*"`
	htmlComment           = "<!---->|<!--(?:-?[^>-])(?:-?[^-])*-->"
	processingInstruction = "[<][?].*?[?][>]"
	singleQuotedValue     = "'[^']*'"
	tagName               = "[A-Za-z][A-Za-z0-9-]*"
	unquotedValue         = "[^\"'=<>`\\x00-\\x20]+"
)

// htmlTagRe matches one tag at the start of the text only. Out and Outs rely
// on that, and on every htmlTag alternative starting with '<', to skip it for
// text that does not start with '<'; TestStripTagsNeedsLeadingAngle checks it.
var htmlTagRe = regexp.MustCompile("(?i)^" + htmlTag)

var entityRe = regexp.MustCompile(`&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[a-zA-Z][a-zA-Z0-9]*);`)

// Escaper maps HTML special characters to their escaped forms.
var Escaper = [256][]byte{
	'&': []byte("&amp;"),
	'<': []byte("&lt;"),
	'>': []byte("&gt;"),
	'"': []byte("&quot;"),
}

func escapeAttr(s string) string {
	var buf bytes.Buffer
	EscapeHTML(&buf, []byte(s))
	return buf.String()
}

func isSafeAttrName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('a' <= c && c <= 'z') && !('A' <= c && c <= 'Z') &&
			!('0' <= c && c <= '9') && c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return true
}

// EscapeHTML writes d with HTML special characters escaped.
func EscapeHTML(w io.Writer, d []byte) {
	start := 0
	for i, char := range d {
		if escaped := Escaper[char]; escaped != nil {
			w.Write(d[start:i])
			w.Write(escaped)
			start = i + 1
		}
	}
	w.Write(d[start:])
}

// EscLink writes text with its character references decoded, then HTML-escaped.
func EscLink(w io.Writer, text []byte) {
	EscapeHTML(w, unescapeEntities(text))
}

// unescapeEntities decodes semicolon-terminated character references once.
// html.UnescapeString alone would also decode legacy names without a semicolon,
// corrupting a query string such as ?a=1&copy=2.
func unescapeEntities(text []byte) []byte {
	amp := bytes.IndexByte(text, '&')
	if amp < 0 || bytes.IndexByte(text[amp+1:], ';') < 0 {
		return text
	}
	return entityRe.ReplaceAllFunc(text, func(ent []byte) []byte {
		s := html.UnescapeString(string(ent))
		// A trailing ';' means only a legacy prefix such as &not matched.
		if len(s) > 1 && s[len(s)-1] == ';' {
			return ent
		}
		return []byte(s)
	})
}

// Escape writes text while removing Markdown escape backslashes. It doesn't
// escape HTML: use EscapeHTML for that.
func Escape(w io.Writer, text []byte) {
	w.Write(removeBackslashEscapes(text))
}

// removeBackslashEscapes returns text without the backslashes of Markdown
// escapes. A backslash before anything but ASCII punctuation, or at the end,
// is literal and stays, as in C:\dir.
func removeBackslashEscapes(text []byte) []byte {
	return removeEscapes(text, textutil.IsEscapable)
}

// removeScriptEscapes is removeBackslashEscapes for the text of a super- or
// subscript, which can only include whitespace escaped, as in P~a\ cat~. The
// parser accepts any escaped whitespace there, tabs included, so drop the
// backslash before all of it.
func removeScriptEscapes(text []byte) []byte {
	return removeEscapes(text, func(c byte) bool { return isSpace(c) || textutil.IsEscapable(c) })
}

// removeEscapes drops each backslash before a character that escapable
// reports.
func removeEscapes(text []byte, escapable func(byte) bool) []byte {
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' && i+1 < len(text) && escapable(text[i+1]) {
			i++
			c = text[i]
		}
		out = append(out, c)
	}
	return out
}
