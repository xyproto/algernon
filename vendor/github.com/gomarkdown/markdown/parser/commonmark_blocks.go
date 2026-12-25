package parser

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// CommonMark uses the same block/inline passes and AST as the historical
// grammar, with stricter rules for container continuation and interruption.
func (p *Parser) commonMarkBlocks(data []byte) (loose bool) {
	if p.nesting >= p.maxNesting {
		return
	}
	p.nesting++
	defer func() { p.nesting-- }()
	previousStops := p.linkStops
	p.linkStops = byteIndex{data: data, chars: "\"')(", honorEscapes: true}
	defer func() { p.linkStops = previousStops }()
	parent := p.tip
	blank := false
	for len(data) > 0 {
		if n := IsEmpty(data); n > 0 {
			blank = true
			data = data[n:]
			continue
		}
		if blank && len(parent.GetChildren()) > 0 {
			loose = true
		}
		blank = false
		p.tip = parent
		n := firstConsumed(
			func() int { return p.commonMarkHook(data) },
			func() int { return p.commonMarkBlock(data) },
		)
		if n <= 0 {
			panic("CommonMark block parser made no progress")
		}
		data = data[n:]
	}
	p.tip = parent
	return
}

func commonMarkLine(data []byte) (line []byte, end int) {
	end = bytes.IndexByte(data, '\n')
	if end < 0 {
		return data, len(data)
	}
	return data[:end], end + 1
}

func commonMarkBlank(line []byte) bool { return len(bytes.Trim(line, " \t")) == 0 }

// Removing indentation may consume only part of a tab's four-column stop.
// Preserve its remaining columns as spaces, and leave later tabs untouched.
func commonMarkIndent(data []byte) int {
	_, column := commonMarkSkipIndent(data, 0, 0)
	return column
}

// commonMarkSkipIndent skips the spaces and tabs at data[i:], where data[i]
// is at column, and returns the index and the column after them.
func commonMarkSkipIndent(data []byte, i, column int) (int, int) {
	for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
		column = commonMarkNextColumn(column, data[i])
		i++
	}
	return i, column
}

// commonMarkNextColumn returns the column after a space or a tab at column.
// A tab advances to the next multiple of four.
func commonMarkNextColumn(column int, c byte) int {
	if c == '\t' {
		return column + 4 - column%4
	}
	return column + 1
}

func commonMarkDedent(data []byte, width int) []byte {
	return commonMarkDedentFrom(data, 0, width)
}

func commonMarkDedentFrom(data []byte, startColumn, width int) []byte {
	column, i := startColumn, 0
	for i < len(data) && column < startColumn+width && (data[i] == ' ' || data[i] == '\t') {
		column = commonMarkNextColumn(column, data[i])
		i++
	}
	if extra := column - startColumn - width; extra > 0 {
		// spaces before data[i] can stay as they are, which saves copying the
		// rest of the line; only part of a tab has to become spaces
		if extra <= i && bytes.Count(data[i-extra:i], []byte{' '}) == extra {
			return data[i-extra:]
		}
		return append(bytes.Repeat([]byte{' '}, extra), data[i:]...)
	}
	return data[i:]
}

// commonMarkExpandTabs turns into spaces the tabs that the parse of a
// container's content will measure: the indentation and the space after the
// block quote and list item markers that open nested containers at the start
// of line, and up to four columns of indentation after them. line is content
// that starts at column, but is parsed as if it started at column 0, where
// such a tab would have a different width: in "- -\t\tfoo" the first tab is
// at column 3 and one column wide. Other tabs, as in paragraph text or code,
// are left as they are. When paragraph is true, line may continue a
// paragraph, and a list item that can't interrupt one is text. items are the
// containers that earlier lines left open, as in commonMarkContinuation: a
// line indented to the content of an open list item is indented from there.
// If literal >= 0, line is in fenced code or an HTML block in the innermost of
// items: only the indentation that it loses, up to the content of items and
// then literal more columns, is measured.
func commonMarkExpandTabs(line []byte, column int, paragraph bool, items []int, literal int) []byte {
	if bytes.IndexByte(line, '\t') < 0 {
		return line
	}
	out := make([]byte, 0, len(line)+8)
	i := 0
	// expand the spaces and tabs at line[i:] until column reaches limit; a tab
	// that crosses it becomes spaces as a whole
	expand := func(limit int) {
		for i < len(line) && column < limit && (line[i] == ' ' || line[i] == '\t') {
			next := commonMarkNextColumn(column, line[i])
			for ; column < next; column++ {
				out = append(out, ' ')
			}
			i++
		}
	}
	nonThematic := commonMarkNonThematic(line)
	start := column
	for depth := 0; depth < maxNesting; depth++ {
		// the open items before the next block quote that the indentation
		// reaches
		_, end := commonMarkSkipIndent(line, i, column)
		reached := 0
		for len(items) > 0 && items[0] != quoteMark && items[0] <= end-start {
			reached = items[0]
			items = items[1:]
		}
		if len(items) > 0 && items[0] != quoteMark {
			// the line closes the items it doesn't reach, and the fenced code
			// or HTML block in them
			items, literal, paragraph = nil, -1, false
		}
		if literal >= 0 && len(items) == 0 {
			expand(start + reached + literal)
			break
		}
		expand(start + reached + 4)
		if column-start-reached >= 4 || i == len(line) {
			break // indented code or a blank line
		}
		rest := line[i:]
		if literal >= 0 && rest[0] != '>' {
			literal, paragraph = -1, false // the line closes the block quote
		}
		if rest[0] == '>' {
			out = append(out, '>')
			i++
			column++
			start = column
			if i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				start++
			}
			expand(column + 1)
			if len(items) > 0 {
				items = items[1:]
			}
			continue
		}
		if (nonThematic == 0 || len(rest) < nonThematic) && commonMarkThematic(rest) {
			break
		}
		// a list item marker, as in commonMarkListPrefix
		n := 0
		if c := rest[0]; c == '-' || c == '+' || c == '*' {
			n = 1
		} else if d := textutil.SkipDigits(rest, 0); d > 0 && d <= 9 && d < len(rest) && (rest[d] == '.' || rest[d] == ')') {
			n = d + 1
		}
		if n == 0 || n < len(rest) && rest[n] != ' ' && rest[n] != '\t' {
			break
		}
		after, end := commonMarkSkipIndent(line, i+n, column+n)
		if paragraph {
			number, _ := strconv.Atoi(string(rest[:n-1]))
			if n > 1 && number != 1 || after == len(line) {
				break
			}
		}
		out = append(out, rest[:n]...)
		i += n
		column += n
		items = nil
		markerEnd := column
		if end-markerEnd > 4 {
			// one column of padding, then indented code
			expand(markerEnd + 5)
			break
		}
		expand(markerEnd + 4)
		start = column
	}
	if bytes.IndexByte(line[:i], '\t') < 0 {
		return line
	}
	return append(out, line[i:]...)
}

// commonMarkNonThematic returns the length of the suffix of line that starts
// at its last byte that is neither a space nor the marker of a thematic break
// at the end, or 0. Removing container prefixes only changes the start of the
// line, so while what's left is at least this long, it isn't a thematic break.
// This way a line of many nested list markers isn't scanned again for each.
func commonMarkNonThematic(line []byte) int {
	var marker byte
	for i := len(line) - 1; i >= 0; i-- {
		c := line[i]
		if c == ' ' || c == '\t' {
			continue
		}
		if marker == 0 && (c == '-' || c == '*' || c == '_') {
			marker = c
		}
		if c != marker {
			return len(line) - i
		}
	}
	return 0
}

func commonMarkHeading(data []byte) (level int, content []byte) {
	line, _ := commonMarkLine(data)
	if commonMarkIndent(line) > 3 {
		return
	}
	line = bytes.TrimLeft(line, " \t")
	level = textutil.SkipChar(line, 0, '#')
	if level == 0 || level > 6 || level < len(line) && line[level] != ' ' && line[level] != '\t' {
		return 0, nil
	}
	content = bytes.Trim(line[level:], " \t")
	end := textutil.BackChar(content, len(content), '#')
	if end < len(content) && (end == 0 || content[end-1] == ' ' || content[end-1] == '\t') {
		content = bytes.TrimRight(content[:end], " \t")
	}
	return
}

func commonMarkSetext(line []byte) int {
	if commonMarkIndent(line) > 3 {
		return 0
	}
	line = bytes.Trim(line, " \t")
	if len(line) == 0 || line[0] != '=' && line[0] != '-' {
		return 0
	}
	if textutil.SkipChar(line, 0, line[0]) != len(line) {
		return 0
	}
	if line[0] == '=' {
		return 1
	}
	return 2
}

func commonMarkThematic(line []byte) bool {
	if commonMarkIndent(line) > 3 {
		return false
	}
	line = bytes.TrimLeft(line, " \t")
	if len(line) == 0 || line[0] != '-' && line[0] != '*' && line[0] != '_' {
		return false
	}
	marker, count := line[0], 0
	for _, c := range line {
		if c == marker {
			count++
		} else if c != ' ' && c != '\t' {
			return false
		}
	}
	return count >= 3
}

func commonMarkFence(line []byte) (marker byte, count, indent int, info []byte) {
	indent = commonMarkIndent(line)
	if indent > 3 {
		return
	}
	line = bytes.TrimLeft(line, " \t")
	if len(line) == 0 || line[0] != '`' && line[0] != '~' {
		return
	}
	marker = line[0]
	count = textutil.SkipChar(line, 0, marker)
	if count < 3 {
		return 0, 0, 0, nil
	}
	info = bytes.Trim(line[count:], " \t")
	if marker == '`' && bytes.IndexByte(info, '`') >= 0 {
		return 0, 0, 0, nil
	}
	// like the legacy parser, ``` {go} has info string "go"
	if enclosedBy(info, '{', '}') && bytes.IndexByte(info[1:len(info)-1], '}') < 0 {
		info = bytes.TrimSpace(info[1 : len(info)-1])
	}
	return
}

func commonMarkQuotePrefix(line []byte) int {
	if commonMarkIndent(line) > 3 {
		return 0
	}
	i := skipHSpace(line, 0)
	if textutil.ByteAt(line, i, '>') {
		return i + 1
	}
	return 0
}

func commonMarkQuoteContent(line []byte, prefix int) []byte {
	if prefix < len(line) && (line[prefix] == ' ' || line[prefix] == '\t') {
		return commonMarkDedentFrom(line[prefix:], prefix, 1)
	}
	return line[prefix:]
}

type commonMarkListMarker struct {
	indent, width, start int
	char                 byte
	ordered              bool
	content              []byte
}

func commonMarkListPrefix(line []byte) (m commonMarkListMarker, ok bool) {
	m.indent = commonMarkIndent(line)
	if m.indent > 3 {
		return
	}
	i := skipHSpace(line, 0)
	start := i
	if i >= len(line) {
		return
	}
	if line[i] == '-' || line[i] == '+' || line[i] == '*' {
		m.char = line[i]
		i++
	} else {
		i = textutil.SkipDigits(line, i)
		if i == start || i-start > 9 || i >= len(line) || line[i] != '.' && line[i] != ')' {
			return
		}
		m.ordered = true
		m.start, _ = strconv.Atoi(string(line[start:i]))
		m.char = line[i]
		i++
	}
	if i < len(line) && line[i] != ' ' && line[i] != '\t' {
		return
	}
	markerWidth := i
	if commonMarkBlank(line[i:]) {
		m.width = markerWidth + 1
		m.content = nil
		return m, true
	}
	_, column := commonMarkSkipIndent(line, i, i)
	padding := column - i
	if padding > 4 {
		padding = 1
	}
	m.width = markerWidth + padding
	m.content = commonMarkDedentFrom(line[markerWidth:], markerWidth, padding)
	return m, true
}

func commonMarkInterrupts(line []byte) bool {
	if commonMarkIndent(line) > 3 {
		return false
	}
	if level, _ := commonMarkHeading(line); level > 0 {
		return true
	}
	if commonMarkThematic(line) || commonMarkQuotePrefix(line) > 0 {
		return true
	}
	if marker, _, _, _ := commonMarkFence(line); marker != 0 {
		return true
	}
	if kind, _ := commonMarkHTMLStart(line); kind > 0 && kind < 7 {
		return true
	}
	if m, ok := commonMarkListPrefix(line); ok && len(m.content) > 0 && (!m.ordered || m.start == 1) {
		return true
	}
	return false
}

func (p *Parser) commonMarkBlock(data []byte) int {
	line, end := commonMarkLine(data)
	if commonMarkIndent(line) >= 4 {
		return p.commonMarkCode(data)
	}
	if level, content := commonMarkHeading(line); level > 0 {
		p.commonMarkAddHeading(level, content)
		return end
	}
	if marker, count, indent, info := commonMarkFence(line); marker != 0 {
		return p.commonMarkFencedCode(data, end, marker, count, indent, info)
	}
	if commonMarkThematic(line) {
		p.AddBlock(&ast.HorizontalRule{})
		return end
	}
	if commonMarkQuotePrefix(line) > 0 {
		return p.commonMarkQuote(data)
	}
	if kind, closer := commonMarkHTMLStart(line); kind > 0 {
		return p.commonMarkHTML(data, kind, closer)
	}
	if m, ok := commonMarkListPrefix(line); ok {
		return p.commonMarkList(data, m)
	}
	if n := p.commonMarkTable(data); n > 0 {
		return n
	}
	return p.commonMarkParagraph(data)
}

// commonMarkHook runs Opts.ParserHook at the start of a block, like the
// historical parser does, and returns how much of data it consumed.
func (p *Parser) commonMarkHook(data []byte) int {
	if !p.commonMarkHooks {
		return 0
	}
	return p.runParserHook(data)
}

func (p *Parser) commonMarkAddHeading(level int, content []byte) {
	heading := &ast.Heading{Level: level, Container: ast.Container{Content: content}}
	if p.commonMarkExtensions&AutoHeadingIDs != 0 {
		p.autoHeadingID(heading, content)
	}
	p.AddBlock(heading)
}

// commonMarkTableStart reports whether data starts with a table, and whether
// the table has a header row before the delimiter row.
func (p *Parser) commonMarkTableStart(data []byte) (ok, hasHeader bool) {
	if p.commonMarkExtensions&Tables == 0 {
		return false, false
	}
	line, lineEnd := commonMarkLine(data)
	if commonMarkIndent(line) > 3 || bytes.IndexByte(line, '|') < 0 || p.commonMarkLazy(data) {
		return false, false
	}
	header, size, _ := p.tableStart(data[skipHSpace(data, 0):])
	if size > 0 && header != nil && p.commonMarkLazy(data[lineEnd:]) {
		return false, false
	}
	return size > 0, size > 0 && header != nil
}

// commonMarkTableFollows reports whether line is a delimiter row completing a
// table whose header is header.
func (p *Parser) commonMarkTableFollows(header, line []byte) bool {
	if commonMarkIndent(line) > 3 || bytes.IndexByte(line, '-') < 0 {
		return false
	}
	pair := make([]byte, 0, len(header)+len(line)+2)
	pair = append(pair, header...)
	pair = append(pair, '\n')
	pair = append(pair, line...)
	pair = append(pair, '\n')
	h, size, _ := p.tableStart(pair[skipHSpace(pair, 0):])
	return size > 0 && h != nil
}

// commonMarkTableInterrupts reports whether a table that starts at data ends
// the paragraph before it. A table without a header, which starts with the
// delimiter row, does not: that row follows a header with a different number
// of cells or is just text.
func (p *Parser) commonMarkTableInterrupts(data []byte) bool {
	_, hasHeader := p.commonMarkTableStart(data)
	return hasHeader
}

// commonMarkStartsBlock reports whether a line starts a block, for a table
// body, which has no paragraph. Unlike commonMarkInterrupts, an empty list
// item, an ordered list not starting at 1 and an HTML block of type 7 start a
// block here: the paragraph exceptions don't apply to a table.
func commonMarkStartsBlock(line []byte) bool {
	if commonMarkInterrupts(line) {
		return true
	}
	if kind, _ := commonMarkHTMLStart(line); kind > 0 {
		return true
	}
	_, isItem := commonMarkListPrefix(line)
	return isItem
}

// tableRowEnds reports whether the line at data, a line of a table body with
// pipes pipes, ends the table. Outside CommonMark mode a line without a pipe
// does. In CommonMark mode the table ends at a blank line, at the start of
// another block, at a line indented by 4 spaces, and at a lazy continuation
// line of a container. Any other line is a row, with or without a pipe.
func (p *Parser) tableRowEnds(data []byte, pipes int) bool {
	if p.Opts.Flags&CommonMark == 0 {
		return pipes == 0
	}
	line, _ := commonMarkLine(data)
	return commonMarkBlank(line) || commonMarkIndent(line) >= 4 || p.commonMarkLazy(data) || commonMarkStartsBlock(line)
}

func (p *Parser) commonMarkTable(data []byte) int {
	if ok, _ := p.commonMarkTableStart(data); !ok {
		return 0
	}
	indent := skipHSpace(data, 0)
	return indent + p.table(data[indent:])
}

func (p *Parser) commonMarkCode(data []byte) int {
	var work bytes.Buffer
	// last is the end of the last code line in work; consumed is its end in data.
	i, last, consumed := 0, 0, 0
	for i < len(data) {
		line, end := commonMarkLine(data[i:])
		if commonMarkBlank(line) {
			work.Write(commonMarkDedent(line, 4))
			work.WriteByte('\n')
		} else {
			if commonMarkIndent(line) < 4 {
				break
			}
			work.Write(commonMarkDedent(line, 4))
			work.WriteByte('\n')
			last = work.Len()
			consumed = i + end
		}
		i += end
	}
	p.AddBlock(&ast.CodeBlock{Leaf: ast.Leaf{Literal: work.Bytes()[:last]}})
	// Trailing blank lines are not part of the code block. Leave them to the
	// caller so a blank line before the next block makes a list item loose.
	return consumed
}

func (p *Parser) commonMarkFencedCode(data []byte, i int, marker byte, count, indent int, info []byte) int {
	var work bytes.Buffer
	for i < len(data) {
		line, end := commonMarkLine(data[i:])
		trimmed := bytes.TrimLeft(line, " \t")
		if commonMarkIndent(line) <= 3 && len(trimmed) > 0 && trimmed[0] == marker && textutil.SkipChar(trimmed, 0, marker) >= count && commonMarkBlank(trimmed[textutil.SkipChar(trimmed, 0, marker):]) {
			i += end
			break
		}
		work.Write(commonMarkDedent(line, indent))
		work.WriteByte('\n')
		i += end
	}
	p.AddBlock(&ast.CodeBlock{
		IsFenced:    true,
		Info:        commonMarkLiteral(info),
		FenceChar:   marker,
		FenceLength: count,
		FenceOffset: indent,
		Leaf:        ast.Leaf{Literal: work.Bytes()},
	})
	return i
}

// commonMarkParagraphEnd scans from the start of data to the end of the
// paragraph: a blank line, an interrupting block, or a non-lazy setext
// underline. When a setext underline ends the paragraph, setextLevel is 1 or 2
// and setextEnd is the byte offset after the underline line.
func (p *Parser) commonMarkParagraphEnd(data []byte) (limit, setextLevel, setextEnd int) {
	for limit < len(data) {
		line, end := commonMarkLine(data[limit:])
		if commonMarkBlank(line) {
			break
		}
		if limit > 0 {
			if level := commonMarkSetext(line); level > 0 && !p.commonMarkLazy(data[limit:]) {
				return limit, level, limit + end
			}
			if commonMarkInterrupts(line) || p.commonMarkTableInterrupts(data[limit:]) {
				break
			}
		}
		limit += end
	}
	return limit, 0, 0
}

func commonMarkTrimParagraph(data []byte) []byte {
	// While no line is indented, the paragraph is data as is and work stays
	// empty. The first indented line copies the lines so far.
	var work bytes.Buffer
	copied := false
	for i := 0; i < len(data); {
		line, end := commonMarkLine(data[i:])
		if trimmed := bytes.TrimLeft(line, " \t"); copied || len(trimmed) < len(line) {
			if !copied {
				copied = true
				work.Write(data[:i])
			}
			work.Write(trimmed)
			work.WriteByte('\n')
		}
		i += end
	}
	if copied {
		return work.Bytes()
	}
	// The full slice expression keeps appends off the bytes after it.
	return data[:len(data):len(data)]
}

func (p *Parser) commonMarkParagraph(data []byte) int {
	// Collect the paragraph lines up to a blank line, interrupting block, or
	// non-lazy setext underline first, then strip leading link reference
	// definitions only from those collected lines.
	limit, setextLevel, setextEnd := p.commonMarkParagraphEnd(data)
	i := 0
	for i < limit {
		n := p.commonMarkReference(data[i:limit])
		if n == 0 {
			break
		}
		i += n
	}
	if i == limit {
		if i >= len(data) {
			return i
		}
		line, _ := commonMarkLine(data[i:])
		if commonMarkBlank(line) || commonMarkInterrupts(line) || p.commonMarkTableInterrupts(data[i:]) {
			return i
		}
		// Definitions consumed every line before a setext underline that cannot
		// interrupt a paragraph (e.g. "===" or "-"). That underline has no
		// heading text above it, so it begins the paragraph text itself; no
		// further definitions may be parsed from it.
		restLimit, restSetext, restSetextEnd := p.commonMarkParagraphEnd(data[i:])
		limit = i + restLimit
		setextLevel = restSetext
		setextEnd = i + restSetextEnd
	}
	content := commonMarkTrimParagraph(data[i:limit])
	if setextLevel > 0 {
		p.commonMarkAddHeading(setextLevel, bytes.Trim(content, " \t\n"))
		return setextEnd
	}
	p.renderParagraph(content)
	return limit
}

func (p *Parser) commonMarkReference(data []byte) int {
	start := skipHSpace(data, 0)
	if !textutil.ByteAt(data, start, '[') {
		return 0
	}
	close := commonMarkLabelEnd(data, start+1)
	if close < 0 || !textutil.ByteAt(data, close+1, ':') {
		return 0
	}
	label := data[start+1 : close]
	if commonMarkLabel(label) == "" {
		return 0
	}
	i := commonMarkLinkSpace(data, close+2)
	destEnd, destination, ok := commonMarkDestination(data, i)
	if !ok {
		return 0
	}
	end := skipHSpace(data, destEnd)
	lineEnd := end
	if end < len(data) && data[end] != '\n' {
		lineEnd = -1
	}
	var title []byte
	titleStart := commonMarkLinkSpace(data, destEnd)
	if titleStart > destEnd {
		if titleEnd, rawTitle, found := p.commonMarkTitle(data, titleStart); found {
			titleEnd = skipHSpace(data, titleEnd)
			if titleEnd == len(data) || data[titleEnd] == '\n' {
				title = rawTitle
				end = titleEnd
				lineEnd = end
			}
		}
	}
	if lineEnd < 0 {
		return 0
	}
	end = textutil.SkipCharN(data, end, '\n', 1)
	key := commonMarkLabel(label)
	if _, exists := p.refs[key]; !exists {
		p.refs[key] = &reference{link: destination, title: title}
	}
	p.AddBlock(&ast.ReferenceDefinition{Label: label, Destination: commonMarkURL(commonMarkLiteral(destination)), Title: commonMarkLiteral(title), Leaf: ast.Leaf{Literal: data[:end]}})
	return end
}

// A container may omit its prefix only while its innermost paragraph is open.
// Track that leaf while collecting the container's source for the shared block
// pass; fenced code, HTML, and tables cannot use lazy continuation.
type commonMarkContinuation struct {
	paragraph   bool
	table       bool
	tableHeader []byte // previous paragraph line if it can be a table header
	fence       byte
	count       int
	// the indentation of the fence's opening line, which its lines lose
	fenceIndent int
	html        int
	closer      string
	// the containers opened by earlier lines, innermost last: quoteMark for a
	// block quote, or the content column of a list item, counted from the
	// start of the line or of the enclosing quote's content. Their lines are
	// read without the quote markers and that indentation.
	items []int
	// the innermost item began with an empty line and has no content yet: a
	// blank line ends it
	emptyItem bool
}

// literal returns how many columns of indentation a line in the open fenced
// code loses after its containers' (0 in an HTML block), or -1 outside them.
func (s *commonMarkContinuation) literal() int {
	if s.fence != 0 {
		return s.fenceIndent
	}
	if s.html != 0 {
		return 0
	}
	return -1
}

// quoteMark stands for a block quote in commonMarkContinuation.items.
const quoteMark = -1

func (s *commonMarkContinuation) feed(p *Parser, line []byte) {
	// A line indented to the content of a nested list item belongs to it, so
	// read it as that item's parser will: in "1.  a\n\n     b" the b line is
	// paragraph text, not an indented code block. A less indented line closes
	// the items it doesn't reach, unless it is a lazy paragraph continuation.
	if commonMarkBlank(line) && s.emptyItem {
		s.items = s.items[:len(s.items)-1]
	}
	if commonMarkBlank(line) {
		// a line without the marker ends a block quote
		for i, c := range s.items {
			if c == quoteMark {
				s.items = s.items[:i]
				break
			}
		}
	}
	s.emptyItem = false
	base := 0
	// whether the paragraph this line may continue is still open in the
	// container the line's first marker would be in
	open := s.paragraph
	if len(s.items) > 0 && !commonMarkBlank(line) {
		// match the open containers in order: a quote needs its marker, an
		// item enough indentation
		n, rest, restBase := 0, line, 0
		for n < len(s.items) {
			if s.items[n] == quoteMark {
				prefix := commonMarkQuotePrefix(commonMarkDedent(rest, restBase))
				if prefix == 0 {
					break
				}
				rest, restBase = commonMarkQuoteContent(commonMarkDedent(rest, restBase), prefix), 0
			} else if !commonMarkBlank(rest) && commonMarkIndent(rest) < s.items[n] {
				break
			} else {
				restBase = s.items[n]
			}
			n++
		}
		// what follows the matched containers decides whether the line is
		// lazy: a quote marker they consume doesn't interrupt the paragraph
		cur := commonMarkDedent(rest, restBase)
		_, isItem := commonMarkListPrefix(cur)
		if n == len(s.items) || !s.paragraph || isItem || commonMarkInterrupts(cur) {
			if n < len(s.items) {
				s.table = false
				s.tableHeader = nil
			}
			open = open && n == len(s.items)
			s.items = s.items[:n]
			line, base = commonMarkDedent(rest, restBase), restBase
		}
	}
	if s.fence == 0 && s.html == 0 && p.commonMarkExtensions&Tables != 0 && s.tableHeader != nil && p.commonMarkTableFollows(s.tableHeader, line) {
		s.table = true
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	nonThematic := commonMarkNonThematic(line)
	// content nested deeper than maxNesting is not parsed
	for depth := 0; depth < maxNesting; depth++ {
		if prefix := commonMarkQuotePrefix(line); prefix > 0 {
			line = commonMarkQuoteContent(line, prefix)
			if s.fence == 0 && s.html == 0 && len(s.items) < maxNesting {
				s.items = append(s.items, quoteMark)
				base = 0
				s.table = false
				s.tableHeader = nil
			}
			continue
		}
		if m, ok := commonMarkListPrefix(line); ok && (nonThematic > 0 && len(line) >= nonThematic || !commonMarkThematic(line)) {
			// An item that is empty or numbered other than 1 can't interrupt
			// a paragraph: "10. b" right after paragraph text continues it.
			if depth == 0 && open && (m.ordered && m.start != 1 || commonMarkBlank(m.content)) {
				break
			}
			// In fenced code or HTML a marker is text.
			if s.fence == 0 && s.html == 0 && len(s.items) < maxNesting {
				base += m.width
				s.items = append(s.items, base)
				s.emptyItem = commonMarkBlank(m.content)
				s.table = false
				s.tableHeader = nil
			}
			line = m.content
			continue
		}
		break
	}
	if s.fence != 0 {
		trimmed := bytes.Trim(line, " \t")
		if commonMarkIndent(line) <= 3 && len(trimmed) > 0 && trimmed[0] == s.fence && textutil.SkipChar(trimmed, 0, s.fence) >= s.count && commonMarkBlank(trimmed[textutil.SkipChar(trimmed, 0, s.fence):]) {
			s.fence = 0
		}
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if s.html != 0 {
		if s.html >= 6 && commonMarkBlank(line) || commonMarkHTMLEnds(line, s.closer) {
			s.html = 0
		}
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if s.table {
		if !commonMarkBlank(line) && commonMarkIndent(line) < 4 && !commonMarkStartsBlock(line) {
			return
		}
		s.table = false
	}
	if commonMarkBlank(line) {
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if marker, count, indent, _ := commonMarkFence(line); marker != 0 {
		s.fence, s.count, s.fenceIndent = marker, count, indent
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if kind, closer := commonMarkHTMLStart(line); kind > 0 && (!s.paragraph || kind < 7) {
		if closer == "" || !commonMarkHTMLEnds(line, closer) {
			s.html, s.closer = kind, closer
		}
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if level, _ := commonMarkHeading(line); level > 0 || commonMarkThematic(line) || s.paragraph && commonMarkSetext(line) > 0 {
		s.paragraph = false
		s.tableHeader = nil
		return
	}
	if !s.paragraph && commonMarkIndent(line) >= 4 {
		s.tableHeader = nil
		return
	}
	if !s.paragraph && p.commonMarkExtensions&Tables != 0 && commonMarkIndent(line) <= 3 && bytes.IndexByte(line, '|') >= 0 && bytes.IndexByte(line, '-') >= 0 {
		if ok, _ := p.commonMarkTableStart(line); ok {
			s.table = true
			s.tableHeader = nil
			return
		}
	}
	s.paragraph = true
	if p.commonMarkExtensions&Tables != 0 && commonMarkIndent(line) <= 3 && bytes.IndexByte(line, '|') >= 0 {
		s.tableHeader = line
	} else {
		s.tableHeader = nil
	}
}

func (p *Parser) commonMarkQuote(data []byte) int {
	var work bytes.Buffer
	var state commonMarkContinuation
	var lazyOffsets []int
	i := 0
	for i < len(data) {
		line, end := commonMarkLine(data[i:])
		lazy := p.commonMarkLazy(data[i:])
		if prefix := commonMarkQuotePrefix(line); prefix > 0 {
			column := prefix
			if prefix < len(line) && (line[prefix] == ' ' || line[prefix] == '\t') {
				column++
			}
			line = commonMarkQuoteContent(line, prefix)
			if !lazy {
				line = commonMarkExpandTabs(line, column, state.paragraph, state.items, state.literal())
			}
			state.feed(p, line)
		} else if _, isItem := commonMarkListPrefix(line); !state.paragraph || commonMarkBlank(line) || isItem && !lazy || commonMarkInterrupts(line) {
			// Without its marker the line closes the quote, so a list
			// marker on it starts a list instead of interrupting the
			// paragraph: an empty item or one numbered other than 1 is not
			// lazy text either. A line an enclosing container already took
			// as lazy stays lazy.
			break
		} else {
			lazy = true
		}
		if lazy {
			lazyOffsets = append(lazyOffsets, work.Len())
		}
		work.Write(line)
		work.WriteByte('\n')
		i += end
	}
	block := p.AddBlock(&ast.BlockQuote{})
	p.commonMarkMarkLazy(work.Bytes(), lazyOffsets)
	p.Block(work.Bytes())
	p.Finalize(block)
	return i
}

func (p *Parser) commonMarkList(data []byte, first commonMarkListMarker) int {
	list := &ast.List{Tight: true, BulletChar: first.char, Delimiter: first.char, Start: first.start}
	if first.ordered {
		list.ListFlags = ast.ListTypeOrdered
	}
	p.AddBlock(list)
	i := 0
	for i < len(data) {
		line, end := commonMarkLine(data[i:])
		m, ok := commonMarkListPrefix(line)
		if !ok || m.char != first.char || m.ordered != first.ordered || commonMarkThematic(line) {
			break
		}
		item := &ast.ListItem{ListFlags: list.ListFlags, BulletChar: m.char, Delimiter: m.char}
		p.tip = list
		p.addChild(item)
		var work bytes.Buffer
		var lazyOffsets []int
		if p.commonMarkLazy(data[i:]) {
			lazyOffsets = append(lazyOffsets, 0)
		}
		m.content = commonMarkExpandTabs(m.content, m.width, false, nil, -1)
		work.Write(m.content)
		work.WriteByte('\n')
		var state commonMarkContinuation
		state.feed(p, m.content)
		i += end
		blankStart := -1
		betweenItems := false
		// An item can begin with at most one blank line: one that is still
		// empty ends at a blank line. Once it has content, it goes on after
		// blank lines like any other item.
		hasContent := len(m.content) > 0
		for i < len(data) {
			line, end = commonMarkLine(data[i:])
			if commonMarkBlank(line) {
				if blankStart < 0 {
					blankStart = i
				}
				// whitespace past the item's indentation belongs to the
				// content, as in fenced code
				work.Write(commonMarkExpandTabs(commonMarkDedent(line, m.width), m.width, false, state.items, state.literal()))
				work.WriteByte('\n')
				state.feed(p, nil)
				i += end
				continue
			}
			if commonMarkIndent(line) >= m.width && (hasContent || blankStart < 0) {
				content := line
				if p.commonMarkLazy(data[i:]) {
					// The line is paragraph text. Without its indentation it
					// could start a block and interrupt the paragraph.
					lazyOffsets = append(lazyOffsets, work.Len())
				} else {
					content = commonMarkExpandTabs(commonMarkDedent(line, m.width), m.width, state.paragraph, state.items, state.literal())
					state.feed(p, content)
				}
				work.Write(content)
				work.WriteByte('\n')
				hasContent = true
				blankStart = -1
				i += end
				continue
			}
			if next, found := commonMarkListPrefix(line); found && !commonMarkThematic(line) {
				betweenItems = next.char == first.char && next.ordered == first.ordered
				break
			}
			if state.paragraph && blankStart < 0 && !commonMarkInterrupts(line) {
				lazyOffsets = append(lazyOffsets, work.Len())
				work.Write(line)
				work.WriteByte('\n')
				i += end
				continue
			}
			break
		}
		p.commonMarkMarkLazy(work.Bytes(), lazyOffsets)
		if p.commonMarkBlocks(work.Bytes()) {
			list.Tight = false
		}
		// blank lines inside fenced code or an HTML block that is still
		// open at the next item are content, not a gap between items
		if blankStart >= 0 && (state.fence == 0 && state.html == 0 || !betweenItems) {
			if betweenItems {
				list.Tight = false
			} else {
				i = blankStart
			}
		}
		p.tip = list
		if !betweenItems {
			break
		}
	}
	children := list.GetChildren()
	for index, child := range children {
		item := child.(*ast.ListItem)
		item.Tight = list.Tight
		if index == 0 {
			item.ListFlags |= ast.ListItemBeginningOfList
		}
		if index == len(children)-1 {
			item.ListFlags |= ast.ListItemEndOfList
		}
		if !list.Tight {
			item.ListFlags |= ast.ListItemContainsBlock
		}
	}
	p.Finalize(list)
	return i
}

func (p *Parser) commonMarkLazy(data []byte) bool {
	return len(data) > 0 && p.commonMarkLazyLines[&data[0]]
}

func (p *Parser) commonMarkMarkLazy(data []byte, offsets []int) {
	if len(offsets) == 0 {
		return
	}
	for _, offset := range offsets {
		if offset < len(data) {
			textutil.MapSet(&p.commonMarkLazyLines, &data[offset], true)
		}
	}
}

var commonMarkBlockTags = stringSet("address", "article", "aside", "base", "basefont", "blockquote", "body", "caption", "center", "col", "colgroup", "dd", "details", "dialog", "dir", "div", "dl", "dt", "fieldset", "figcaption", "figure", "footer", "form", "frame", "frameset", "h1", "h2", "h3", "h4", "h5", "h6", "head", "header", "hr", "html", "iframe", "legend", "li", "link", "main", "menu", "menuitem", "nav", "noframes", "ol", "optgroup", "option", "p", "param", "search", "section", "summary", "table", "tbody", "td", "tfoot", "th", "thead", "title", "tr", "track", "ul")

func commonMarkHTMLStart(line []byte) (kind int, closer string) {
	if commonMarkIndent(line) > 3 {
		return
	}
	line = bytes.TrimLeft(line, " \t")
	if len(line) == 0 || line[0] != '<' {
		return
	}
	lower := strings.ToLower(string(line))
	for _, tag := range []string{"script", "pre", "style", "textarea"} {
		prefix := "<" + tag
		if strings.HasPrefix(lower, prefix) && (len(line) == len(prefix) || line[len(prefix)] == '>' || IsSpace(line[len(prefix)])) {
			return 1, commonMarkRawEnd
		}
	}
	for index, pair := range [][2]string{{"<!--", "-->"}, {"<?", "?>"}, {"<!", ">"}, {"<![CDATA[", "]]>"}} {
		if bytes.HasPrefix(line, []byte(pair[0])) {
			if index == 2 && (len(line) <= 2 || !IsLetter(line[2])) {
				continue
			}
			return index + 2, pair[1]
		}
	}
	i := textutil.SkipCharN(line, 1, '/', 1)
	start := i
	for i < len(line) && (IsAlnum(line[i]) || line[i] == '-') {
		i++
	}
	if i > start && (i == len(line) || IsSpace(line[i]) || line[i] == '>' || line[i] == '/' && textutil.ByteAt(line, i+1, '>')) && inStringSet(commonMarkBlockTags, strings.ToLower(string(line[start:i]))) {
		return 6, ""
	}
	if tag := commonMarkHTMLTag.Find(line); tag != nil && commonMarkBlank(line[len(tag):]) {
		return 7, ""
	}
	return
}

// commonMarkRawEnd stands for the end condition of an HTML block of kind 1,
// which any of its four end tags meets: <script> ends at </textarea> too.
const commonMarkRawEnd = "</script>|</pre>|</style>|</textarea>"

// commonMarkHTMLEnds reports whether line contains closer, the end condition
// returned by commonMarkHTMLStart.
func commonMarkHTMLEnds(line []byte, closer string) bool {
	if closer == "" {
		return false
	}
	lower := strings.ToLower(string(line))
	if closer == commonMarkRawEnd {
		for _, c := range strings.Split(closer, "|") {
			if strings.Contains(lower, c) {
				return true
			}
		}
		return false
	}
	return strings.Contains(lower, closer)
}

func (p *Parser) commonMarkHTML(data []byte, kind int, closer string) int {
	i := 0
	for i < len(data) {
		line, end := commonMarkLine(data[i:])
		if kind >= 6 && commonMarkBlank(line) {
			break
		}
		i += end
		if commonMarkHTMLEnds(line, closer) {
			break
		}
	}
	p.AddBlock(&ast.HTMLBlock{Leaf: ast.Leaf{Literal: data[:i]}})
	return i
}
