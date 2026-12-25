/*
Package parser implements a parser for markdown text that generates an AST (abstract syntax tree).
*/
package parser

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

// Parser is a type that holds extensions and the runtime state used by
// Parse. You cannot use it directly; construct it with New.
type Parser struct {

	// ReferenceOverride is an optional function callback that is called every
	// time a reference is resolved. It can be set before starting parsing.
	//
	// In Markdown, the link reference syntax can be made to resolve a link to
	// a reference instead of an inline URL, in one of the following ways:
	//
	//  * [link text][refid]
	//  * [refid][]
	//
	// Usually, the refid is defined at the bottom of the Markdown document. If
	// this override function is provided, the refid is passed to the override
	// function first, before consulting the defined refids at the bottom. If
	// the override function indicates an override did not occur, the refids at
	// the bottom will be used to fill in the link details.
	ReferenceOverride ReferenceOverrideFunc

	// IsSafeURLOverride allows overriding the default URL matcher. URL is
	// safe if the overriding function returns true. Can be used to extend
	// the default list of safe URLs.
	IsSafeURLOverride func(url []byte) bool

	Opts Options

	// after parsing, this is AST root of parsed markdown text
	Doc ast.Node

	extensions Extensions

	refs map[string]*reference
	// noteSlugs holds the footnotes by the slug of their fragment, which
	// is the id the HTML renderer gives them.
	noteSlugs map[string]*reference
	// noteSuffixes holds the next suffix to try for a slug that is taken,
	// so many notes with the same slug don't try every suffix again.
	noteSuffixes   map[string]int
	inlineCallback [256]InlineParser
	nesting        int
	maxNesting     int
	InsideLink     bool
	indexCnt       int // incremented after every index

	// Footnotes need to be ordered as well as available to quickly check for
	// presence. If a ref is also a footnote, it's stored both in refs and here
	// in notes. Slice is nil if footnotes not enabled.
	notes []*reference

	tip                  ast.Node // = doc
	oldTip               ast.Node
	lastMatchedContainer ast.Node // = doc
	allClosed            bool

	// Attributes are attached to block level elements.
	attr *ast.Attribute

	// codeSpans remembers where the backtick run under the inline cursor
	// closes, so retrying it from each of its bytes does not rescan the
	// rest of the input each time.
	codeSpans codeSpanCache

	// spaces remembers the space run under the inline cursor, since the
	// line-break callback fires for every space in it.
	spaces runCache

	// angles remembers the last '<' before the inline cursor, which the
	// autolink callback needs for every URL it considers.
	angles lastByteCache

	// lastAnchor remembers the anchorRe match result for the last '<'
	// checked by autoLink, so unclosed anchor tags are scanned once.
	lastAnchor anchorCache

	// nextGt and nextCommentEnd remember where the next '>' and "-->" lie,
	// so a '<' that nothing closes does not scan to the end of the buffer.
	nextGt         nextMatchCache
	nextCommentEnd nextMatchCache

	// htmlCloseMisses remembers, per buffer and tag, the longest tail known
	// to hold no closing tag, so unclosed HTML blocks do not rescan it.
	htmlCloseMisses map[htmlCloseKey]int

	// pendingRefDef is a reference definition detected at the start of a
	// paragraph line. It is added after the preceding paragraph so source
	// order is preserved.
	pendingRefDef *ast.ReferenceDefinition

	includeStack *incStack

	// collect headings where we auto-generated id so that we can
	// ensure they are unique at the end
	allHeadingsWithAutoID []*ast.Heading

	didParse bool

	// Lazy container continuation lines cannot become setext underlines.
	commonMarkLazyLines map[*byte]bool

	// commonMarkExtensions are the extensions that apply in CommonMark mode,
	// and commonMarkHooks is set when Opts.ParserHook runs in it; both are
	// set by NewCommonMarkWithExtensions.
	commonMarkExtensions Extensions
	commonMarkHooks      bool

	// Matching ']' for each '[' in the current Inline() buffer.
	brackets bracketTable
	// Citation brackets preserve Mmark's immediate-backslash escape rule.
	citationBrackets delimiterTable
	// Matching ')' for each '(' in the current Inline() buffer.
	parens delimiterTable
	// Unescaped quote and ')' positions used while parsing inline links.
	linkStops byteIndex
	// Plain parenthesis matching for Mmark index syntax, whose grammar does not
	// treat quoted content specially.
	plainParens delimiterTable

	// Line-oriented indexes for the current Block() buffer.
	blockIndex blockIndex

	// inputSize is the size of the document being parsed, which sets
	// expansionLimit.
	inputSize int
	// refExpansion is how many bytes of destinations and titles references
	// have expanded to, and paddedCells how many empty cells were added to
	// table rows with too few cells.
	refExpansion int
	paddedCells  int
}

// minExpansionLimit is the smallest expansionLimit.
const minExpansionLimit = 100 * 1024

// expansionLimit bounds how much output short input can add: a short
// reference to a long destination used many times, or many table rows with
// one cell under a header with many columns, would otherwise make the output
// quadratic in the size of the document. Like cmark and cmark-gfm, it's the
// size of the document or 100KB, whichever is larger.
func (p *Parser) expansionLimit() int {
	return max(p.inputSize, minExpansionLimit)
}

// expandRef reports whether a link can use ref, which is not the case when
// references have expanded to more than expansionLimit. References from
// ReferenceOverride don't count.
func (p *Parser) expandRef(ref *reference) bool {
	if ref.overridden {
		return true
	}
	size := len(ref.link) + len(ref.title)
	if p.refExpansion+size > p.expansionLimit() {
		return false
	}
	p.refExpansion += size
	return true
}

func (p *Parser) getRef(refid string) (ref *reference, found bool) {
	if p.ReferenceOverride != nil {
		r, overridden := p.ReferenceOverride(refid)
		if overridden {
			if r == nil {
				return nil, false
			}
			return &reference{
				link:       []byte(r.Link),
				title:      []byte(r.Title),
				text:       []byte(r.Text),
				overridden: true}, true
		}
	}
	// refs are case insensitive
	if p.Opts.Flags&CommonMark != 0 {
		ref, found = p.refs[commonMarkLabel([]byte(refid))]
	} else {
		ref, found = p.refs[strings.ToLower(refid)]
	}
	return ref, found
}

// addNote makes ref the next footnote. If another footnote has the slug of
// its fragment, the fragment gets a suffix (-2, -3, ...), so the notes don't
// share an id.
func (p *Parser) addNote(ref *reference, footnote ast.Node) {
	slug := string(textutil.Slugify(ref.link))
	if _, taken := p.noteSlugs[slug]; taken {
		base := slug
		n := max(p.noteSuffixes[base], 2)
		for {
			slug = base + "-" + strconv.Itoa(n)
			n++
			if _, taken := p.noteSlugs[slug]; !taken {
				break
			}
		}
		textutil.MapSet(&p.noteSuffixes, base, n)
		ref.link = []byte(slug)
	}
	ref.noteID = len(p.notes) + 1
	ref.footnote = footnote
	p.notes = append(p.notes, ref)
	p.noteSlugs[slug] = ref
}

func (p *Parser) Finalize(block ast.Node) {
	p.tip = block.GetParent()
}

func (p *Parser) addChild(node ast.Node) ast.Node {
	for !canNodeContain(p.tip, node) {
		p.Finalize(p.tip)
	}
	ast.AppendChild(p.tip, node)
	p.tip = node
	return node
}

func canNodeContain(n ast.Node, v ast.Node) bool {
	_, vIsListItem := v.(*ast.ListItem)
	switch n.(type) {
	case *ast.List:
		return vIsListItem
	case *ast.Document, *ast.BlockQuote, *ast.Aside, *ast.ListItem, *ast.CaptionFigure:
		return !vIsListItem
	case *ast.Table:
		switch v.(type) {
		case *ast.TableHeader, *ast.TableBody, *ast.TableFooter:
			return true
		default:
			return false
		}
	case *ast.TableHeader, *ast.TableBody, *ast.TableFooter:
		_, ok := v.(*ast.TableRow)
		return ok
	case *ast.TableRow:
		_, ok := v.(*ast.TableCell)
		return ok
	case *ast.Paragraph, *ast.Heading, *ast.MathBlock, *ast.TableCell, *ast.Caption,
		*ast.DocumentMatter, *ast.Emph, *ast.Strong, *ast.Del, *ast.Link, *ast.Image,
		*ast.CrossReference, *ast.Citation, *ast.Index, *ast.Footnotes,
		*ast.HorizontalRule, *ast.Math, *ast.Text, *ast.HTMLBlock, *ast.CodeBlock,
		*ast.Softbreak, *ast.Hardbreak, *ast.NonBlockingSpace, *ast.Code, *ast.HTMLSpan,
		*ast.Callout, *ast.Subscript, *ast.Superscript, *ast.ReferenceDefinition:
		return false
	}
	if o, ok := n.(ast.CanContain); ok {
		return o.CanContain(v)
	}
	// Custom container nodes (not in package ast) default to true.
	return n.AsLeaf() == nil
}

func (p *Parser) closeUnmatchedBlocks() {
	if p.allClosed {
		return
	}
	for p.oldTip != p.lastMatchedContainer {
		parent := p.oldTip.GetParent()
		p.Finalize(p.oldTip)
		p.oldTip = parent
	}
	p.allClosed = true
}

// Reference represents the details of a link.
// See Parser.ReferenceOverride for how it's used.
type Reference struct {
	// Link is usually the URL the reference points to.
	Link string
	// Title is the alternate text describing the link in more detail.
	Title string
	// Text is the optional text to override the ref with if the syntax used was
	// [refid][]
	Text string
}

// Parse generates AST (abstract syntax tree) representing markdown document.
//
// The result is a root of the tree whose underlying type is *ast.Document
//
// You can then convert AST to html using html.Renderer, to some other format
// using a custom renderer or transform the tree.
//
// Parse can be called only once on a Parser and panics if called again.
// Create a new Parser for each document. Inline and Block can be called
// any number of times, for example from parser hooks.
//
// Parsing takes time linear in the size of input, and limits keep the tree
// from growing much faster than input for documents that aren't trusted:
// blocks and inline content are nested at most 64 levels deep, references
// stop being resolved once they have expanded to more destination and title
// bytes than the size of input or 100KB, whichever is larger, and table rows
// stop being padded with empty cells after as many cells. Footnotes and
// references from ReferenceOverride don't count toward the limit.
func (p *Parser) Parse(input []byte) ast.Node {
	if p.didParse {
		panic("Parser is not reusable. Must create new Parser for each Parse() call.")
	}
	p.didParse = true
	p.inputSize = len(input)

	if p.Opts.Flags&CommonMark != 0 {
		p.Doc.(*ast.Document).CommonMark = true
		// like cmark and commonmark.js, a byte order mark isn't content
		input = bytes.TrimPrefix(input, []byte("\ufeff"))
		if bytes.IndexByte(input, 0) >= 0 {
			input = bytes.ReplaceAll(input, []byte{0}, []byte("\ufffd"))
		}
		defer func() { p.commonMarkLazyLines = nil }()
	}

	// the code only works with Unix (LF) newlines, so to make life easy for
	// callers, normalize newlines
	input = NormalizeNewlines(input)

	p.Block(input)
	// Walk the tree and finish up unfinished blocks
	for p.tip != nil {
		p.Finalize(p.tip)
	}
	// Walk the tree again and process inline markdown in each block.
	p.parseInlineContainers(p.Doc)

	if p.Opts.Flags&SkipFootnoteList == 0 {
		p.parseRefsToAST()
	}

	p.setTextHeadingIDs()

	// A non-empty block-attribute id replaces the generated heading id and
	// occupies an auto-id slot. An empty {#} does not.
	heads := p.allHeadingsWithAutoID
	if p.extensions&Attributes != 0 {
		inSlot := map[*ast.Heading]bool{}
		for _, h := range p.allHeadingsWithAutoID {
			inSlot[h] = true
		}
		var ordered []*ast.Heading
		ast.WalkFunc(p.Doc, func(node ast.Node, entering bool) ast.WalkStatus {
			h, ok := node.(*ast.Heading)
			if !ok || !entering {
				return ast.GoToNext
			}
			if h.Attribute != nil {
				if len(h.Attribute.ID) > 0 {
					h.HeadingID = string(h.Attribute.ID)
					h.Attribute.ID = nil
					inSlot[h] = true
				} else if h.Attribute.ID != nil {
					h.Attribute.ID = nil
				}
			}
			if inSlot[h] {
				ordered = append(ordered, h)
			}
			return ast.GoToNext
		})
		heads = ordered
	}

	// ensure HeadingIDs generated with AutoHeadingIDs are unique
	// this is delayed here (as opposed to done when we create the id)
	// so that we can preserve more original ids when there are conflicts
	taken := map[string]bool{}
	nextSuffix := map[string]int{}
	for _, h := range heads {
		base := h.HeadingID
		if base == "" {
			continue
		}
		id := base
		n := nextSuffix[base]
		if n == 0 {
			n = 1
		}
		for taken[id] {
			id = base + "-" + strconv.Itoa(n)
			n++
		}
		nextSuffix[base] = n
		h.HeadingID = id
		taken[id] = true
	}

	return p.Doc
}

func (p *Parser) parseRefsToAST() {
	if p.extensions&Footnotes == 0 || len(p.notes) == 0 {
		return
	}
	p.tip = p.Doc
	list := &ast.List{
		IsFootnotesList: true,
		ListFlags:       ast.ListTypeOrdered,
	}
	p.AddBlock(&ast.Footnotes{})
	p.AddBlock(list)
	flags := ast.ListItemBeginningOfList
	// The text of a footnote can refer to more footnotes, which are then
	// appended to p.notes, so repeat this for them. The blocks of all the
	// footnotes come before their text, as a block can define a reference.
	for done := 0; done < len(p.notes); {
		notes := p.notes[done:]
		done = len(p.notes)
		for _, ref := range notes {
			p.addChild(ref.footnote)
			item := ref.footnote.(*ast.ListItem)
			item.ListFlags = flags | ast.ListTypeOrdered
			item.RefLink = ref.link
			if ref.hasBlock {
				flags |= ast.ListItemContainsBlock
				p.Block(ref.title)
			}
			flags &^= ast.ListItemBeginningOfList | ast.ListItemContainsBlock
		}
		for _, ref := range notes {
			if ref.hasBlock {
				p.parseInlineContainers(ref.footnote)
			} else {
				p.Inline(ref.footnote, bytes.TrimRight(ref.title, " \n"))
			}
		}
	}
	above := list.Parent
	p.tip = above
}

func (p *Parser) parseInlineContainers(root ast.Node) {
	ast.WalkFunc(root, func(node ast.Node, entering bool) ast.WalkStatus {
		switch node.(type) {
		case *ast.Paragraph, *ast.Heading, *ast.TableCell:
		default:
			return ast.GoToNext
		}
		container := node.AsContainer()
		p.Inline(node, container.Content)
		container.Content = nil
		return ast.GoToNext
	})
}
