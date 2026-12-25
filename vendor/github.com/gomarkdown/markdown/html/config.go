package html

import (
	"bytes"
	"io"

	"github.com/gomarkdown/markdown/ast"
)

// Flags control optional behavior of the HTML renderer.
type Flags int

// IDTag names the attribute that holds a block attribute's ID in the output
// of the package-level BlockAttrs. Renderers do not read it: set
// RendererOptions.IDTag on each renderer instead.
//
// Deprecated: use BlockAttrsWithIDTag, which takes the name as an argument.
var IDTag = "id"

const (
	FlagsNone               Flags = 0
	SkipHTML                Flags = 1 << iota // Skip raw HTML, and keep only document attributes that can't run script or load anything.
	SkipImages                                // Skip embedded images.
	SkipLinks                                 // Render link text without links.
	Safelink                                  // Allow only trusted URL schemes in links and images, and keep only safe document attributes. Doesn't check hosts or sanitize HTML.
	NofollowLinks                             // Add rel="nofollow" to external links.
	NoreferrerLinks                           // Add rel="noreferrer" to external links.
	NoopenerLinks                             // Add rel="noopener" to external links.
	HrefTargetBlank                           // Open external links in a new tab.
	CompletePage                              // Emit a complete HTML document.
	UseXHTML                                  // Emit XHTML-compatible singleton tags.
	FootnoteReturnLinks                       // Link footnotes back to their references.
	FootnoteNoHRTag                           // Omit the rule before footnotes.
	Smartypants                               // Enable smart punctuation.
	SmartypantsFractions                      // Enable smart fractions.
	SmartypantsDashes                         // Enable smart dashes.
	SmartypantsLatexDashes                    // Enable LaTeX-style dashes.
	SmartypantsAngledQuotes                   // Use angled double quotes.
	SmartypantsQuotesNBSP                     // Use French guillemets with nonbreaking spaces.
	TOC                                       // Generate a table of contents.
	LazyLoadImages                            // Add loading="lazy" to images.

	CommonFlags Flags = Smartypants | SmartypantsFractions | SmartypantsDashes | SmartypantsLatexDashes
)

// RenderNodeFunc can replace the default rendering of selected nodes.
type RenderNodeFunc func(io.Writer, ast.Node, bool) (ast.WalkStatus, bool)

// RendererOptions configures HTML rendering.
type RendererOptions struct {
	AbsolutePrefix             string         // Prefix for relative URLs.
	FootnoteAnchorPrefix       string         // Prefix for footnote anchors.
	FootnoteReturnLinkContents string         // HTML inside footnote return links.
	CitationFormatString       string         // fmt string for citation targets.
	HeadingIDPrefix            string         // Prefix for generated heading IDs.
	HeadingIDSuffix            string         // Suffix for generated heading IDs.
	ParagraphTag               string         // Paragraph tag override.
	Title                      string         // Complete-page document title.
	CSS                        string         // Complete-page stylesheet URL.
	Icon                       string         // Complete-page icon URL.
	Head                       []byte         // Extra complete-page head markup.
	Flags                      Flags          // Optional renderer behavior.
	RenderNodeHook             RenderNodeFunc // Optional node rendering override.
	Comments                   [][]byte       // Code comment markers for callouts.
	// Generator is the complete generator element written into a complete page,
	// including its closing quote and '>'. An empty value selects the default
	// element, which uses the XHTML closer when UseXHTML is set.
	Generator string
	// IDTag is the attribute name used for a block attribute's ID.
	// An empty value means "id".
	IDTag string
}

// Renderer renders an AST as HTML. Construct one with NewRenderer.
type Renderer struct {
	Opts              RendererOptions
	closeTag          string
	headingIDs        map[string]int
	lastOutputLen     int
	commonMark        bool
	DisableTags       int               // Strip tags from Out and Outs when positive.
	IsSafeURLOverride func([]byte) bool // Optional safe-URL predicate. Gets the URL as written to the output.
	sr                *SPRenderer
	documentMatter    ast.DocumentMatters
	textBuf           bytes.Buffer // reused by Text for escaped text before smartypants
	// headingAnchors remembers the id written for a heading. The table of
	// contents and the heading itself both ask for it, and a later render of
	// the same node must not add the prefix and suffix a second time.
	headingAnchors map[*ast.Heading]headingAnchor
	// footnoteRefIDs holds the fnref ids already written in this document,
	// so a footnote referenced more than once does not repeat an id. The
	// value is the next suffix to try for the id.
	footnoteRefIDs map[string]int
	// footnoteFirstRef maps a footnote's urlFrag to the fnref fragment written
	// for its first reference, so its return link points there even when an
	// earlier repeated footnote claimed urlFrag as a suffixed fnref id.
	footnoteFirstRef map[string]string
}

// headingAnchor is the output id of a heading and the HeadingID it was built from.
type headingAnchor struct {
	base, id string
}

// NewRenderer creates an HTML renderer.
func NewRenderer(opts RendererOptions) *Renderer {
	closeTag := ">"
	if opts.Flags&UseXHTML != 0 {
		closeTag = " />"
	}
	if opts.FootnoteReturnLinkContents == "" {
		opts.FootnoteReturnLinkContents = `<sup>[return]</sup>`
	}
	if opts.CitationFormatString == "" {
		opts.CitationFormatString = `<sup>[%s]</sup>`
	}
	if opts.Generator == "" {
		opts.Generator = `  <meta name="GENERATOR" content="github.com/gomarkdown/markdown markdown processor for Go"` + closeTag
	}
	if opts.IDTag == "" {
		opts.IDTag = "id"
	}
	return &Renderer{
		Opts:           opts,
		closeTag:       closeTag,
		headingIDs:     make(map[string]int),
		footnoteRefIDs: make(map[string]int),
		sr:             NewSmartypantsRenderer(opts.Flags),
	}
}
