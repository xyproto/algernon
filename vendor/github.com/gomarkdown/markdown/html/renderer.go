package html

import (
	"bytes"
	"fmt"
	"io"
	"strconv"

	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/internal/textutil"
)

func (r *Renderer) OutTag(w io.Writer, name string, attrs []string) {
	r.Outs(w, TagWithAttributes(name, attrs))
}

func FootnoteRef(prefix string, node *ast.Link) string {
	urlFrag := prefix + string(Slugify(node.Destination))
	return footnoteRef(urlFrag, urlFrag, node.NoteID)
}

func footnoteRef(urlFrag, refFrag string, noteID int) string {
	nStr := strconv.Itoa(noteID)
	anchor := `<a href="#fn:` + urlFrag + `">` + nStr + `</a>`
	return `<sup class="footnote-ref" id="fnref:` + refFrag + `">` + anchor + `</sup>`
}

// footnoteRef renders a footnote reference, giving a footnote that is
// referenced again a suffixed fnref id (fnref:x-2, fnref:x-3, ...) so the
// document does not repeat an id. The href still points at the one note,
// and the return link in the note still points at the first reference.
func (r *Renderer) footnoteRef(node *ast.Link) string {
	urlFrag := r.Opts.FootnoteAnchorPrefix + string(Slugify(node.Destination))
	if r.footnoteRefIDs == nil {
		r.footnoteRefIDs = make(map[string]int)
	}
	refFrag := urlFrag
	if n, taken := r.footnoteRefIDs[urlFrag]; taken {
		// start at the suffix after the last one this id got
		n = max(n, 2)
		for {
			refFrag = urlFrag + "-" + strconv.Itoa(n)
			n++
			if _, taken := r.footnoteRefIDs[refFrag]; !taken {
				break
			}
		}
		r.footnoteRefIDs[urlFrag] = n
	}
	r.footnoteRefIDs[refFrag] = 0
	if _, seen := r.footnoteFirstRef[urlFrag]; !seen {
		textutil.MapSet(&r.footnoteFirstRef, urlFrag, refFrag)
	}
	return footnoteRef(urlFrag, refFrag, node.NoteID)
}

func FootnoteItem(prefix string, slug []byte) string {
	return `<li id="fn:` + prefix + string(slug) + `">`
}

func FootnoteReturnLink(prefix, returnLink string, slug []byte) string {
	return ` <a class="footnote-return" href="#fnref:` + prefix + string(slug) + `">` + returnLink + `</a>`
}

func ListItemOpenCR(listItem *ast.ListItem) bool {
	if ast.GetPrevNode(listItem) == nil {
		return false
	}
	ld := listItem.Parent.(*ast.List)
	return !ld.Tight && ld.ListFlags&ast.ListTypeDefinition == 0
}

func SkipParagraphTags(para *ast.Paragraph) bool {
	parent := para.Parent
	list, ok := parent.GetParent().(*ast.List)
	return ok && (list.Tight || IsListItemTerm(parent))
}

// Out is a helper to write data to writer
func (r *Renderer) Out(w io.Writer, d []byte) {
	r.lastOutputLen = len(d)
	// htmlTagRe matches only at the start, and each tag starts with '<'
	if r.DisableTags > 0 && len(d) > 0 && d[0] == '<' {
		d = htmlTagRe.ReplaceAll(d, []byte{})
	}
	w.Write(d)
}

// Outs is a helper to write data to writer
func (r *Renderer) Outs(w io.Writer, s string) {
	r.lastOutputLen = len(s)
	// htmlTagRe matches only at the start, and each tag starts with '<'
	if r.DisableTags > 0 && len(s) > 0 && s[0] == '<' {
		s = htmlTagRe.ReplaceAllString(s, "")
	}
	io.WriteString(w, s)
}

// CR writes a new line
func (r *Renderer) CR(w io.Writer) {
	if r.lastOutputLen > 0 {
		r.Outs(w, "\n")
	}
}

// crIf writes a new line, as CR does, if cond is true.
func (r *Renderer) crIf(w io.Writer, cond bool) {
	if cond {
		r.CR(w)
	}
}

func normalizedHeadingLevel(level int) int {
	if level < 1 || level > 6 {
		return 6
	}
	return level
}

func HeadingOpenTagFromLevel(level int) string {
	return "<h" + strconv.Itoa(normalizedHeadingLevel(level))
}

func HeadingCloseTagFromLevel(level int) string {
	return "</h" + strconv.Itoa(normalizedHeadingLevel(level)) + ">"
}

func (r *Renderer) OutHRTag(w io.Writer, attrs []string) {
	hr := tagStart("<hr", attrs)
	if r.Opts.Flags&UseXHTML != 0 {
		r.Outs(w, hr+" />")
		return
	}
	r.Outs(w, hr+">")
}

// smartPrevByte returns ' ' when text starts a block/span or immediately
// follows a line break or non-breaking space (ignoring empty text nodes that
// the legacy parser leaves around inline constructs), and 0 otherwise.
func smartPrevByte(text *ast.Text) byte {
	if text.Parent == nil {
		return 0
	}
	prev := ast.GetPrevNode(text)
	for {
		t, ok := prev.(*ast.Text)
		if !ok || len(t.Literal) > 0 {
			break
		}
		prev = ast.GetPrevNode(t)
	}
	switch prev.(type) {
	case nil, *ast.Softbreak, *ast.Hardbreak, *ast.NonBlockingSpace:
		return ' '
	}
	return 0
}

// Text writes ast.Text node
func (r *Renderer) Text(w io.Writer, text *ast.Text) {
	if r.Opts.Flags&Smartypants != 0 {
		r.textBuf.Reset()
		EscapeHTML(&r.textBuf, text.Literal)
		r.sr.process(w, r.textBuf.Bytes(), smartPrevByte(text))
	} else {
		// The parsers decode entities, so an entity left in the text, even of
		// a link, was escaped and is shown as written.
		EscapeHTML(w, text.Literal)
	}
}

// HardBreak writes ast.Hardbreak node
func (r *Renderer) HardBreak(w io.Writer, node *ast.Hardbreak) {
	r.OutOneOf(w, r.Opts.Flags&UseXHTML == 0, "<br>", "<br />")
	r.CR(w)
}

// NonBlockingSpace writes ast.NonBlockingSpace node
func (r *Renderer) NonBlockingSpace(w io.Writer, node *ast.NonBlockingSpace) {
	r.Outs(w, "&nbsp;")
}

// OutOneOf writes first or second depending on outFirst
func (r *Renderer) OutOneOf(w io.Writer, outFirst bool, first string, second string) {
	if outFirst {
		r.Outs(w, first)
	} else {
		r.Outs(w, second)
	}
}

// OutOneOfCr writes CR + first or second + CR depending on outFirst
func (r *Renderer) OutOneOfCr(w io.Writer, outFirst bool, first string, second string) {
	if outFirst {
		r.CR(w)
		r.Outs(w, first)
	} else {
		r.Outs(w, second)
		r.CR(w)
	}
}

// HTMLSpan writes ast.HTMLSpan node
func (r *Renderer) HTMLSpan(w io.Writer, span *ast.HTMLSpan) {
	if r.Opts.Flags&SkipHTML == 0 {
		r.Out(w, span.Literal)
	}
}

func (r *Renderer) linkEnter(w io.Writer, link *ast.Link) {
	attrs := link.AdditionalAttributes
	dest := AddAbsPrefix(r.outputDest(link.Destination), r.Opts.AbsolutePrefix)
	var hrefBuf bytes.Buffer
	hrefBuf.WriteString("href=\"")
	EscapeHTML(&hrefBuf, dest)
	hrefBuf.WriteByte('"')
	attrs = append(attrs, hrefBuf.String())
	if link.NoteID != 0 {
		r.Outs(w, r.footnoteRef(link))
		return
	}

	attrs = appendLinkAttrs(attrs, r.Opts.Flags, dest)
	if len(link.Title) > 0 || (r.commonMark && link.Title != nil) {
		var titleBuff bytes.Buffer
		titleBuff.WriteString("title=\"")
		EscapeHTML(&titleBuff, link.Title)
		titleBuff.WriteByte('"')
		attrs = append(attrs, titleBuff.String())
	}
	attrs = append(attrs, r.blockAttrs(link, attrNames(attrs)...)...)
	attrs = coalesceClassAttrs(attrs)
	r.OutTag(w, "<a", attrs)
}

func (r *Renderer) linkExit(w io.Writer, link *ast.Link) {
	if link.NoteID == 0 {
		r.Outs(w, "</a>")
	}
}

// Link writes ast.Link node
func (r *Renderer) Link(w io.Writer, link *ast.Link, entering bool) {
	// mark it but don't link it if it is not a safe link: no smartypants
	if needSkipLink(r, link.Destination) {
		r.OutOneOf(w, entering, "<tt>", "</tt>")
		return
	}

	enterOrExit(r, w, link, entering, (*Renderer).linkEnter, (*Renderer).linkExit)
}

func (r *Renderer) imageEnter(w io.Writer, image *ast.Image) {
	r.DisableTags++
	if r.DisableTags > 1 {
		return
	}
	r.imageOpen(w, image, r.outputDest(image.Destination))
}

// imageOpen writes the <img tag of image, with src set to dest, up to the
// start of the alt text.
func (r *Renderer) imageOpen(w io.Writer, image *ast.Image, dest []byte) {
	// the attributes the renderer writes itself, which user attributes of the
	// same name must not repeat
	names := []string{"src", "alt"}
	if len(image.Title) > 0 || (r.commonMark && image.Title != nil) {
		names = append(names, "title")
	}
	lazy := r.Opts.Flags&LazyLoadImages != 0
	if lazy {
		names = append(names, "loading")
	}
	attrs := r.blockAttrs(image, names...)
	if lazy {
		attrs = append(attrs, `loading="lazy"`)
	}
	r.Outs(w, tagStart("<img", attrs)+` src="`)
	EscapeHTML(w, AddAbsPrefixToImage(dest, r.Opts.AbsolutePrefix))
	r.Outs(w, `" alt="`)
}

func (r *Renderer) imageExit(w io.Writer, image *ast.Image) {
	r.DisableTags--
	if r.DisableTags > 0 {
		return
	}
	if len(image.Title) > 0 || (r.commonMark && image.Title != nil) {
		r.Outs(w, `" title="`)
		EscapeHTML(w, image.Title)
	}
	r.Outs(w, `"`+r.closeTag)
}

// Image writes ast.Image node
func (r *Renderer) Image(w io.Writer, node *ast.Image, entering bool) {
	// mark the alt text instead of loading an unsafe source, same as Link.
	// DisableTags keeps nested markup out of the text; Outs strips <tt> when
	// this image is itself inside another image's alt text.
	if needSkipImage(r, node.Destination) {
		if entering {
			r.Outs(w, "<tt>")
			r.DisableTags++
		} else {
			r.DisableTags--
			r.Outs(w, "</tt>")
		}
		return
	}

	enterOrExit(r, w, node, entering, (*Renderer).imageEnter, (*Renderer).imageExit)
}

// scriptText writes a subscript or superscript as <tag>text</tag>, with
// backslash escapes removed from its text.
func (r *Renderer) scriptText(w io.Writer, tag string, literal []byte, entering bool) {
	r.Outs(w, "<"+tag+">")
	if entering {
		EscapeHTML(w, removeScriptEscapes(literal))
	}
	r.Outs(w, "</"+tag+">")
}

// RenderNode renders a markdown node to HTML
func (r *Renderer) RenderNode(w io.Writer, node ast.Node, entering bool) ast.WalkStatus {
	if doc, ok := node.(*ast.Document); ok && entering {
		r.commonMark = doc.CommonMark
	}
	if r.Opts.RenderNodeHook != nil {
		status, didHandle := r.Opts.RenderNodeHook(w, node, entering)
		if didHandle {
			return status
		}
	}
	if r.commonMark {
		if status, handled := r.renderCommonMarkNode(w, node, entering); handled {
			return status
		}
	}
	switch node := node.(type) {
	case *ast.Text:
		r.Text(w, node)
	case *ast.Softbreak:
		r.CR(w)
	case *ast.Hardbreak:
		r.HardBreak(w, node)
	case *ast.NonBlockingSpace:
		r.NonBlockingSpace(w, node)
	case *ast.Emph:
		r.OutOneOf(w, entering, "<em>", "</em>")
	case *ast.Strong:
		r.OutOneOf(w, entering, "<strong>", "</strong>")
	case *ast.Del:
		r.OutOneOf(w, entering, "<del>", "</del>")
	case *ast.BlockQuote:
		r.blockElement(w, node, "blockquote", entering)
	case *ast.Aside:
		r.blockElement(w, node, "aside", entering)
	case *ast.Link:
		r.Link(w, node, entering)
	case *ast.CrossReference:
		link := &ast.Link{Destination: textutil.Concat("#", node.Destination)}
		r.Link(w, link, entering)
	case *ast.Citation:
		r.Citation(w, node)
	case *ast.Image:
		if r.Opts.Flags&SkipImages != 0 {
			return ast.SkipChildren
		}
		r.Image(w, node, entering)
	case *ast.Code:
		r.Code(w, node)
	case *ast.CodeBlock:
		r.CodeBlock(w, node)
	case *ast.Caption:
		r.Caption(w, node, entering)
	case *ast.CaptionFigure:
		r.CaptionFigure(w, node, entering)
	case *ast.Document:
	case *ast.Paragraph:
		r.Paragraph(w, node, entering)
	case *ast.HTMLSpan:
		r.HTMLSpan(w, node)
	case *ast.HTMLBlock:
		r.HTMLBlock(w, node)
	case *ast.Heading:
		r.Heading(w, node, entering)
	case *ast.HorizontalRule:
		r.HorizontalRule(w, node)
	case *ast.List:
		r.List(w, node, entering)
	case *ast.ListItem:
		r.ListItem(w, node, entering)
	case *ast.Table:
		r.blockElement(w, node, "table", entering)
	case *ast.TableCell:
		r.TableCell(w, node, entering)
	case *ast.TableHeader:
		r.OutOneOfCr(w, entering, "<thead>", "</thead>")
	case *ast.TableBody:
		r.TableBody(w, node, entering)
	case *ast.TableRow:
		r.OutOneOfCr(w, entering, "<tr>", "</tr>")
	case *ast.TableFooter:
		r.OutOneOfCr(w, entering, "<tfoot>", "</tfoot>")
	case *ast.Math:
		r.Outs(w, `<span class="math inline">\(`)
		EscapeHTML(w, node.Literal)
		r.Outs(w, `\)</span>`)
	case *ast.MathBlock:
		r.OutOneOf(w, entering, `<p><span class="math display">\[`, `\]</span></p>`)
		if entering {
			EscapeHTML(w, node.Literal)
		}
	case *ast.DocumentMatter:
		r.DocumentMatter(w, node, entering)
	case *ast.Callout:
		r.Callout(w, node)
	case *ast.Index:
		r.Index(w, node)
	case *ast.Subscript:
		r.scriptText(w, "sub", node.Literal, entering)
	case *ast.Superscript:
		r.scriptText(w, "sup", node.Literal, entering)
	case *ast.Footnotes:
		// nothing by default; just output the list.
	case *ast.ReferenceDefinition:
		// Definitions are resolved onto links at parse time; omit from HTML.
	default:
		panic(fmt.Sprintf("Unknown node %T", node))
	}
	return ast.GoToNext
}
