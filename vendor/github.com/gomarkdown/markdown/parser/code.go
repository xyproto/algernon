package parser

import (
	"bytes"
	"html"
	"strings"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

func isFenceLine(data []byte, syntax *string, oldmarker string) (end int, marker string) {
	i := textutil.SkipCharN(data, 0, ' ', 3)
	if i >= len(data) || data[i] != '~' && data[i] != '`' {
		return 0, ""
	}

	c := data[i]
	start := i
	i = textutil.SkipChar(data, i, c)
	size := i - start
	if size < 3 {
		return 0, ""
	}
	marker = string(data[start:i])

	// if this is the end marker, it must match the beginning marker
	if oldmarker != "" && marker != oldmarker {
		return 0, ""
	}

	// if we just read the beginning marker, read the syntax
	if oldmarker == "" {
		// A run of as many backticks later on the line closes a code span
		// that the marker opens. A shorter run is part of the info string,
		// as in ``` a`b, which CommonMark doesn't allow but which was a
		// fence before.
		if c == '`' && closesCodeSpanOnLine(data, i, size) {
			return 0, ""
		}

		i = textutil.SkipChar(data, i, ' ')
		if i >= len(data) {
			return i, marker
		}

		syntaxStart, syntaxLen := syntaxRange(data, &i)
		if syntaxStart == 0 && syntaxLen == 0 {
			return 0, ""
		}

		// caller wants the syntax
		if syntax != nil {
			*syntax = string(data[syntaxStart : syntaxStart+syntaxLen])
		}
	}

	i = textutil.SkipChar(data, i, ' ')
	if i >= len(data) {
		return i, marker
	}
	if data[i] != '\n' {
		return 0, ""
	}
	return i + 1, marker // Take newline into account.
}

// closesCodeSpanOnLine reports whether a run of at least n backticks is in
// the line that data[i:] starts.
func closesCodeSpanOnLine(data []byte, i, n int) bool {
	run := 0
	for ; i < len(data) && data[i] != '\n'; i++ {
		if data[i] != '`' {
			run = 0
		} else if run++; run >= n {
			return true
		}
	}
	return false
}

func syntaxRange(data []byte, iout *int) (int, int) {
	n := len(data)
	syn := 0
	i := *iout
	syntaxStart := i
	if data[i] == '{' {
		i++
		syntaxStart++
		i = skipUntilAny(data, i, "}\n")
		syn = i - syntaxStart

		if i >= n || data[i] != '}' {
			return 0, 0
		}

		// strip all whitespace at the beginning and the end
		// of the {} block
		for syn > 0 && IsSpace(data[syntaxStart]) {
			syntaxStart++
			syn--
		}

		for syn > 0 && IsSpace(data[syntaxStart+syn-1]) {
			syn--
		}

		i++
	} else {
		i = skipUntilChar(data, i, '\n')
		syn = i - syntaxStart
	}

	*iout = i
	return syntaxStart, syn
}

// fencedCodeBlock returns the end index if data contains a fenced code block at the beginning,
// or 0 otherwise. It writes to out if doRender is true, otherwise it has no side effects.
// If doRender is true, a final newline is mandatory to recognize the fenced code block.
func (p *Parser) fencedCodeBlock(data []byte, doRender bool) int {
	var syntax string
	beg, marker := isFenceLine(data, &syntax, "")
	if beg == 0 || beg >= len(data) {
		return 0
	}
	if !p.blockIndex.hasFenceCloser(data, beg, marker) {
		return 0
	}

	var work bytes.Buffer
	// the columns before the opening fence, which the lines inside it lose
	fenceIndent := textutil.SkipCharN(data, 0, ' ', 3)

	for {
		// check for the end of the code block
		fenceEnd, _ := isFenceLine(data[beg:], nil, marker)
		if fenceEnd != 0 {
			beg += fenceEnd
			break
		}

		// copy the current line
		end := skipUntilChar(data, beg, '\n') + 1

		// did we reach the end of the buffer without a closing marker?
		if end >= len(data) {
			return 0
		}

		pad, line := stripColumns(data[beg:end], fenceIndent)
		work.WriteString(strings.Repeat(" ", pad))
		work.Write(line)
		beg = end
	}

	if !doRender {
		return beg
	}
	codeBlock := &ast.CodeBlock{
		Leaf:        ast.Leaf{Literal: work.Bytes()},
		IsFenced:    true,
		Info:        unescapeString([]byte(syntax)),
		FenceChar:   marker[0],
		FenceLength: len(marker),
		FenceOffset: fenceIndent,
	}

	if p.extensions&Mmark != 0 {
		if captionContent, id, consumed := parseCaption(data[beg:], []byte(captionFigure)); consumed > 0 {
			figure := &ast.CaptionFigure{HeadingID: id}
			caption := &ast.Caption{}
			p.Inline(caption, captionContent)

			p.AddBlock(figure)
			codeBlock.Attribute = figure.Attribute
			p.addChild(codeBlock)
			p.addChild(caption)
			p.Finalize(figure)
			return beg + consumed
		}
	}

	p.AddBlock(codeBlock)
	return beg
}

// startCopy returns out, or when out is nil a new buffer that holds str[:i]
// and has room for the rest of str. It starts the copy the first time an
// unescape changes str.
func startCopy(out, str []byte, i int) []byte {
	if out == nil {
		out = append(make([]byte, 0, len(str)), str[:i]...)
	}
	return out
}

func unescapeString(str []byte) []byte {
	var out []byte
	for i := 0; i < len(str); i++ {
		switch str[i] {
		case '\\':
			if isBackslashEscape(str, i) {
				out = startCopy(out, str, i)
				out = append(out, str[i+1])
				i++
				continue
			}
		case '&':
			entityEnd := findEntityEnd(str, i)
			if entityEnd > i {
				replacement := html.UnescapeString(string(str[i:entityEnd]))
				if replacement != string(str[i:entityEnd]) {
					out = startCopy(out, str, i)
					out = append(out, replacement...)
					i = entityEnd - 1
					continue
				}
			}
		}
		if out != nil {
			out = append(out, str[i])
		}
	}
	if out != nil {
		return out
	}
	return str
}

// isBackslashEscape reports whether data[i] is a backslash that escapes the
// punctuation character after it.
func isBackslashEscape(data []byte, i int) bool {
	return data[i] == '\\' && i+1 < len(data) && textutil.IsEscapable(data[i+1])
}

func findEntityEnd(str []byte, start int) int {
	i := start + 1
	if i >= len(str) {
		return 0
	}
	if str[i] == '#' {
		i++
		if i >= len(str) {
			return 0
		}
		hex := str[i] == 'x' || str[i] == 'X'
		if hex {
			i++
		}
		digitStart := i
		for i < len(str) && i-digitStart < 8 && (str[i] >= '0' && str[i] <= '9' || hex && isHexDigit(str[i])) {
			i++
		}
		if i == digitStart || !textutil.ByteAt(str, i, ';') {
			return 0
		}
		return i + 1
	}
	if !IsLetter(str[i]) {
		return 0
	}
	i++
	for i < len(str) && i-start <= 32 && IsAlnum(str[i]) {
		i++
	}
	if !textutil.ByteAt(str, i, ';') {
		return 0
	}
	return i + 1
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func codePrefix(data []byte) int {
	n := len(data)
	if n >= 1 && data[0] == '\t' {
		return 1
	}
	if n >= 4 && data[3] == ' ' && data[2] == ' ' && data[1] == ' ' && data[0] == ' ' {
		return 4
	}
	return 0
}

func (p *Parser) code(data []byte) int {
	var work bytes.Buffer

	i := 0
	for i < len(data) {
		beg := i

		i = skipUntilChar(data, i, '\n')
		i = textutil.SkipCharN(data, i, '\n', 1)

		blankline := IsEmpty(data[beg:i]) > 0
		if pre := codePrefix(data[beg:i]); pre > 0 {
			beg += pre
		} else if !blankline {
			// non-empty, non-prefixed line breaks the pre
			i = beg
			break
		}

		// verbatim copy to the working buffer
		if blankline {
			work.WriteByte('\n')
		} else {
			work.Write(data[beg:i])
		}
	}

	// trim all the \n off the end of work
	workbytes := work.Bytes()

	eol := textutil.BackChar(workbytes, len(workbytes), '\n')

	if eol != len(workbytes) {
		work.Truncate(eol)
	}

	work.WriteByte('\n')

	codeBlock := &ast.CodeBlock{Leaf: ast.Leaf{Literal: work.Bytes()}}
	p.AddBlock(codeBlock)

	return i
}
