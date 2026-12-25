package parser

import (
	"bytes"
	"strconv"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

type linkType int

const (
	linkNormal linkType = iota
	linkImg
	linkDeferredFootnote
	linkInlineFootnote
	linkCitation
)

func isReferenceStyleLink(data []byte, pos int, t linkType) bool {
	if t == linkDeferredFootnote || t == linkInlineFootnote {
		return false
	}
	return pos < len(data)-1 && data[pos] == '[' && data[pos+1] != '^'
}

func referenceID(data []byte, end int, multiline, trimFootnoteMarker bool) []byte {
	if !multiline {
		start := 1
		if trimFootnoteMarker {
			start++
		}
		return data[start:end]
	}
	var id bytes.Buffer
	for i := 1; i < end; i++ {
		if data[i] != '\n' {
			id.WriteByte(data[i])
		} else if data[i-1] != ' ' {
			id.WriteByte(' ')
		}
	}
	return id.Bytes()
}

func link(p *Parser, data []byte, offset int) (int, ast.Node) {
	// no links allowed inside regular links, footnote, and deferred footnotes
	if p.InsideLink && (offset > 0 && data[offset-1] == '[' || len(data)-1 > offset && data[offset+1] == '^') {
		return 0, nil
	}

	var t linkType
	switch {
	// special case: ![^text] == deferred footnote (that follows something with
	// an exclamation point)
	case p.extensions&Footnotes != 0 && nextByteIs(data, offset, '^'):
		t = linkDeferredFootnote
	// ![alt] == image
	case offset >= 0 && data[offset] == '!':
		t = linkImg
		offset++
	// [@citation], [@-citation], [@?citation], [@!citation]
	case p.extensions&Mmark != 0 && nextByteIs(data, offset, '@'):
		t = linkCitation
	// [text] == regular link
	// ^[text] == inline footnote
	// [^refId] == deferred footnote
	case p.extensions&Footnotes != 0:
		if offset >= 0 && data[offset] == '^' {
			t = linkInlineFootnote
			offset++
		} else if len(data)-1 > offset && data[offset+1] == '^' {
			t = linkDeferredFootnote
		}
	default:
		t = linkNormal
	}

	open := offset
	data = data[offset:]

	if t == linkCitation {
		return citation(p, data, 0)
	}

	var (
		i                               int
		noteID                          int
		title, link, linkID, altContent []byte
	)

	// Match ']' from the Inline() buffer table so a run of unmatched '[' is
	// O(n) instead of O(n²) (GHSA-85vw-wvf9-r522).
	closeAt, nested, found := p.brackets.lookup(open)
	if !found {
		return 0, nil
	}
	txtE := closeAt - open
	if txtE < 1 || txtE >= len(data) {
		return 0, nil
	}
	i = txtE + 1
	var footnoteNode ast.Node

	// skip any amount of whitespace or newline
	// (this is much more lax than original markdown syntax)
	i = textutil.SkipWhile(data, i, IsSpace)

	// `[^1](c)` is a link with the text `^1`, as in CommonMark. `[^1] (c)` and
	// `[^1](a b)` are a footnote and text. `^[x](c)` is a caret and a link,
	// while `^[note](a b)` and `^[note](unclosed` stay an inline footnote.
	inlineDone := false
	if i == txtE+1 && textutil.ByteAt(data, i, '(') && (t == linkInlineFootnote || t == linkDeferredFootnote) {
		if end, l, ti, ok := parseInlineLink(p, data, i); ok && !bytes.ContainsAny(l, " \t\n\r\f\v") {
			if t == linkInlineFootnote {
				return 0, nil
			}
			i, link, title, t, inlineDone = end, l, ti, linkNormal, true
		}
	}

	// inline style link
	switch {
	case inlineDone:
	case (t == linkNormal || t == linkImg) && textutil.ByteAt(data, i, '('):
		var ok bool
		i, link, title, ok = parseInlineLink(p, data, i)
		if !ok {
			return 0, nil
		}

	// reference style link
	case isReferenceStyleLink(data, i, t):
		var id []byte
		altContentConsidered := false

		// look for the id
		i++
		linkB := i
		i = skipUntilChar(data, i, ']')

		if i >= len(data) {
			return 0, nil
		}
		linkE := i

		// find the reference
		if linkB == linkE {
			// Nested [...] cannot match a stored reference label (GHSA-gh59-v2qj-64pw).
			if nested && p.ReferenceOverride == nil {
				return 0, nil
			}
			textHasNl := bytes.IndexByte(data[1:txtE], '\n') >= 0
			id = referenceID(data, txtE, textHasNl, false)
			if !textHasNl {
				altContentConsidered = true
			}
		} else {
			id = data[linkB:linkE]
		}

		// find the reference with matching id
		lr, ok := p.getRef(string(id))
		if !ok || !p.expandRef(lr) {
			return 0, nil
		}

		// keep link and title from reference
		linkID = id
		link = lr.link
		title = lr.title
		if altContentConsidered {
			altContent = lr.text
		}
		i++

	// shortcut reference style link or reference or inline footnote
	default:
		if t == linkInlineFootnote {
			textHasNl := bytes.IndexByte(data[1:txtE], '\n') >= 0
			id := referenceID(data, txtE, textHasNl, false)
			footnoteNode = &ast.ListItem{}
			// create a new reference
			noteID = len(p.notes) + 1

			var fragment []byte
			if len(id) > 0 {
				length := len(id)
				if length > 16 {
					length = 16
				}
				fragment = make([]byte, length)
				copy(fragment, textutil.Slugify(id))
			} else {
				// "footnote-" plus a decimal id fits; AppendInt grows if it does not.
				fragment = make([]byte, len("footnote-"), len("footnote-")+8)
				copy(fragment, "footnote-")
				fragment = strconv.AppendInt(fragment, int64(noteID), 10)
			}

			// Two inline notes with the same text (or the same first
			// 16 slug characters) get different fragments.
			ref := &reference{
				link:  fragment,
				title: id,
			}
			p.addNote(ref, footnoteNode)

			link = ref.link
			title = ref.title
		} else {
			// Nested [...] cannot be a stored reference label (labels end at
			// the first ']'). Skip the newline scan, buffer copy, and map lookup:
			// it cannot match, and doing them for every nested '[' is quadratic
			// (GHSA-85vw-wvf9-r522, GHSA-gh59-v2qj-64pw).
			// Still consult ReferenceOverride, which sees the full inner text.
			if nested && p.ReferenceOverride == nil {
				return 0, nil
			}
			textHasNl := bytes.IndexByte(data[1:txtE], '\n') >= 0
			id := referenceID(data, txtE, textHasNl, t == linkDeferredFootnote)
			if t == linkDeferredFootnote {
				footnoteNode = &ast.ListItem{}
			}
			// find the reference with matching id
			lr, ok := p.getRef(string(id))
			if !ok {
				return 0, nil
			}

			// a footnote's text is rendered once, however often it's used
			if t != linkDeferredFootnote && t != linkInlineFootnote && !p.expandRef(lr) {
				return 0, nil
			}

			// A footnote becomes a note when it is first used. A reference
			// from ReferenceOverride is new for each use, so it is the note
			// of an earlier use with its fragment.
			if t == linkDeferredFootnote && lr.footnote == nil {
				note := p.noteSlugs[string(textutil.Slugify(lr.link))]
				if lr.overridden && note != nil && note.overridden {
					lr = note
				} else {
					p.addNote(lr, footnoteNode)
				}
			}

			// keep link and title from reference
			link = lr.link
			// if inline footnote, title == footnote contents
			title = lr.title
			noteID = lr.noteID
			if len(lr.text) > 0 {
				altContent = lr.text
			}
			if len(linkID) == 0 && noteID == 0 {
				linkID = id
			}
		}

		// rewind the whitespace
		i = txtE + 1
	}

	var uLink []byte
	if (t == linkNormal || t == linkImg) && len(link) > 0 {
		uLink = unescapeURL(link)
	}

	var inlineAttr *ast.Attribute
	if p.extensions&InlineAttributes != 0 && (t == linkNormal || t == linkImg) {
		if attr, n := parseAttributeList(data[i:], false); n > 0 {
			inlineAttr = attr
			i += n
		}
	}

	// call the relevant rendering function
	switch t {
	case linkNormal:
		link := &ast.Link{
			Destination: uLink,
			Title:       unescapeTitle(title),
			DeferredID:  linkID,
		}
		applyAttribute(link, inlineAttr)
		if len(altContent) > 0 {
			ast.AppendChild(link, newTextNode(altContent))
		} else {
			// links cannot contain other links, so turn off link parsing
			// temporarily and recurse
			InsideLink := p.InsideLink
			p.InsideLink = true
			p.Inline(link, data[1:txtE])
			p.InsideLink = InsideLink
		}
		return i, link

	case linkImg:
		image := &ast.Image{
			Destination: uLink,
			Title:       unescapeTitle(title),
		}
		applyAttribute(image, inlineAttr)
		ast.AppendChild(image, newTextNode(data[1:txtE]))
		return i + 1, image

	case linkInlineFootnote, linkDeferredFootnote:
		link := &ast.Link{
			Destination: link,
			Title:       title,
			NoteID:      noteID,
			Footnote:    footnoteNode,
		}
		if t == linkDeferredFootnote {
			link.DeferredID = data[2:txtE]
		}
		if t == linkInlineFootnote {
			i++
		}
		return i, link

	default:
		return 0, nil
	}
}
