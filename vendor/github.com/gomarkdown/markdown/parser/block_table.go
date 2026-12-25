package parser

import (
	"bytes"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// skipCodeSpan returns the closing backtick index, allowing table scanners to
// ignore pipes inside code. It returns i when no span starts there.
func skipCodeSpan(data []byte, i int) int {
	if data[i] != '`' || isEscape(data, i) {
		return i
	}
	// If no later run reaches the opener length, the inline parser retries
	// shorter suffixes of the opener, so the longest later run wins.
	k := textutil.SkipChar(data, i, '`') - i
	best, bestEnd := 0, i+k-1
	run := 0
	for j := i + k; j < len(data); j++ {
		if data[j] != '`' {
			run = 0
			continue
		}
		run++
		if run == k {
			return j
		}
		if run > best {
			best, bestEnd = run, j
		}
	}
	return bestEnd
}

// padCell reports whether a row with too few cells can get another empty one,
// which it can until that has added expansionLimit cells in all. Then the
// rest of the rows only have the cells they have.
func (p *Parser) padCell() bool {
	if p.paddedCells >= p.expansionLimit() {
		return false
	}
	p.paddedCells++
	return true
}

func (p *Parser) tableRow(data []byte, columns []ast.CellAlignFlags, header bool) {
	p.AddBlock(&ast.TableRow{})
	col := 0

	commonMark := p.Opts.Flags&CommonMark != 0
	i := 0
	if commonMark {
		i = textutil.SkipCharN(data, skipHSpace(data, 0), '|', 1)
	} else {
		i = textutil.SkipChar(data, 0, '|')
	}

	n := len(data)
	colspans := 0 // keep track of total colspan in this row.
	for col = 0; col < len(columns) && i < n; col++ {
		colspan := 0
		i = textutil.SkipChar(data, i, ' ')

		cellStart := i
		// past the end of the row, the remaining columns get empty cells
		padding := i >= n || data[i] == '\n'

		for i < n && (data[i] != '|' || isEscape(data, i)) && data[i] != '\n' {
			i = skipCodeSpan(data, i)
			i++
		}

		cellEnd := i

		// In CommonMark mode each pipe separates cells. The legacy syntax
		// treats extra pipes as a colspan.
		for textutil.ByteAt(data, i, '|') && !isEscape(data, i) {
			i++
			if commonMark {
				break
			}
			colspan++
		}
		// only colspan > 1 makes sense.
		if colspan < 2 {
			colspan = 0
		}

		for cellEnd > cellStart && cellEnd-1 < n && data[cellEnd-1] == ' ' {
			cellEnd--
		}

		block := &ast.TableCell{
			IsHeader: header,
			Align:    columns[col],
			ColSpan:  colspan,
		}
		content := data[cellStart:cellEnd]
		if commonMark {
			content = unescapeTableCellPipes(content)
		}
		block.Content = content
		if cellStart == cellEnd && colspans > 0 {
			// an empty cell that we should ignore, it exists because of colspan
			colspans--
		} else if padding && !p.padCell() {
			break
		} else {
			p.AddBlock(block)
		}

		if colspan > 0 {
			colspans += colspan - 1
		}
	}

	// pad it out with empty columns to get the right number
	for ; col < len(columns) && p.padCell(); col++ {
		block := &ast.TableCell{
			IsHeader: header,
			Align:    columns[col],
		}
		p.AddBlock(block)
	}

	// silently ignore rows with too many cells
}

// unescapeTableCellPipes turns escaped pipes (`\|`, where `|` follows an odd
// number of backslashes) into literal `|` before inline parsing so code spans
// and other non-escaping inline constructs in table cells receive `|`.
func unescapeTableCellPipes(cell []byte) []byte {
	if !bytes.Contains(cell, []byte(`\|`)) {
		return cell
	}
	out := make([]byte, 0, len(cell))
	last := 0
	for i := 0; i < len(cell); i++ {
		if cell[i] == '|' && isEscape(cell, i) {
			out = append(out, cell[last:i-1]...)
			out = append(out, '|')
			last = i + 1
		}
	}
	return append(out, cell[last:]...)
}

// tableFooter parses the (optional) table footer. A line of only pipes is not
// a footer but a row of empty cells.
func (p *Parser) tableFooter(data []byte) bool {
	colCount := 1
	hasEquals := false

	// ignore up to 3 spaces
	n := len(data)
	i := textutil.SkipCharN(data, 0, ' ', 3)
	for ; i < n && data[i] != '\n'; i++ {
		if data[i] == '|' && !isEscape(data, i) {
			colCount++
			continue
		}
		// remaining data must be the = character
		if data[i] != '=' {
			return false
		}
		hasEquals = true
	}

	// doesn't look like a table footer
	if colCount == 1 || !hasEquals {
		return false
	}

	p.AddBlock(&ast.TableFooter{})

	return true
}

// tableHeader parses the header. If recognized it will also add a table.
func (p *Parser) tableHeader(data []byte, doRender bool) (size int, columns []ast.CellAlignFlags, table ast.Node) {
	header, size, columns := p.tableStart(data)
	if size > 0 && doRender {
		table = &ast.Table{}
		p.AddBlock(table)
		if header != nil {
			p.AddBlock(&ast.TableHeader{})
			p.tableRow(header, columns, true)
		}
	}
	return size, columns, table
}

// tableStart scans the header and the delimiter row of a table. size is 0 if
// there is no table. header is nil if the table starts with the delimiter row.
func (p *Parser) tableStart(data []byte) (header []byte, size int, columns []ast.CellAlignFlags) {
	i := 0
	colCount := 1
	headerIsUnderline := true
	headerIsWithEmptyFields := true
	// Most lines are not table headers. A header needs a '|', so reject
	// the first line with a SIMD IndexByte before the per-byte scan.
	lineEnd := skipUntilChar(data, 0, '\n')
	if bytes.IndexByte(data[:lineEnd], '|') < 0 {
		return
	}
	// Scan only the header line: a backtick with no closing delimiter on
	// this line must not pair with one further down the document.
	for i = 0; i < lineEnd; i++ {
		i = skipCodeSpan(data[:lineEnd], i)

		if data[i] == '|' && !isEscape(data, i) {
			colCount++
		}
		if !byteIn(data[i], "- :|") {
			headerIsUnderline = false
		}
		if data[i] != ' ' && data[i] != '|' {
			headerIsWithEmptyFields = false
		}
	}

	// doesn't look like a table header
	if colCount == 1 {
		return
	}

	// include the newline in the data sent to tableRow
	j := textutil.SkipCharN(data, i, '\n', 1)
	header = data[:j]

	// column count ignores pipes at beginning or end of line
	if data[0] == '|' {
		colCount--
	}
	tmp := bytes.TrimRight(header, " \n")
	if n := len(tmp); n > 2 && tmp[n-1] == '|' && !isEscape(tmp, n-1) {
		colCount--
	}

	// if the header looks like an underline, then we omit the header
	// and parse the first line again as underline
	if headerIsUnderline && !headerIsWithEmptyFields {
		// GFM has no tables without a header, so in CommonMark mode it's
		// the header if a delimiter row follows.
		if p.Opts.Flags&CommonMark != 0 {
			if size, columns = p.tableDelimiter(data, i+1, colCount); size > 0 {
				return header, size, columns
			}
		}
		header = nil
		i = 0
	} else {
		i++ // move past newline
	}

	size, columns = p.tableDelimiter(data, i, colCount)
	if header == nil && size > 0 && !p.startsWithTableRow(data[size:]) {
		// Only a delimiter row is text, which an empty table would drop.
		return nil, 0, nil
	}
	return header, size, columns
}

// startsWithTableRow reports whether the line at data is a row of a table body.
func (p *Parser) startsWithTableRow(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	pipes := bytes.Count(data[:skipUntilChar(data, 0, '\n')], []byte("|"))
	return !p.tableRowEnds(data, pipes)
}

// tableDelimiter parses the delimiter row at data[i:], which must have
// colCount columns. size is the index after it, or 0 if there is none.
func (p *Parser) tableDelimiter(data []byte, i, colCount int) (size int, columns []ast.CellAlignFlags) {
	if i >= len(data) {
		return
	}
	columns = make([]ast.CellAlignFlags, colCount)

	// The pipe can be indented up to 3 spaces.
	pipe := textutil.SkipCharN(data, i, ' ', 3)
	if textutil.ByteAt(data, pipe, '|') && !isEscape(data, pipe) {
		i = pipe + 1
	}
	i = textutil.SkipChar(data, i, ' ')

	// each column header is of form: / *:?-+:? *|/ with # dashes + # colons >= 3
	// and trailing | optional on last column
	col := 0
	n := len(data)
	for i < n && data[i] != '\n' {
		dashes := 0

		if data[i] == ':' {
			i++
			columns[col] |= ast.TableAlignmentLeft
			dashes++
		}
		j := textutil.SkipChar(data, i, '-')
		dashes += j - i
		i = j
		if i < n && data[i] == ':' {
			i++
			columns[col] |= ast.TableAlignmentRight
			dashes++
		}
		i = textutil.SkipChar(data, i, ' ')
		if i == n {
			return
		}
		// end of column test is messy
		switch {
		case dashes < 1:
			// not a valid column
			return

		case data[i] == '|' && !isEscape(data, i):
			// marker found, now skip past trailing whitespace
			col++
			i = textutil.SkipChar(data, i+1, ' ')

			// trailing junk found after last column
			if col >= colCount && i < len(data) && data[i] != '\n' {
				return
			}

		case (data[i] != '|' || isEscape(data, i)) && col+1 < colCount:
			// something else found where marker was required
			return

		case data[i] == '\n':
			// marker is optional for the last column
			col++

		default:
			// trailing junk found after last column
			return
		}
	}
	if col != colCount {
		return
	}

	size = textutil.SkipCharN(data, i, '\n', 1)
	return
}

// tableIndent returns the length of the up to 3 spaces before a table. With 4
// the line is code.
func tableIndent(data []byte) int {
	return textutil.SkipCharN(data, 0, ' ', 3)
}

// indentedTable parses a table whose header may be indented, as a table
// without its indentation.
func (p *Parser) indentedTable(data []byte) int {
	indent := tableIndent(data)
	if n := p.table(data[indent:]); n > 0 {
		return indent + n
	}
	return 0
}

func (p *Parser) table(data []byte) int {
	i, columns, table := p.tableHeader(data, true)
	if i == 0 {
		return 0
	}

	p.AddBlock(&ast.TableBody{})

	for i < len(data) {
		pipes, rowStart := 0, i
		for ; i < len(data) && data[i] != '\n'; i++ {
			if data[i] == '|' {
				pipes++
			}
		}

		if p.tableRowEnds(data[rowStart:], pipes) {
			i = rowStart
			break
		}

		// include the newline in data sent to tableRow
		i = textutil.SkipCharN(data, i, '\n', 1)

		if p.tableFooter(data[rowStart:i]) {
			continue
		}

		row := data[rowStart:i]
		// If the table starts with a pipe, so do its rows, and the spaces
		// before that pipe aren't a cell. Otherwise they are an empty one.
		if first := skipHSpace(row, 0); data[0] == '|' && textutil.ByteAt(row, first, '|') {
			row = row[first:]
		}
		p.tableRow(row, columns, false)
	}
	if p.extensions&Mmark == 0 {
		return i
	}
	if captionContent, id, consumed := parseCaption(data[i:], []byte(captionTable)); consumed > 0 {
		caption := &ast.Caption{}
		p.Inline(caption, captionContent)

		// Some switcheroo to re-insert the parsed table as a child of the captionfigure.
		figure := &ast.CaptionFigure{}
		figure.HeadingID = id
		table2 := &ast.Table{}
		// Retain any block level attributes.
		table2.AsContainer().Attribute = table.AsContainer().Attribute
		children := table.GetChildren()
		ast.RemoveFromTree(table)

		table2.SetChildren(children)
		ast.AppendChild(figure, table2)
		ast.AppendChild(figure, caption)

		p.addChild(figure)
		p.Finalize(figure)

		i += consumed
	}

	return i
}
