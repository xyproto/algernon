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

// trackListFence updates marker and reports whether this line belongs to an
// indented fence or starts an unindented fence that ends the list.
func trackListFence(line []byte, indent int, marker *string) (verbatim, endList bool) {
	if *marker != "" && indent > 0 {
		if _, closing := isFenceLine(line, nil, *marker); closing != "" {
			*marker = ""
		}
		return true, false
	}
	*marker = ""
	_, opening := isFenceLine(line, nil, "")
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

	// get working buffer
	var raw bytes.Buffer

	// track fenced code blocks inside list items so that lines within
	// the fence are gathered verbatim (not misinterpreted as list items)
	fenceMarker := ""
	// the columns before the opening fence, which the lines inside it lose
	fenceIndent := 0
	// The item has a ~~~ fence before any sublist, so its content must be
	// parsed as blocks even if the list is tight. Inline parsing turns only
	// a ``` fence into code.
	hasTildeFence := false
	// an item can start with a fence, which then starts after the marker
	if !isDefinitionList && p.extensions&FencedCode != 0 {
		if _, marker := isFenceLine(data[line:i], nil, ""); marker != "" {
			fenceMarker, fenceIndent = marker, line
			hasTildeFence = marker[0] == '~'
		}
	}
	// the column where the content of the item starts
	contentIndent := min(line, 4)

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
			line = i
			continue
		}

		// calculate the indentation
		indent, indentIndex := listIndent(data[line:i], 4)

		chunk := data[line+indentIndex : i]

		opensFence := false
		if !isDefinitionList && p.extensions&FencedCode != 0 {
			verbatim, endList := trackListFence(chunk, indent, &fenceMarker)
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
				if fenceMarker != "" || pad+textutil.SkipChar(rest, 0, ' ') <= 3 {
					raw.WriteString(strings.Repeat(" ", pad))
					chunk = rest
				}
				raw.Write(chunk)
				line = i
				continue
			}
			fenceIndent = indent
			opensFence = fenceMarker != ""
			if opensFence && sublist == 0 && fenceMarker[0] == '~' {
				hasTildeFence = true
			}
		}

		definitionItem := p.extensions&DefinitionLists != 0 && dliPrefix(chunk) > 0
		// evaluate how this line fits in
		switch {
		// is this a nested list item?
		case (uliPrefix(chunk) > 0 && !isHRule(chunk)) || oliPrefix(chunk) > 0 || definitionItem:

			// the columns before chunk
			chunkIndent := indent
			// if indent is 4 or more spaces on unordered or ordered lists
			// we need to add leadingWhiteSpaces + 1 spaces in the beginning of the chunk
			if indentIndex >= 4 && !definitionItem {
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

			// A nested item can start with a fence. Its lines must then lose
			// only the columns that its first line loses, as the nested item
			// needs them at its content column.
			if !isDefinitionList && !definitionItem && p.extensions&FencedCode != 0 {
				prefix := uliPrefix(chunk)
				if prefix == 0 {
					prefix = oliPrefix(chunk)
				}
				if _, marker := isFenceLine(chunk[prefix:], nil, ""); marker != "" {
					fenceMarker, fenceIndent = marker, chunkIndent
				}
			}

			// is this the first item in the nested list?
			if sublist == 0 {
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
				// is the next item still a part of this list?
				next := skipUntilChar(data, i, '\n')
				for next < len(data)-1 && data[next] == '\n' {
					next++
				}
				if i < len(data)-1 && data[i] != ':' && next < len(data)-1 && data[next] != ':' {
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
	if (*flags&ast.ListItemContainsBlock != 0 || hasTildeFence) && *flags&ast.ListTypeTerm == 0 {
		p.Block(rawBytes[:itemEnd])
	} else {
		para := &ast.Paragraph{Container: ast.Container{Content: rawBytes[:itemEnd]}}
		p.addChild(para)
	}
	if sublist > 0 {
		p.Block(rawBytes[sublist:])
	}
	return line
}
