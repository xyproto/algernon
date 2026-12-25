package parser

import (
	"bytes"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// attribute parses a (potential) block attribute and adds it to p.
func (p *Parser) attribute(data []byte) []byte {
	attr, n := parseAttributeList(data, true)
	if n == 0 {
		return data
	}
	p.attr = attr
	return data[n:]
}

// parseAttributeList parses {#id .class key="value"} or {: key="value"}.
// If requireEOL is true, '}' must be the last character on the line
// (block IAL). Returns the attribute and bytes consumed, or (nil, 0).
func parseAttributeList(data []byte, requireEOL bool) (*ast.Attribute, int) {
	if len(data) < 3 || data[0] != '{' {
		return nil, 0
	}
	if requireEOL {
		end := skipUntilChar(data, 1, '\n')
		if data[end-1] != '}' {
			return nil, 0
		}
	}

	i := textutil.SkipCharN(data, 1, ':', 1)
	i = textutil.SkipWhile(data, i, func(b byte) bool { return byteIn(b, " \t\f\v") })

	b := &ast.Attribute{Attrs: make(map[string][]byte)}
	esc := false
	quote := false
	trail := i - 1
	for ; i < len(data); i++ {
		switch data[i] {
		case '\n', '\r':
			return nil, 0
		case ' ', '\t', '\f', '\v':
			esc = false
			if quote {
				continue
			}
			if !addAttrChunk(b, data[trail+1:i], true) {
				return nil, 0
			}
			trail = i
		case '"':
			if esc {
				esc = false
				continue
			}
			quote = !quote
		case '\\':
			esc = !esc
		case '{':
			// not part of any attribute list, and stopping here keeps a line
			// with many unclosed lists from being scanned again for each one
			if esc {
				esc = false
				continue
			}
			if !quote {
				return nil, 0
			}
		case '}':
			if esc {
				esc = false
				continue
			}
			if quote {
				continue
			}
			if !addAttrChunk(b, data[trail+1:i], false) {
				return nil, 0
			}
			i++
			return b, i
		default:
			esc = false
		}
	}
	return nil, 0
}

// addAttrChunk adds chunk, a .class, #id or key=value, to b, and reports
// whether chunk is valid. An empty chunk is valid only if emptyOK is set.
func addAttrChunk(b *ast.Attribute, chunk []byte, emptyOK bool) bool {
	switch {
	case len(chunk) == 0:
		return emptyOK
	case chunk[0] == '.':
		b.Classes = append(b.Classes, chunk[1:])
	case chunk[0] == '#':
		b.ID = chunk[1:]
	default:
		k, v := keyValue(chunk)
		if k == nil || v == nil {
			return false
		}
		b.Attrs[string(k)] = v
	}
	return true
}

func mergeAttribute(dst, src *ast.Attribute) *ast.Attribute {
	if src == nil {
		return dst
	}
	if dst == nil {
		return src
	}
	if len(src.ID) > 0 {
		dst.ID = src.ID
	}
	dst.Classes = append(dst.Classes, src.Classes...)
	for k, v := range src.Attrs {
		textutil.MapSet(&dst.Attrs, k, v)
	}
	return dst
}

func applyAttribute(n ast.Node, attr *ast.Attribute) {
	if field := ast.AttributeField(n); field != nil && attr != nil {
		*field = mergeAttribute(*field, attr)
	}
}

// applyAfterBlockAttribute parses a kramdown-style IAL on the line after
// a block (`{: key="value"}`) and merges it onto the preceding block.
// `{#id}` without a colon is left for prefix attributes so existing
// Attributes documents keep applying those to the next block.
func (p *Parser) applyAfterBlockAttribute(data []byte) int {
	prev := p.lastBlock()
	if prev == nil {
		return 0
	}
	attr, consumed := parseAfterBlockAttribute(data)
	if consumed == 0 {
		return 0
	}
	applyAttribute(prev, attr)
	return consumed
}

func parseAfterBlockAttribute(data []byte) (*ast.Attribute, int) {
	i := 0
	if len(data) > 0 && data[0] == '\n' {
		i++
	}
	i = textutil.SkipCharN(data, i, ' ', 3)
	if !pairAt(data, i, '{', ':') {
		return nil, 0
	}
	attr, n := parseAttributeList(data[i:], true)
	if n == 0 {
		return nil, 0
	}
	consumed := i + n
	return attr, textutil.SkipCharN(data, consumed, '\n', 1)
}

func isAfterBlockIAL(data []byte) bool {
	_, consumed := parseAfterBlockAttribute(data)
	return consumed > 0
}

func (p *Parser) lastBlock() ast.Node {
	n := p.tip
	if n == nil {
		return nil
	}
	if _, ok := n.(*ast.Document); ok {
		return ast.GetLastChild(n)
	}
	return n
}

// key="value" quotes are mandatory. The value is returned without the
// backslashes that escape a character parseAttributeList looks at.
func keyValue(data []byte) ([]byte, []byte) {
	separator := bytes.IndexByte(data, '=')
	if separator <= 0 {
		return nil, nil
	}
	key, value := data[:separator], data[separator+1:]

	if len(value) < 3 || !enclosedBy(value, '"', '"') {
		return key, nil
	}
	return key, unescapeAttrValue(value[1 : len(value)-1])
}

// unescapeAttrValue removes the backslash before a quote, a backslash or a
// brace. Any other backslash is part of the value.
func unescapeAttrValue(value []byte) []byte {
	if bytes.IndexByte(value, '\\') < 0 {
		return value
	}
	out := make([]byte, 0, len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && byteIn(value[i+1], `"\{}`) {
			i++
		}
		out = append(out, value[i])
	}
	return out
}
