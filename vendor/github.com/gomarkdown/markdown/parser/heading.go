package parser

import (
	"bytes"
	"strconv"
	"unicode"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// sanitizeHeadingID returns a sanitized anchor name for the given text.
// Taken from https://github.com/shurcooL/sanitized_anchor_name/blob/master/main.go#L14:1
func sanitizeHeadingID(text string) string {
	var anchorName []rune
	var futureDash = false
	for _, r := range text {
		// Combining marks are kept (as GitHub does): dropping them corrupts
		// scripts that write vowels as marks, e.g. Hindi, Thai or Arabic.
		// Zero-width (non-)joiners shape letters inside a word, so they are
		// dropped (as GitHub does) instead of splitting the word with a dash.
		switch {
		case r == '\u200c' || r == '\u200d':
			// skip
		case isHeadingIDChar(r):
			if futureDash && len(anchorName) > 0 {
				anchorName = append(anchorName, '-')
			}
			futureDash = false
			anchorName = append(anchorName, unicode.ToLower(r))
		default:
			futureDash = true
		}
	}
	if len(anchorName) == 0 {
		return "empty"
	}
	return string(anchorName)
}

// isPrefixHeading returns true if data starts with a # heading.
// Note: this function and many that it calls assume that
// the input buffer ends with a newline.
func (p *Parser) isPrefixHeading(data []byte) bool {
	if len(data) > 0 && data[0] != '#' {
		return false
	}

	if p.extensions&SpaceHeadings != 0 {
		level := textutil.SkipCharN(data, 0, '#', 6)
		if level == len(data) || data[level] != ' ' && data[level] != '\t' {
			return false
		}
	}
	return true
}

// findBraceID finds a {#id} in data[from:end]. It returns the index j of the
// last "{#", or end-1 when there is none, and the index k of the first '}'
// after j, or end when there is none. The last "{#" is used because an id
// ends the line, and the text before it may contain "{#" too.
func findBraceID(data []byte, from, end int) (j, k int) {
	j = bytes.LastIndex(data[from:end], []byte("{#"))
	if j < 0 {
		return end - 1, end
	}
	j += from
	for k = j + 1; k < end && data[k] != '}'; k++ {
	}
	return j, k
}

// isHeadingIDTrailer reports whether data, the part of a heading line after
// a {#id}, contains only whitespace and closing '#' markers.
func isHeadingIDTrailer(data []byte) bool {
	for _, c := range data {
		if !IsSpace(c) && c != '#' {
			return false
		}
	}
	return true
}

// parseHeadingContent extracts the text range and optional {#id} for a heading
// whose content starts at i and whose line ends just before the newline at end.
// It returns the heading id ("" if none) and the index where the heading text
// ends (after trimming a trailing {#id}, any closing '#' markers, and spaces
// and tabs).
func (p *Parser) parseHeadingContent(data []byte, i, end int) (id string, contentEnd int) {
	end = backHSpace(data, i, end)
	if p.extensions&HeadingIDs != 0 {
		j, k := findBraceID(data, i, end)
		// Extract the heading id only when the {#id} ends the heading,
		// allowing trailing spaces and closing '#' markers after it.
		// A {#...} followed by other text is part of the heading text;
		// treating it as an id would drop the rest of the line from the
		// heading and reparse it as a separate block.
		if j < end && k < end && isHeadingIDTrailer(data[k+1:end]) {
			id = string(data[j+2 : k])
			end = backHSpace(data, i, j)
		}
	}
	// strip trailing closing '#' markers and the spaces before them
	textEnd := end
	for end > i && data[end-1] == '#' {
		if isEscape(data, end-1) {
			break
		}
		end--
	}
	// with SpaceHeadings a space comes before the closing '#' markers too,
	// so that "## C#" keeps its '#'
	if p.extensions&SpaceHeadings != 0 && end > i && !IsSpace(data[end-1]) {
		end = textEnd
	}
	return id, backHSpace(data, i, end)
}

// backHSpace returns end moved back over the spaces and tabs before it, but
// not before i.
func backHSpace(data []byte, i, end int) int {
	for end > i && (data[end-1] == ' ' || data[end-1] == '\t') {
		end--
	}
	return end
}

// setHeadingID assigns block's id, auto-generating one from text when id is
// empty and AutoHeadingIDs is enabled (recording it for later uniquification).
func (p *Parser) setHeadingID(block *ast.Heading, id string, text []byte) {
	block.HeadingID = id
	if id == "" && p.extensions&AutoHeadingIDs != 0 {
		p.autoHeadingID(block, text)
	}
}

// autoHeadingID sets block's id from text and records the heading so that
// its id is made unique after parsing.
func (p *Parser) autoHeadingID(block *ast.Heading, text []byte) {
	block.HeadingID = sanitizeHeadingID(string(text))
	p.allHeadingsWithAutoID = append(p.allHeadingsWithAutoID, block)
}

// isHeadingIDChar reports whether r is kept in a heading id.
func isHeadingIDChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

// setTextHeadingIDs makes the automatic id of a heading with a link, an image
// or inline HTML come from the text of the heading, as the ids of other
// headings do. The id was made from the markup before the inline parse, so a
// link target, a reference label or a tag became part of it. A footnote
// reference contributes its number. A heading with no text keeps its id.
func (p *Parser) setTextHeadingIDs() {
	for _, h := range p.allHeadingsWithAutoID {
		var text []byte
		markup := false
		ast.WalkFunc(h, func(node ast.Node, entering bool) ast.WalkStatus {
			if !entering {
				return ast.GoToNext
			}
			switch n := node.(type) {
			case *ast.Link:
				if n.NoteID > 0 {
					text = strconv.AppendInt(append(text, ' '), int64(n.NoteID), 10)
					return ast.SkipChildren
				}
				markup = true
			case *ast.Image:
				markup = true
			case *ast.HTMLSpan:
				// "<10 km/h>" is not a tag and the page shows it: it is text
				if lit := n.Literal; len(lit) > 1 && (lit[1] == '/' || lit[1] == '!' || lit[1] == '?' || IsLetter(lit[1])) {
					markup = true
				} else {
					text = append(text, lit...)
				}
			case *ast.Text, *ast.Code, *ast.Subscript, *ast.Superscript, *ast.Math:
				text = append(text, node.AsLeaf().Literal...)
			case *ast.Softbreak, *ast.Hardbreak, *ast.NonBlockingSpace:
				text = append(text, ' ')
			case *ast.Citation:
				for _, dest := range n.Destination {
					text = append(append(text, ' '), dest...)
				}
			case *ast.CrossReference:
				text = append(append(text, ' '), n.Destination...)
			case *ast.Callout:
				text = append(append(text, ' '), n.ID...)
			}
			return ast.GoToNext
		})
		// sanitizeHeadingID returns "empty" for text with no letter, number or mark
		if markup && bytes.IndexFunc(text, isHeadingIDChar) >= 0 {
			h.HeadingID = sanitizeHeadingID(string(text))
		}
	}
}

func (p *Parser) prefixHeading(data []byte) int {
	level := textutil.SkipCharN(data, 0, '#', 6)
	i := skipHSpace(data, level)
	end := skipUntilChar(data, i, '\n')
	id, textEnd := p.parseHeadingContent(data, i, end)
	if textEnd > i {
		block := &ast.Heading{
			Container: ast.Container{Content: data[i:textEnd]},
			Level:     level,
		}
		p.setHeadingID(block, id, data[i:textEnd])
		p.AddBlock(block)
	}
	return end
}

func (p *Parser) isPrefixSpecialHeading(data []byte) bool {
	if p.extensions&Mmark == 0 {
		return false
	}
	if len(data) < 4 {
		return false
	}
	if data[0] != '.' {
		return false
	}
	if data[1] != '#' {
		return false
	}
	if data[2] == '#' { // levels aren't supported, so reject this
		return false
	}

	if p.extensions&SpaceHeadings != 0 {
		if data[2] != ' ' && data[2] != '\t' {
			return false
		}
	}
	return true
}

func (p *Parser) prefixSpecialHeading(data []byte) int {
	i := skipHSpace(data, 2) // ".#" skipped
	end := skipUntilChar(data, i, '\n')
	id, textEnd := p.parseHeadingContent(data, i, end)
	if textEnd > i {
		// Content only, same as other headings. Literal would be written again
		// on top of the inlines parsed from Content.
		block := &ast.Heading{
			Container: ast.Container{Content: data[i:textEnd]},
			IsSpecial: true,
			Level:     1,
		}
		p.setHeadingID(block, id, data[i:textEnd])
		p.AddBlock(block)
	}
	return end
}

func isUnderlinedHeading(data []byte) int {
	marker := data[0]
	if marker != '=' && marker != '-' {
		return 0
	}
	i := textutil.SkipChar(data, 1, marker)
	i = textutil.SkipChar(data, i, ' ')
	if i == len(data) || data[i] == '\n' {
		if marker == '=' {
			return 1
		}
		return 2
	}
	return 0
}

func (p *Parser) titleBlock(data []byte) int {
	if data[0] != '%' {
		return 0
	}
	// The block is the lines that start with %. Find its end without splitting
	// the rest of the document into lines, which made a run of title blocks
	// quadratic.
	end := 0
	for start := 0; textutil.ByteAt(data, start, '%'); {
		nl := bytes.IndexByte(data[start:], '\n')
		if nl < 0 {
			// the last line has no newline, so it's not a title block
			return 0
		}
		end = start + nl
		start = end + 1
	}

	data = data[:end]
	consumed := len(data)
	data = bytes.TrimPrefix(data, []byte("% "))
	data = bytes.Replace(data, []byte("\n% "), []byte("\n"), -1)
	block := &ast.Heading{
		Level:        1,
		IsTitleblock: true,
	}
	block.Content = data
	p.AddBlock(block)

	return consumed
}

func isHRule(data []byte) bool {
	i := textutil.SkipCharN(data, 0, ' ', 3)

	// look at the hrule char
	if data[i] != '*' && data[i] != '-' && data[i] != '_' {
		return false
	}
	c := data[i]

	// the whole line must be the char or whitespace
	n := 0
	for i < len(data) && data[i] != '\n' {
		switch {
		case data[i] == c:
			n++
		case data[i] != ' ':
			return false
		}
		i++
	}

	return n >= 3
}
