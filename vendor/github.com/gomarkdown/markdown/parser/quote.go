package parser

import (
	"bytes"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// quotePrefix returns the blockquote prefix length.
func quotePrefix(data []byte) int {
	return prefixedBlock(data, ">")
}

// prefixedBlockContent returns the content of a block whose lines start with
// prefix, such as a quote, without the prefix, and the number of bytes the
// block takes in data. Lines inside a fenced code block may omit the prefix.
func (p *Parser) prefixedBlockContent(data []byte, prefix string) ([]byte, int) {
	hasPrefix := func(data []byte) int { return prefixedBlock(data, prefix) }
	var raw bytes.Buffer
	beg, end := 0, 0
	fenceMarker := ""
	for beg < len(data) {
		end = skipUntilChar(data, beg, '\n')
		end = textutil.SkipCharN(data, end, '\n', 1)
		pad := 0
		content := data[beg:end]
		if pre := hasPrefix(content); pre > 0 {
			line := content
			pad, content = prefixedLineContent(line, pre)
			if fenceMarker != "" && pad > 0 {
				// The code in a fence keeps its tabs, except the one that
				// gives the space after the prefix, unless the line closes
				// the fence.
				pad2, rest := pad, content
				if _, closing := isFenceLine(withPad(pad, content), nil, fenceMarker); closing == "" {
					pad2, rest = 0, line[pre:]
					if line[pre-1] != ' ' && line[pre] == '\t' {
						pad2, rest = 3-pre%4, line[pre+1:]
					}
				}
				pad, content = pad2, rest
			}
			for range pad {
				raw.WriteByte(' ')
			}
		} else if fenceMarker == "" && terminatesPrefixedBlock(data, beg, end, hasPrefix) {
			break
		}
		raw.Write(content)
		if p.extensions&FencedCode != 0 && pad <= 3 {
			if _, marker := isFenceLine(withPad(pad, content), nil, fenceMarker); marker != "" {
				if fenceMarker != "" {
					fenceMarker = ""
				} else if p.blockIndex.hasPrefixedFenceCloser(data, end, marker, prefix) {
					// an unclosed fence is not code, so it doesn't keep lines
					// without the prefix in the block
					fenceMarker = marker
				}
			}
		}
		beg = end
	}
	return raw.Bytes(), end
}

// prefixedLineContent returns the content of line after a prefix of pre
// bytes, as spaces to put before the rest of the line. A tab counts columns
// from the start of the line, so the content's leading tabs become spaces
// unless the content starts at a tab stop. Without a space after the prefix,
// a tab after it gives one column for that space.
func prefixedLineContent(line []byte, pre int) (pad int, rest []byte) {
	i := pre
	for i < len(line) && line[i] == ' ' {
		i++
	}
	if i >= len(line) || line[i] != '\t' {
		return 0, line[pre:]
	}
	start := pre
	if line[pre-1] != ' ' {
		start++
		if start%4 == 0 {
			// The tab after the prefix ends at the next tab stop and only
			// supplies the optional space; what follows starts on a tab stop.
			return 0, line[pre+1:]
		}
	} else if start%4 == 0 {
		return 0, line[pre:]
	}
	col := pre
	for i = pre; i < len(line); i++ {
		if line[i] == ' ' {
			col++
		} else if line[i] == '\t' {
			col += 4 - col%4
		} else {
			break
		}
	}
	return col - start, line[i:]
}

// withPad returns rest after pad spaces.
func withPad(pad int, rest []byte) []byte {
	if pad == 0 {
		return rest
	}
	return append(bytes.Repeat([]byte{' '}, pad), rest...)
}

// parse a blockquote fragment
func (p *Parser) quote(data []byte) int {
	raw, end := p.prefixedBlockContent(data, ">")

	if p.extensions&Mmark != 0 {
		if captionContent, id, consumed := parseCaption(data[end:], []byte(captionQuote)); consumed > 0 {
			figure := &ast.CaptionFigure{HeadingID: id}
			caption := &ast.Caption{}
			p.Inline(caption, captionContent)

			p.AddBlock(figure)
			block := &ast.BlockQuote{Container: ast.Container{Attribute: figure.Attribute}}
			p.addChild(block)
			p.Block(raw)
			p.Finalize(block)

			p.addChild(caption)
			p.Finalize(figure)
			return end + consumed
		}
	}

	block := p.AddBlock(&ast.BlockQuote{})
	p.Block(raw)
	p.Finalize(block)

	return end
}
