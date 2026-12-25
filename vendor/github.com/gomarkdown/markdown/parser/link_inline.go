package parser

import "github.com/gomarkdown/markdown/internal/textutil"

// parseInlineLink parses the parenthesized destination and optional title
// following link text. open is the index of the opening parenthesis.
func parseInlineLink(p *Parser, data []byte, open int) (end int, destination, title []byte, ok bool) {
	i := textutil.SkipWhile(data, open+1, IsSpace)
	destinationStart := i
	// the ')' that ends a title in parentheses and the one that ends the link
	titleClose, linkClose := 0, 0

	for i < len(data) {
		char := data[i]
		switch {
		case char == '\\':
			i += 2
		case char == '(' && i > destinationStart && IsSpace(data[i-1]):
			// a title in parentheses, if only the ')' of the link follows it
			if titleClose, linkClose = parenTitle(data, i); linkClose > 0 {
				goto destinationEnd
			}
			fallthrough
		case char == '(':
			// A nested destination must itself be balanced. Jumping over it via
			// the shared delimiter table avoids rescanning an unclosed suffix
			// from every link opener.
			closeAt, _, found := lookupDelimiter(&p.parens, data, i, '(', ')')
			if !found {
				return 0, nil, nil, false
			}
			i = closeAt + 1
		case char == ')':
			goto destinationEnd
		case (char == '\'' || char == '"') && i > destinationStart && IsSpace(data[i-1]):
			goto destinationEnd
		default:
			i++
		}
	}
	return 0, nil, nil, false

destinationEnd:
	destinationEnd := i
	if linkClose > 0 {
		if titleClose > i+1 {
			title = data[i+1 : titleClose]
		}
		i = linkClose
	} else if data[i] == '\'' || data[i] == '"' {
		delimiter := data[i]
		titleStart := i + 1
		quoteEnd, found := p.linkStops.next(data, titleStart, delimiter)
		if !found {
			return 0, nil, nil, false
		}
		i, found = p.linkStops.next(data, quoteEnd+1, ')')
		if !found {
			return 0, nil, nil, false
		}
		end := i - 1
		for end > titleStart && IsSpace(data[end]) {
			end--
		}
		if data[end] == delimiter {
			if end > titleStart {
				title = data[titleStart:end]
			}
		} else {
			destinationEnd = i
		}
	}

	for destinationEnd > destinationStart && IsSpace(data[destinationEnd-1]) {
		destinationEnd--
	}
	// <> around the destination are removed together, so a lone < or an
	// escaped > stays part of it
	if destinationEnd-destinationStart >= 2 && data[destinationStart] == '<' &&
		data[destinationEnd-1] == '>' && !isEscape(data, destinationEnd-1) {
		destinationStart++
		destinationEnd--
	}
	if destinationEnd > destinationStart {
		destination = data[destinationStart:destinationEnd]
	}
	return i + 1, destination, title, true
}

// parenTitle returns the index of the ')' that closes the title in parentheses
// at data[open] and of the ')' after it that closes the link, with only spaces
// between them. As in CommonMark, the title can't have an unescaped '('. It
// returns 0, 0 if there is no such title.
func parenTitle(data []byte, open int) (titleClose, linkClose int) {
	for i := open + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '(':
			return 0, 0
		case ')':
			if end := textutil.SkipWhile(data, i+1, IsSpace); textutil.ByteAt(data, end, ')') {
				return i, end
			}
			return 0, 0
		}
	}
	return 0, 0
}
