package parser

import (
	"bytes"
	"strings"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

func uliPrefix(data []byte) int {
	// start with up to 3 spaces
	i := textutil.SkipCharN(data, 0, ' ', 3)

	if i >= len(data)-1 {
		return 0
	}
	// need one of {'*', '+', '-'} followed by a space or a tab
	if (data[i] != '*' && data[i] != '+' && data[i] != '-') ||
		(data[i+1] != ' ' && data[i+1] != '\t') {
		return 0
	}
	return i + 2
}

// returns ordered list item prefix
func oliPrefix(data []byte) int {
	// start with up to 3 spaces
	i := textutil.SkipCharN(data, 0, ' ', 3)

	// count the digits
	start := i
	i = textutil.SkipDigits(data, i)
	if start == i || i >= len(data)-1 {
		return 0
	}

	// we need one or more digits followed by a dot and a space or a tab
	if data[i] != '.' && data[i] != ')' || !(data[i+1] == ' ' || data[i+1] == '\t') {
		return 0
	}
	return i + 2
}

func itemPrefix(data []byte) int { return max(uliPrefix(data), oliPrefix(data)) }

// returns definition list item prefix
func dliPrefix(data []byte) int {
	if len(data) < 2 {
		return 0
	}
	if data[0] != ':' || (data[1] != ' ' && data[1] != '\t') {
		return 0
	}
	return 2
}

func listIndent(data []byte, max int) (width, bytes int) {
	if len(data) > 0 && data[0] == '\t' {
		return 4, 1
	}
	for bytes < len(data) && width < max && data[bytes] == ' ' {
		width++
		bytes++
	}
	return
}

// parse ordered or unordered list block
func (p *Parser) list(data []byte, flags ast.ListType, start int, delim byte) int {
	i := 0
	flags |= ast.ListItemBeginningOfList
	list := &ast.List{
		ListFlags: flags,
		Tight:     true,
		Start:     start,
		Delimiter: delim,
	}
	flags &^= ast.ListStartSet
	block := p.AddBlock(list)

	for i < len(data) {
		skip := p.listItem(data[i:], &flags)
		if flags&ast.ListItemContainsBlock != 0 {
			list.Tight = false
		}
		i += skip
		if skip == 0 || flags&ast.ListItemEndOfList != 0 {
			break
		}
		flags &= ^ast.ListItemBeginningOfList
	}

	above := block.GetParent()
	p.tip = above
	return i
}

// Returns true if the list item is not the same type as its parent list
func listTypeChanged(data []byte, flags ast.ListType, definitionItem bool) bool {
	return definitionItem && flags&ast.ListTypeDefinition == 0 ||
		oliPrefix(data) > 0 && flags&ast.ListTypeOrdered == 0 ||
		uliPrefix(data) > 0 && flags&(ast.ListTypeOrdered|ast.ListTypeDefinition) != 0
}

// stripColumns removes up to n columns of leading spaces and tabs from line. A
// tab that goes past n keeps the rest of its columns as spaces, returned in pad.
func stripColumns(line []byte, n int) (pad int, rest []byte) {
	col, i := 0, 0
	for i < len(line) && col < n {
		switch line[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return 0, line[i:]
		}
		i++
	}
	if col > n {
		pad = col - n
	}
	return pad, line[i:]
}

// stripListIndent removes up to n columns of leading spaces and tabs from line,
// returning the columns removed and the remainder (with any leftover columns
// from a split tab prepended as spaces).
func stripListIndent(line []byte, n int) (stripped int, rest []byte) {
	col, i := 0, 0
	for i < len(line) && col < n {
		switch line[i] {
		case ' ':
			col++
		case '\t':
			col += 4 - col%4
		default:
			return col, line[i:]
		}
		i++
	}
	if col > n {
		return n, withPad(col-n, line[i:])
	}
	return col, line[i:]
}

func isListItemLine(data []byte) bool {
	return (uliPrefix(data) > 0 && !isHRule(data)) || oliPrefix(data) > 0
}

// isNestedListLine reports whether fullLine (with up-to-4-column stripped tail
// chunk) starts a list item belonging to a nested list that began at lineCol
// with nestCols of nested item markers.
func isNestedListLine(fullLine, chunk []byte, lineCol, nestCols int) bool {
	if isListItemLine(chunk) {
		return true
	}
	if _, rest := stripListIndent(fullLine, lineCol); isListItemLine(rest) {
		return true
	}
	if nestCols > 0 {
		if _, rest := stripListIndent(fullLine, lineCol+nestCols); isListItemLine(rest) {
			return true
		}
	}
	return false
}

// nestedItemPrefixes skips the markers of any nested list items at the start
// of data (each followed by spaces, as listItem skips them) and returns the
// remaining slice, the columns skipped in total, and the columns of the first
// nested item's marker (and trailing spaces) from startCol.
func nestedItemPrefixes(data []byte, startCol int) (rest []byte, totalCols, firstCols int) {
	col := startCol
	rest = data
	for len(rest) > 0 && !isHRule(rest) {
		n := itemPrefix(rest)
		if n == 0 {
			break
		}
		n = textutil.SkipChar(rest, n, ' ')
		for _, c := range rest[:n] {
			if c == '\t' {
				col += 4 - col%4
			} else {
				col++
			}
		}
		if firstCols == 0 {
			firstCols = col - startCol
		}
		rest = rest[n:]
	}
	return rest, col - startCol, firstCols
}

// isListQuoteLine reports whether fullLine (whose up-to-4-column stripped tail
// is chunk) continues a block quote that starts at column quoteCol.
func isListQuoteLine(fullLine, chunk []byte, quoteCol int) bool {
	if quotePrefix(chunk) > 0 {
		return true
	}
	pad, rest := stripColumns(fullLine, quoteCol)
	return pad <= 3 && quotePrefix(withPad(pad, rest)) > 0
}

// trackListFence updates marker and reports whether this line belongs to an
// indented fence or starts an unindented fence that ends the list.
func trackListFence(fullLine, chunk []byte, indent, fenceCol int, marker *string) (verbatim, endList bool) {
	if *marker != "" && indent > 0 {
		if _, closing := isFenceLine(chunk, nil, *marker); closing != "" {
			*marker = ""
		} else if fenceCol > indent {
			pad, rest := stripColumns(fullLine, fenceCol)
			if pad <= 3 {
				if _, closing := isFenceLine(withPad(pad, rest), nil, *marker); closing != "" {
					*marker = ""
				}
			}
		}
		return true, false
	}
	*marker = ""
	_, opening := isFenceLine(chunk, nil, "")
	if opening == "" {
		return false, false
	}
	if indent == 0 {
		return false, true
	}
	*marker = opening
	return false, false
}

// Parse a single list item.
// Assumes initial prefix is already removed if this is a sublist.
func (p *Parser) listItem(data []byte, flags *ast.ListType) int {
	isDefinitionList := *flags&ast.ListTypeDefinition != 0
	itemIndent, _ := listIndent(data, 3)

	var (
		bulletChar byte = '*'
		delimiter  byte = '.'
	)
	i := uliPrefix(data)
	if i == 0 {
		i = oliPrefix(data)
		if i > 0 {
			delimiter = data[i-2]
		}
	} else {
		bulletChar = data[i-2]
	}
	if i == 0 && p.extensions&DefinitionLists != 0 {
		i = dliPrefix(data)
		// reset definition term flag
		if i > 0 {
			*flags &= ^ast.ListTypeTerm
		}
	}
	if i == 0 {
		// if in definition list, set term flag and continue
		if isDefinitionList {
			*flags |= ast.ListTypeTerm
		} else {
			return 0
		}
	}

	// skip leading whitespace on first line
	i = textutil.SkipChar(data, i, ' ')

	// find the end of the line
	line := i
	i = lineEnd(data, i)
	// the column of the content, past a tab after the marker
	lineCol := 0
	for _, c := range data[:line] {
		if c == '\t' {
			lineCol += 4 - lineCol%4
		} else {
			lineCol++
		}
	}

	// get working buffer
	var raw bytes.Buffer

	// track fenced code blocks inside list items so that lines within
	// the fence are gathered verbatim (not misinterpreted as list items)
	fenceMarker := ""
	// the columns before the opening fence, which the lines inside it lose
	fenceIndent := 0
	// the columns of the markers of nested items between those and the fence,
	// by which the closing line can be indented more
	fenceNest := 0
	// parseBlocks is set when the content must be parsed as blocks, even if
	// the list is tight. Inline parsing turns a ``` fence into code, but it
	// leaves a ~~~ fence, a heading, a block quote and a nested item's fence
	// as text.
	parseBlocks := false
	// A term of a definition list is a single line, so it has no fence.
	trackFences := p.extensions&FencedCode != 0 && *flags&ast.ListTypeTerm == 0
	// the first line can start a fence, a heading or a block quote after the
	// markers of nested items
	first := data[line:i]
	rest, nestCols, firstNestCols := nestedItemPrefixes(first, lineCol)
	nested := len(rest) < len(first)
	if trackFences {
		if _, marker := isFenceLine(rest, nil, ""); marker != "" {
			fenceMarker, fenceIndent, fenceNest = marker, lineCol, nestCols
			parseBlocks = marker[0] == '~' || nested
		}
	}
	// a nested list or a horizontal rule on the first line, as in "- - a"
	nested = nested && *flags&ast.ListTypeTerm == 0
	if nested || len(first) > 0 && isHRule(first) {
		parseBlocks = true
	}
	if len(rest) > 0 && (p.isPrefixHeading(rest) || p.isPrefixSpecialHeading(rest)) {
		parseBlocks = true
	}
	// track an active block quote started on the first line of this item (or of
	// a nested item on a later line) so its continuation lines keep the columns
	// needed by any nested items
	quoteActive := false
	quoteIndent, quoteNest, quoteMinIndent := 0, 0, 0
	if *flags&ast.ListTypeTerm == 0 && quotePrefix(rest) > 0 {
		quoteActive = true
		quoteIndent, quoteNest, quoteMinIndent = lineCol, nestCols, min(lineCol, 4)
		parseBlocks = true
	}
	// the column where the content of the item starts
	contentIndent := min(lineCol, 4)

	// put the first line into the working buffer
	raw.Write(data[line:i])
	line = i

	// process the following lines
	containsBlankLine := false
	sublist := 0

gatherlines:
	for line < len(data) {
		// if it is an empty line, guess that it is part of this item
		// and move on to the next line
		var blank bool
		if i, blank = nextGatheredLine(data, line, i, &containsBlankLine); blank {
			quoteActive = false
			line = i
			continue
		}

		// calculate the indentation
		indent, indentIndex := listIndent(data[line:i], 4)

		chunk := data[line+indentIndex : i]

		opensFence := false
		if trackFences {
			verbatim, endList := trackListFence(data[line:i], chunk, indent, fenceIndent+fenceNest, &fenceMarker)
			if endList {
				*flags |= ast.ListItemEndOfList
				break gatherlines
			}
			if verbatim {
				if containsBlankLine {
					containsBlankLine = false
					raw.WriteByte('\n')
				}
				// the lines in the fence lose only the columns before it. So
				// does the closing line, unless that leaves it indented too
				// much to close the fence.
				pad, rest := stripColumns(data[line:i], fenceIndent)
				if fenceMarker != "" || pad+textutil.SkipChar(rest, 0, ' ') <= 3+fenceNest {
					raw.WriteString(strings.Repeat(" ", pad))
					chunk = rest
				}
				raw.Write(chunk)
				line = i
				continue
			}
			fenceIndent, fenceNest = indent, 0
			opensFence = fenceMarker != ""
			if opensFence && sublist == 0 && fenceMarker[0] == '~' {
				parseBlocks = true
			}
		}

		definitionItem := p.extensions&DefinitionLists != 0 && dliPrefix(chunk) > 0
		// evaluate how this line fits in
		switch {
		// is this a nested list item?
		case isListItemLine(chunk) || definitionItem || (nested && isNestedListLine(data[line:i], chunk, lineCol, nestCols)):

			// the columns before chunk
			chunkIndent := indent
			if nested && !definitionItem {
				// the nested list started on the first line, so its items line
				// up with the content of that line
				chunkIndent, chunk = stripListIndent(data[line:i], lineCol)
				// not indented to the content of the first nested item, so it
				// is the next item and not a child
				if n := textutil.SkipChar(chunk, 0, ' '); n < firstNestCols {
					chunkIndent += n
					chunk = chunk[n:]
				}
			} else if indentIndex >= 4 && !definitionItem {
				// if indent is 4 or more spaces on unordered or ordered lists
				// we need to add leadingWhiteSpaces + 1 spaces in the beginning of the chunk
				leadingWhiteSpaces := textutil.SkipChar(chunk, 0, ' ')
				chunkIndent = indentIndex - (leadingWhiteSpaces + 1)
				chunk = data[line+chunkIndent : i]
			}

			// to be a nested list, it must be indented more
			// if not, it is either a different kind of list
			// or the next item in the same list
			if indent <= itemIndent {
				if listTypeChanged(chunk, *flags, definitionItem) {
					*flags |= ast.ListItemEndOfList
				} else if containsBlankLine {
					*flags |= ast.ListItemContainsBlock
				}

				break gatherlines
			}

			if containsBlankLine {
				*flags |= ast.ListItemContainsBlock
			}

			// A nested item can start with a fence or a block quote. Its lines
			// must then lose only the columns that its first line loses, as the
			// nested item needs them at its content column.
			quoteActive = false
			if !definitionItem {
				rest, nestCols, _ := nestedItemPrefixes(chunk, chunkIndent)
				if trackFences {
					if _, marker := isFenceLine(rest, nil, ""); marker != "" {
						fenceMarker, fenceIndent, fenceNest = marker, chunkIndent, nestCols
					}
				}
				if quotePrefix(rest) > 0 {
					quoteActive = true
					quoteIndent, quoteNest, quoteMinIndent = chunkIndent, nestCols, min(chunkIndent+nestCols, 4)
				}
			}

			// is this the first item in the nested list? If that began on the
			// first line, it is parsed with the rest of the item.
			if sublist == 0 && !nested {
				sublist = raw.Len()
				// in the case of dliPrefix we are too late and need to search back for the definition item, which
				// should be on the previous line, we then adjust sublist to start there.
				if definitionItem {
					sublist = backUntilChar(raw.Bytes(), raw.Len()-1, '\n')
				}
			}

			// is this a nested prefix heading?
		case p.isPrefixHeading(chunk), p.isPrefixSpecialHeading(chunk):
			// if the heading is not indented, it is not nested in the list
			// and thus ends the list
			if containsBlankLine && indent < 4 {
				*flags |= ast.ListItemEndOfList
				break gatherlines
			}
			*flags |= ast.ListItemContainsBlock

		// the next line of the block quote that the item (or a nested item)
		// starts with. It keeps the columns that any nested items need.
		case quoteActive && indent >= quoteMinIndent && isListQuoteLine(data[line:i], chunk, quoteIndent+quoteNest):
			var pad int
			pad, chunk = stripColumns(data[line:i], quoteIndent)
			raw.WriteString(strings.Repeat(" ", pad))

		case quotePrefix(chunk) > 0 && indent < 4:
			*flags |= ast.ListItemEndOfList
			break gatherlines

		// a fence after an empty line is part of this item if it is
		// indented to its content
		case containsBlankLine && opensFence && indent >= contentIndent:
			raw.WriteByte('\n')
			*flags |= ast.ListItemContainsBlock

		// anything following an empty line is only part
		// of this item if it is indented 4 spaces
		// (regardless of the indentation of the beginning of the item)
		case containsBlankLine && indent < 4:
			if *flags&ast.ListTypeDefinition != 0 && i < len(data)-1 {
				// is the next item still a part of this list? It is if this
				// line is a term: the next line, or the first one after
				// empty lines, is a definition. The term is a single line,
				// as at the start of a list.
				next := i
				for next < len(data)-1 && data[next] == '\n' {
					next++
				}
				if dliPrefix(data[next:]) == 0 {
					*flags |= ast.ListItemEndOfList
				}
			} else {
				*flags |= ast.ListItemEndOfList
			}
			break gatherlines

		// a blank line means this should be parsed as a block
		case containsBlankLine:
			raw.WriteByte('\n')
			*flags |= ast.ListItemContainsBlock
		}

		// if this line was preceded by one or more blanks,
		// re-introduce the blank into the buffer
		if containsBlankLine {
			containsBlankLine = false
			raw.WriteByte('\n')
		}

		// add the line into the working buffer without prefix
		raw.Write(chunk)

		line = i
	}

	rawBytes := raw.Bytes()
	itemEnd := len(rawBytes)
	if sublist > 0 {
		itemEnd = sublist
	}

	listItem := &ast.ListItem{
		ListFlags:  *flags,
		BulletChar: bulletChar,
		Delimiter:  delimiter,
	}
	p.AddBlock(listItem)

	// render the contents of the list item
	if (*flags&ast.ListItemContainsBlock != 0 || parseBlocks) && *flags&ast.ListTypeTerm == 0 {
		p.Block(rawBytes[:itemEnd])
	} else {
		// as in renderParagraph, drop the trailing newline and spaces: there is no
		// next line to break to
		content := bytes.TrimRight(rawBytes[:itemEnd], " \n")
		para := &ast.Paragraph{Container: ast.Container{Content: content}}
		p.addChild(para)
	}
	if sublist > 0 {
		p.Block(rawBytes[sublist:])
	}
	return line
}
