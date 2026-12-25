package parser

import (
	"bytes"
	"html"
	"strconv"
	"strings"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// '\\' backslash escape
var EscapeChars = []byte("\\`*_{}[]()#+-.!:|&<>~^$")

func escape(p *Parser, data []byte, offset int) (int, ast.Node) {
	data = data[offset:]

	// A backslash with nothing after it escapes nothing and is literal text.
	if len(data) <= 1 {
		return 0, nil
	}

	// "\ " and "\" at the end of a line become nodes with their extension
	switch {
	case data[1] == ' ' && p.extensions&NonBlockingSpace != 0:
		return 2, &ast.NonBlockingSpace{}
	case data[1] == '\n' && p.extensions&BackslashLineBreak != 0:
		return 2, &ast.Hardbreak{}
	}

	if bytes.IndexByte(EscapeChars, data[1]) < 0 {
		return 0, nil
	}

	return 2, newTextNode(data[1:2])
}

func unescapeText(ob *bytes.Buffer, src []byte) {
	i := 0
	for i < len(src) {
		org := i
		i = skipUntilChar(src, i, '\\')

		if i > org {
			ob.Write(src[org:i])
		}

		if i+1 >= len(src) {
			break
		}

		ob.WriteByte(src[i+1])
		i += 2
	}
}

func unescapeBytes(src []byte) []byte {
	var out bytes.Buffer
	unescapeText(&out, src)
	return out.Bytes()
}

// unescapeURL is unescapeBytes that also turns an entity into the character it
// names, for a link destination or an autolink: "?a=1&amp;b=2" is "?a=1&b=2".
// An escaped '&' and a name the HTML5 table doesn't know stay as they are.
func unescapeURL(src []byte) []byte {
	return unescapeWithEntities(src, func(i int) bool { return src[i] == '\\' && i+1 < len(src) })
}

// unescapeTitle decodes the escapes and entities of a link title. As in text, a
// backslash escapes only ASCII punctuation, so C:\dir keeps its backslash.
func unescapeTitle(src []byte) []byte {
	if src == nil {
		return nil
	}
	return unescapeWithEntities(src, func(i int) bool { return isBackslashEscape(src, i) })
}

// unescapeWithEntities removes the backslash at each i for which isEscape is
// true and decodes the entities that are not escaped.
func unescapeWithEntities(src []byte, isEscape func(i int) bool) []byte {
	if bytes.IndexByte(src, '\\') < 0 && bytes.IndexByte(src, '&') < 0 {
		return src
	}
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); i++ {
		if isEscape(i) {
			i++
			out = append(out, src[i])
			continue
		}
		if src[i] == '&' {
			if s, end := decodeEntity(src, i); end > 0 {
				out = append(out, s...)
				i = end - 1
				continue
			}
		}
		out = append(out, src[i])
	}
	return out
}

// decodeEntity returns the character that the entity at src[i] names and the
// index after the entity, or 0 if there is none or HTML5 doesn't know it.
func decodeEntity(src []byte, i int) (string, int) {
	end := findEntityEnd(src, i)
	if end <= i {
		return "", 0
	}
	ent := string(src[i:end])
	// UnescapeString may decode only a prefix of an unknown name (&notit;
	// becomes "¬it;"); &semi; is the only name that decodes to a string
	// ending in ';'.
	s := html.UnescapeString(ent)
	if s == ent || strings.HasSuffix(s, ";") && s != ";" {
		return "", 0
	}
	return s, end
}

// '&' escaped when it doesn't belong to an entity
// valid entities are assumed to be anything matching &#?[A-Za-z0-9]+;
func entity(p *Parser, data []byte, offset int) (int, ast.Node) {
	data = data[offset:]

	end := textutil.SkipCharN(data, 1, '#', 1)
	end = textutil.SkipWhile(data, end, IsAlnum)

	if textutil.ByteAt(data, end, ';') {
		end++ // real entity
	} else {
		return 0, nil // lone '&'
	}

	ent := data[:end]
	if p == nil || p.Opts.Flags&CommonMark != 0 {
		if ent[1] == '#' {
			digits, max := ent[2:len(ent)-1], 7
			if len(digits) > 0 && (digits[0] == 'x' || digits[0] == 'X') {
				digits, max = digits[1:], 6
			}
			if len(digits) > max {
				return 0, nil
			}
		}
	}
	if ent[1] != '#' {
		// A named entity becomes the character it names, so the renderer
		// escapes the result rather than the ampersand of the reference
		// (&amp; round-trips as &amp; instead of &amp;amp;). A name the
		// HTML5 table does not know stays literal text.
		if s := html.UnescapeString(string(ent)); s != string(ent) {
			// HTML permits legacy names without semicolons, so UnescapeString
			// may consume a prefix of an unknown name (such as &notit;).
			// The leftover name ends in ';'; the only HTML entity expansion
			// that itself ends in an ASCII semicolon is &semi;.
			if (p == nil || p.Opts.Flags&CommonMark != 0) && strings.HasSuffix(s, ";") && s != ";" {
				return end, newTextNode(ent)
			}
			return end, newTextNode([]byte(s))
		}
		return end, newTextNode(ent)
	}
	if len(ent) < 4 {
		return end, newTextNode(ent)
	}

	digits, base := ent[2:len(ent)-1], 10
	if ent[2] == 'x' || ent[2] == 'X' { // hexadecimal
		digits, base = ent[3:len(ent)-1], 16
	}
	codepoint, err := strconv.ParseUint(string(digits), base, 64)
	if err == nil { // only if conversion was valid return here.
		// Replace invalid codepoints with U+FFFD per CommonMark spec section
		// 6.2. Check before converting to rune, which would wrap large values.
		r := '\uFFFD'
		if codepoint != 0 && (codepoint < 0xD800 || codepoint > 0xDFFF) && codepoint <= 0x10FFFF {
			r = rune(codepoint)
		}
		return end, newTextNode([]byte(string(r)))
	}

	return end, newTextNode(ent)
}
