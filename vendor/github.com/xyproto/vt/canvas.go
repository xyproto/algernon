package vt

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/mattn/go-runewidth"
)

// umin returns the smaller of two uint values
func umin(a, b uint) uint {
	if a < b {
		return a
	}
	return b
}

// ColorRune holds a single terminal cell
type ColorRune struct {
	fg AttributeColor
	bg AttributeColor
	r  rune
	cw uint8 // 0=normal, 1=continuation (skip), 2=wide (2-col)
}

// Char is an alias for ColorRune, for API stability
type Char ColorRune

// Canvas represents a 2D grid of colored characters
type Canvas struct {
	mut               *sync.RWMutex
	chars             []ColorRune
	oldchars          []ColorRune
	w                 uint
	h                 uint
	cursorVisible     bool // desired state
	termCursorVisible bool // last state sent to terminal
	lineWrap          bool
	runewise          bool
}

// canvasCopy is a Canvas without the mutex
type canvasCopy struct {
	chars             []ColorRune
	oldchars          []ColorRune
	w                 uint
	h                 uint
	cursorVisible     bool
	termCursorVisible bool
	lineWrap          bool
	runewise          bool
}

// NewCanvas creates a canvas sized to the current terminal
func NewCanvas() *Canvas {
	c := &Canvas{}
	c.w, c.h = MustTermSize()
	c.chars = make([]ColorRune, c.w*c.h)
	for i := 0; i < len(c.chars); i++ {
		c.chars[i].fg = Default
		c.chars[i].bg = DefaultBackground
	}
	c.oldchars = make([]ColorRune, 0)
	c.mut = &sync.RWMutex{}
	c.cursorVisible = false
	c.termCursorVisible = true // assume visible so flushCursor emits the hide escape
	c.lineWrap = false
	c.runewise = false // per-line positioning with synchronized output works correctly under multiplexers
	c.flushCursor()
	c.SetLineWrap(c.lineWrap)
	return c
}

// Copy creates a new Canvas struct that is a copy of this one.
// The mutex is initialized as a new mutex.
func (c *Canvas) Copy() Canvas {
	c.mut.RLock()
	defer c.mut.RUnlock()

	cc := canvasCopy{
		chars:             make([]ColorRune, len(c.chars)),
		oldchars:          make([]ColorRune, len(c.oldchars)),
		w:                 c.w,
		h:                 c.h,
		cursorVisible:     c.cursorVisible,
		termCursorVisible: c.termCursorVisible,
		lineWrap:          c.lineWrap,
		runewise:          c.runewise,
	}
	copy(cc.chars, c.chars)
	copy(cc.oldchars, c.oldchars)

	return Canvas{
		chars:             cc.chars,
		oldchars:          cc.oldchars,
		w:                 cc.w,
		h:                 cc.h,
		cursorVisible:     cc.cursorVisible,
		termCursorVisible: cc.termCursorVisible,
		lineWrap:          cc.lineWrap,
		runewise:          cc.runewise,
		mut:               &sync.RWMutex{},
	}
}

// FillBackground changes the background color for each character
func (c *Canvas) FillBackground(bg AttributeColor) {
	converted := bg.Background()
	c.mut.Lock()
	for i := range c.chars {
		c.chars[i].bg = converted
	}
	c.mut.Unlock()
}

// Fill changes the foreground color for each character
func (c *Canvas) Fill(fg AttributeColor) {
	c.mut.Lock()
	for i := range c.chars {
		c.chars[i].fg = fg
	}
	c.mut.Unlock()
}

// String returns only the characters, as a long string with a newline after each row
func (c *Canvas) String() string {
	var sb strings.Builder
	c.mut.RLock()
	for y := uint(0); y < c.h; y++ {
		for x := uint(0); x < c.w; x++ {
			cr := &((*c).chars[y*c.w+x])
			if cr.r == rune(0) {
				sb.WriteRune(' ')
			} else {
				sb.WriteRune(cr.r)
			}
		}
		sb.WriteRune('\n')
	}
	c.mut.RUnlock()
	return sb.String()
}

// PlotAll tries to plot each individual rune.
// It's very inefficient and meant to be used as a robust fallback.
func (c *Canvas) PlotAll() {
	c.mut.RLock()
	w := c.w
	h := c.h
	for y := range h {
		for x := int(w - 1); x >= 0; x-- {
			cr := &((*c).chars[y*w+uint(x)])
			if cr.cw == 1 {
				continue // continuation of a wide character
			}
			r := cr.r
			if cr.r == rune(0) {
				r = ' '
			}
			SetXY(uint(x), y)
			if uint32(cr.fg) < 256 && uint32(cr.bg) < 256 {
				fmt.Print(cr.fg.Combine(cr.bg).String() + string(r) + envResetSeq)
			} else {
				fmt.Print(cr.fg.String() + cr.bg.String() + string(r) + envResetSeq)
			}
		}
	}
	c.mut.RUnlock()
}

// Return the size of the current canvas
func (c *Canvas) Size() (uint, uint) {
	c.mut.RLock()
	defer c.mut.RUnlock()
	return c.w, c.h
}

// Width returns the canvas width
func (c *Canvas) Width() uint {
	c.mut.RLock()
	defer c.mut.RUnlock()
	return c.w
}

// Height returns the canvas height
func (c *Canvas) Height() uint {
	c.mut.RLock()
	defer c.mut.RUnlock()
	return c.h
}

// Clear canvas
func (c *Canvas) Clear() {
	c.mut.Lock()
	defer c.mut.Unlock()
	for i := range c.chars {
		c.chars[i].r = rune(0)
		c.chars[i].cw = 0
	}
}

// SetLineWrap enables or disables line wrapping
func (c *Canvas) SetLineWrap(enable bool) {
	c.mut.Lock()
	defer c.mut.Unlock()
	c.lineWrap = enable
	SetLineWrap(enable)
}

// SetShowCursor sets the cursor visibility
func (c *Canvas) SetShowCursor(enable bool) {
	c.mut.Lock()
	c.cursorVisible = enable
	c.mut.Unlock()
	c.flushCursor()
}

// HideCursor hides the cursor. Redundant calls emit no escape.
func (c *Canvas) HideCursor() {
	c.mut.Lock()
	c.cursorVisible = false
	c.mut.Unlock()
	c.flushCursor()
}

// ShowCursor shows the cursor. Redundant calls emit no escape.
func (c *Canvas) ShowCursor() {
	c.mut.Lock()
	c.cursorVisible = true
	c.mut.Unlock()
	c.flushCursor()
}

// flushCursor emits the cursor escape only when desired != actual state.
// Coalesces redundant calls, e.g. hide→show→hide emits only one escape.
func (c *Canvas) flushCursor() {
	c.mut.Lock()
	desired := c.cursorVisible
	if desired == c.termCursorVisible {
		c.mut.Unlock()
		return
	}
	c.termCursorVisible = desired
	c.mut.Unlock()
	ShowCursor(desired)
}

// SetRunewise enables or disables per-rune rendering
func (c *Canvas) SetRunewise(b bool) {
	c.mut.Lock()
	defer c.mut.Unlock()
	c.runewise = b
}

// W returns the canvas width
func (c *Canvas) W() uint {
	c.mut.RLock()
	defer c.mut.RUnlock()
	return c.w
}

// H returns the canvas height
func (c *Canvas) H() uint {
	c.mut.RLock()
	defer c.mut.RUnlock()
	return c.h
}

// DrawAndSetCursor draws the entire canvas and then places the cursor at x,y
func (c *Canvas) DrawAndSetCursor(x, y uint) {
	c.Draw()
	SetXY(x, y)
}

// draw is the shared implementation for Draw and HideCursorAndDraw.
// When permanentlyHideCursor is true, the cursor stays hidden after drawing.
func (c *Canvas) draw(permanentlyHideCursor bool) {
	c.mut.Lock()

	if len((*c).chars) == 0 {
		c.mut.Unlock()
		return
	}

	w := c.w
	h := c.h
	firstRun := len(c.oldchars) == 0
	cursorVisible := c.cursorVisible
	runewise := c.runewise

	// Quick change detection with early exit
	if !firstRun {
		skipAll := true
		for i := range w * h {
			cr := (*c).chars[i]
			if cr.cw == 1 {
				continue
			}
			oldcr := (*c).oldchars[i]
			if !cr.fg.Equal(oldcr.fg) || !cr.bg.Equal(oldcr.bg) || cr.r != oldcr.r {
				skipAll = false
				break
			}
		}
		if skipAll {
			c.mut.Unlock()
			return
		}
	}

	// Build the entire output in a single buffer
	var sb strings.Builder
	sb.Grow(int(w * h * 2))

	// Begin synchronized update so the terminal renders atomically
	sb.WriteString(beginSyncUpdateSeq())
	// Hide cursor while drawing to prevent flicker
	sb.WriteString(hideCursor)

	if runewise {
		// Per-cell rendering with explicit positioning (robust fallback).
		// Only rewrite cells that actually changed.
		for y := range h {
			base := y * w
			for x := range w {
				idx := base + x
				if y == h-1 && x == w-1 {
					break // skip bottom-right corner to prevent scroll
				}
				cr := (*c).chars[idx]
				if cr.cw == 1 {
					continue
				}
				if !firstRun {
					oldcr := (*c).oldchars[idx]
					if cr.fg.Equal(oldcr.fg) && cr.bg.Equal(oldcr.bg) && cr.r == oldcr.r {
						continue
					}
				}
				r := cr.r
				if r == 0 {
					r = ' '
				}
				fmt.Fprintf(&sb, "\033[%d;%dH\033[22;23;24m", y+1, x+1)
				if uint32(cr.fg) < 256 && uint32(cr.bg) < 256 {
					sb.WriteString(cr.fg.Combine(cr.bg).String())
				} else {
					sb.WriteString(cr.fg.String() + cr.bg.String())
				}
				sb.WriteRune(r)
			}
		}
	} else {
		// Per-line differential rendering with explicit cursor positioning.
		// Only lines with at least one changed cell are rewritten.
		var lastfg, lastbg AttributeColor
		for y := range h {
			base := y * w
			maxX := w
			if y == h-1 {
				maxX = w - 1 // skip bottom-right corner to prevent scroll
			}

			lineChanged := firstRun
			if !firstRun {
				for x := range maxX {
					cr := (*c).chars[base+x]
					if cr.cw == 1 {
						continue
					}
					oldcr := (*c).oldchars[base+x]
					if !cr.fg.Equal(oldcr.fg) || !cr.bg.Equal(oldcr.bg) || cr.r != oldcr.r {
						lineChanged = true
						break
					}
				}
			}

			if !lineChanged {
				continue
			}

			// Position cursor at start of this line, then emit a full
			// SGR reset (\033[0m) so attributes like Bold/Italic that
			// were applied on a previous line do not bleed into this
			// one. Without this, a palette fg combined with Bold (e.g.
			// "\033[30;1m" for a heading) leaves the Bold bit set; the
			// next line's true-colour SGR "\033[38;2;R;G;Bm" only
			// overwrites the foreground, and subsequent body text
			// remains bold until another bold-capable SGR is emitted.
			fmt.Fprintf(&sb, "\033[%d;1H\033[0m", y+1)
			lastfg = Default
			lastbg = Default

			for x := range maxX {
				cr := (*c).chars[base+x]
				if cr.cw == 1 {
					continue
				}
				if x == 0 || !lastfg.Equal(cr.fg) || !lastbg.Equal(cr.bg) {
					if x > 0 {
						// Reset bold/italic/underline so they don't bleed
						// into the next cell. Cells that want them re-emit
						// via their own SGR.
						sb.WriteString("\033[22;23;24m")
					}
					if uint32(cr.fg) < 256 && uint32(cr.bg) < 256 {
						sb.WriteString(cr.fg.Combine(cr.bg).String())
					} else {
						sb.WriteString(cr.fg.String() + cr.bg.String())
					}
				}
				if cr.r != 0 {
					sb.WriteRune(cr.r)
				} else {
					sb.WriteByte(' ')
				}
				lastfg = cr.fg
				lastbg = cr.bg
			}
		}
	}

	// Paint the bottom-right cell last with autowrap disabled. Writing a
	// printable character into the last cell of a terminal with DECAWM
	// (ESC [ ? 7) enabled would scroll the screen; turning DECAWM off around
	// the write avoids that and lets the status bar (or any other full-width
	// painted row) occupy the entire bottom row. Only emit when the cell
	// actually changed to keep diff-rendering efficient, and only when both
	// dimensions are >= 1.
	if w > 0 && h > 0 {
		lastIdx := w*h - 1
		lastCR := (*c).chars[lastIdx]
		if lastCR.cw != 1 {
			emitLast := firstRun
			if !firstRun {
				oldLast := (*c).oldchars[lastIdx]
				emitLast = !lastCR.fg.Equal(oldLast.fg) || !lastCR.bg.Equal(oldLast.bg) || lastCR.r != oldLast.r
			}
			if emitLast {
				r := lastCR.r
				if r == 0 {
					r = ' '
				}
				// DECAWM off, move to (h, w), emit SGR + rune, then restore the
				// configured wrap mode. Leaving autowrap on lets a too-wide row
				// wrap and scroll, putting the diffed frame out of sync.
				sb.WriteString("\033[?7l")
				fmt.Fprintf(&sb, "\033[%d;%dH", h, w)
				if uint32(lastCR.fg) < 256 && uint32(lastCR.bg) < 256 {
					sb.WriteString(lastCR.fg.Combine(lastCR.bg).String())
				} else {
					sb.WriteString(lastCR.fg.String() + lastCR.bg.String())
				}
				sb.WriteRune(r)
				if c.lineWrap {
					sb.WriteString("\033[?7h")
				}
			}
		}
	}

	// End synchronized update — terminal renders the buffered frame
	sb.WriteString(endSyncUpdateSeq())

	// Update internal state to match what was emitted.
	// Always treat termCursorVisible as false after drawing because the BSU block
	// hides the cursor at the start and some terminals (e.g. Konsole) do not
	// correctly apply cursor show/hide escapes emitted inside a BSU block.
	// The explicit ShowCursor call below restores visibility outside BSU.
	if permanentlyHideCursor {
		c.cursorVisible = false
		c.termCursorVisible = false
	} else {
		c.termCursorVisible = false
	}
	if lc := len(c.chars); len(c.oldchars) != lc {
		c.oldchars = make([]ColorRune, lc)
	}
	copy(c.oldchars, c.chars)
	c.mut.Unlock()

	// Write the complete frame to stdout in a single call
	writeAllToStdout([]byte(sb.String()))

	// Restore cursor visibility OUTSIDE the BSU block so that all terminals
	// (including Konsole, which doesn't reliably handle cursor escapes inside BSU)
	// correctly show the cursor after drawing.
	if !permanentlyHideCursor && cursorVisible {
		c.flushCursor()
	}
}

// Draw the entire canvas
func (c *Canvas) Draw() {
	c.draw(false)
}

// HideCursorAndDraw hides the cursor and draws the entire canvas
func (c *Canvas) HideCursorAndDraw() {
	c.draw(true)
}

// Redraw re-renders every cell, also the ones that have not changed
func (c *Canvas) Redraw() {
	c.RedrawFull()
}

// HideCursorAndRedraw hides the cursor and re-renders every cell, also the
// ones that have not changed
func (c *Canvas) HideCursorAndRedraw() {
	c.HideCursorAndRedrawFull()
}

// RedrawFull forces a full-frame redraw by discarding the previous frame
func (c *Canvas) RedrawFull() {
	c.mut.Lock()
	c.oldchars = nil
	c.mut.Unlock()
	c.draw(false)
}

// HideCursorAndRedrawFull hides the cursor and forces a full-frame redraw
func (c *Canvas) HideCursorAndRedrawFull() {
	c.mut.Lock()
	c.oldchars = nil
	c.mut.Unlock()
	c.draw(true)
}

// WriteTagged writes a tagged string ("<green>hello</green>") to the canvas
func (c *Canvas) WriteTagged(x, y uint, bgColor AttributeColor, tagged string) {
	pcc := make([]CharAttribute, len([]rune(tagged)))
	n := New().ExtractToSlice(tagged, &pcc)
	for i := range n {
		c.WriteRune(i+x, y, pcc[i].A, bgColor, pcc[i].R)
	}
}

// At returns the rune at the given coordinates, or an error if out of bounds
func (c *Canvas) At(x, y uint) (rune, error) {
	c.mut.RLock()
	defer c.mut.RUnlock()
	chars := (*c).chars
	index := y*c.w + x
	if x >= c.w || index >= uint(len(chars)) {
		return rune(0), errors.New("out of bounds")
	}
	return chars[index].r, nil
}

// Plot sets the rune at (x, y)
func (c *Canvas) Plot(x, y uint, r rune) {
	c.mut.Lock()
	index, ok := c.index(x, y)
	if !ok {
		c.mut.Unlock()
		return
	}
	chars := (*c).chars
	clearWidePartners(chars, index, index+1)
	chars[index].r = r
	chars[index].cw = 0
	c.mut.Unlock()
}

// PlotColor sets the rune and foreground color at (x, y)
func (c *Canvas) PlotColor(x, y uint, fg AttributeColor, r rune) {
	c.mut.Lock()
	index, ok := c.index(x, y)
	if !ok {
		c.mut.Unlock()
		return
	}
	chars := (*c).chars
	clearWidePartners(chars, index, index+1)
	chars[index].r = r
	chars[index].fg = fg
	chars[index].cw = 0
	c.mut.Unlock()
}

func (c *Canvas) index(x, y uint) (uint, bool) {
	if x >= c.w || y >= c.h {
		return 0, false
	}
	index := y*c.w + x
	return index, index < uint(len(c.chars))
}

// clearWidePartners blanks the half of a double-width rune that would be left
// dangling once the cells in [start, end) are overwritten. A stray base or
// continuation cell makes the row render with the wrong number of columns,
// which wraps the line. Cells inside the range need no fixup, since they are
// overwritten anyway. Call this before writing, while the old cells are still
// in place. The caller must hold the lock.
func clearWidePartners(chars []ColorRune, start, end uint) {
	n := uint(len(chars))
	if start > 0 && start < n && chars[start].cw == 1 {
		chars[start-1] = ColorRune{chars[start-1].fg, chars[start-1].bg, ' ', 0}
	}
	if end > 0 && end < n && chars[end-1].cw == 2 {
		chars[end] = ColorRune{chars[end].fg, chars[end].bg, ' ', 0}
	}
}

// isWide returns true if r is a double-width rune, such as a CJK character
func isWide(r rune) bool {
	return r >= 0x80 && runewidth.RuneWidth(r) == 2
}

// CellCount returns the number of canvas cells that WriteString uses for s,
// where double-width runes, such as CJK characters, use two cells
func CellCount(s string) uint {
	n := uint(0)
	for _, r := range s {
		if isWide(r) {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// Write is an alias for WriteString, for backwards compatibility
func (c *Canvas) Write(x, y uint, fg, bg AttributeColor, s string) {
	c.WriteString(x, y, fg, bg, s)
}

// WriteString will write a string to the canvas
func (c *Canvas) WriteString(x, y uint, fg, bg AttributeColor, s string) {
	bgb := bg.Background()
	c.mut.Lock()
	startpos, ok := c.index(x, y)
	if !ok {
		c.mut.Unlock()
		return
	}
	chars := c.chars
	// Stop at the end of the row, or the tail of the string would land on the
	// row below instead of being cut off at the right edge
	endpos := umin((y+1)*c.w, uint(len(chars)))
	if s != "" && chars[startpos].cw == 1 {
		// Blank the left half of a wide rune that is being partly overwritten
		chars[startpos-1] = ColorRune{chars[startpos-1].fg, chars[startpos-1].bg, ' ', 0}
	}
	i := startpos
	for _, r := range s {
		if i >= endpos {
			break
		}
		if isWide(r) {
			if i+1 >= endpos {
				// No room for both halves of the wide rune
				chars[i] = ColorRune{fg, bgb, ' ', 0}
				break
			}
			chars[i] = ColorRune{fg, bgb, r, 2}
			chars[i+1] = ColorRune{fg, bgb, 0, 1}
			i += 2
			continue
		}
		chars[i] = ColorRune{fg, bgb, r, 0}
		i++
	}
	if i > startpos && i < uint(len(chars)) && chars[i].cw == 1 && chars[i-1].cw != 2 {
		// Blank the right half of a wide rune whose left half was overwritten
		chars[i] = ColorRune{chars[i].fg, chars[i].bg, ' ', 0}
	}
	c.mut.Unlock()
}

// WriteRune will write a colored rune to the canvas
func (c *Canvas) WriteRune(x, y uint, fg, bg AttributeColor, r rune) {
	c.mut.Lock()
	defer c.mut.Unlock()
	index, ok := c.index(x, y)
	if !ok {
		return
	}
	chars := (*c).chars
	clearWidePartners(chars, index, index+1)
	chars[index].r = r
	chars[index].fg = fg
	chars[index].bg = bg.Background()
	chars[index].cw = 0
}

// WriteRuneB will write a colored rune to the canvas.
// The x and y must be within range (x < c.w and y < c.h).
func (c *Canvas) WriteRuneB(x, y uint, fg, bgb AttributeColor, r rune) {
	c.mut.Lock()
	defer c.mut.Unlock()
	c.WriteRuneBNoLock(x, y, fg, bgb, r)
}

// WriteRuneBNoLock will write a colored rune to the canvas.
// The x and y must be within range (x < c.w and y < c.h).
// The canvas mutex is not locked.
func (c *Canvas) WriteRuneBNoLock(x, y uint, fg, bgb AttributeColor, r rune) {
	index, ok := c.index(x, y)
	if !ok {
		return
	}
	clearWidePartners((*c).chars, index, index+1)
	(*c).chars[index] = ColorRune{fg, bgb, r, 0}
}

// WriteWideRuneB writes a double-width (CJK) rune to the canvas.
// The next cell (x+1) is marked as a continuation cell and skipped during drawing.
// The x and y must be within range (x+1 < c.w and y < c.h).
func (c *Canvas) WriteWideRuneB(x, y uint, fg, bgb AttributeColor, r rune) {
	c.mut.Lock()
	defer c.mut.Unlock()
	c.WriteWideRuneBNoLock(x, y, fg, bgb, r)
}

// WriteWideRuneBNoLock writes a double-width (CJK) rune to the canvas without locking.
// The next cell (x+1) is marked as a continuation cell and skipped during drawing.
// The x and y must be within range (x+1 < c.w and y < c.h).
func (c *Canvas) WriteWideRuneBNoLock(x, y uint, fg, bgb AttributeColor, r rune) {
	last, ok := c.index(x+1, y)
	if !ok || x+1 == 0 {
		return
	}
	base := last - 1
	clearWidePartners((*c).chars, base, base+2)
	(*c).chars[base] = ColorRune{fg, bgb, r, 2}
	(*c).chars[base+1] = ColorRune{fg, bgb, 0, 1}
}

// WriteBackground sets the background color at (x, y)
func (c *Canvas) WriteBackground(x, y uint, bg AttributeColor) {
	c.mut.Lock()
	defer c.mut.Unlock()
	c.WriteBackgroundNoLock(x, y, bg)
}

// WriteBackgroundAddRuneIfEmpty sets the background color at (x, y) and writes r if the cell is empty
func (c *Canvas) WriteBackgroundAddRuneIfEmpty(x, y uint, bg AttributeColor, r rune) {
	c.mut.Lock()
	defer c.mut.Unlock()
	index, ok := c.index(x, y)
	if !ok {
		return
	}
	(*c).chars[index].bg = bg
	if (*c).chars[index].r == 0 {
		(*c).chars[index].r = r
	}
}

// WriteBackgroundNoLock sets the background color at (x, y) without locking
func (c *Canvas) WriteBackgroundNoLock(x, y uint, bg AttributeColor) {
	index, ok := c.index(x, y)
	if !ok {
		return
	}
	(*c).chars[index].bg = bg
}

// Lock the canvas mutex
func (c *Canvas) Lock() {
	c.mut.Lock()
}

// Unlock the canvas mutex
func (c *Canvas) Unlock() {
	c.mut.Unlock()
}

// WriteRunesB fills count cells starting at (x, y) with the given colored rune
func (c *Canvas) WriteRunesB(x, y uint, fg, bgb AttributeColor, r rune, count uint) {
	c.mut.Lock()
	startIndex, ok := c.index(x, y)
	if !ok {
		c.mut.Unlock()
		return
	}
	// Stop at the end of the row, or a count that is too large writes into the
	// row below and runs off the end of the buffer
	afterLastIndex := umin(startIndex+count, umin((y+1)*c.w, uint(len(c.chars))))
	chars := (*c).chars
	clearWidePartners(chars, startIndex, afterLastIndex)
	for i := startIndex; i < afterLastIndex; i++ {
		chars[i] = ColorRune{fg, bgb, r, 0}
	}
	c.mut.Unlock()
}

// newChars returns w*h empty cells with the default colors
func newChars(w, h uint) []ColorRune {
	chars := make([]ColorRune, w*h)
	for i := range chars {
		chars[i].fg = Default
		chars[i].bg = DefaultBackground
	}
	return chars
}

// Resize adjusts the canvas to the current terminal size, discarding old content
func (c *Canvas) Resize() {
	w, h := MustTermSize()
	c.mut.Lock()
	defer c.mut.Unlock()
	if (w != c.w) || (h != c.h) {
		c.w = w
		c.h = h
		c.chars = newChars(w, h)
		c.oldchars = nil
	}
}

func resizedChars(chars []ColorRune, oldw, oldh, w, h uint) []ColorRune {
	nchars := newChars(w, h)
	cols := umin(oldw, w)
	for y := uint(0); y < umin(oldh, h); y++ {
		copy(nchars[y*w:y*w+cols], chars[y*oldw:y*oldw+cols])
		// A wide rune that lost its right half at the new right edge would
		// make the row one column too wide
		if cols > 0 && nchars[y*w+cols-1].cw == 2 {
			nchars[y*w+cols-1].r = ' '
			nchars[y*w+cols-1].cw = 0
		}
	}
	return nchars
}

// Resized checks if the terminal was resized and returns a new Canvas if so.
// Returns nil if the size has not changed.
func (c *Canvas) Resized() *Canvas {
	w, h := MustTermSize()
	c.mut.RLock()
	defer c.mut.RUnlock()
	if w == c.w && h == c.h {
		return nil
	}
	// The terminal was resized!
	return &Canvas{
		w:                 w,
		h:                 h,
		chars:             resizedChars(c.chars, c.w, c.h, w, h),
		mut:               &sync.RWMutex{},
		cursorVisible:     c.cursorVisible,
		termCursorVisible: c.termCursorVisible,
		lineWrap:          c.lineWrap,
		runewise:          c.runewise,
	}
}

// ResizeKeep resizes the canvas in place to the current terminal size, keeping the old content, and returns true if the size changed
func (c *Canvas) ResizeKeep() bool {
	w, h := MustTermSize()
	return c.resizeKeep(w, h)
}

func (c *Canvas) resizeKeep(w, h uint) bool {
	c.mut.Lock()
	defer c.mut.Unlock()
	if w == c.w && h == c.h {
		return false
	}
	c.chars = resizedChars(c.chars, c.w, c.h, w, h)
	c.oldchars = nil
	c.w = w
	c.h = h
	return true
}

// CopyFrom replaces the content and state of this canvas with a copy of src, while keeping this canvas's mutex
func (c *Canvas) CopyFrom(src *Canvas) {
	if c == src {
		return
	}
	cc := src.Copy()
	c.mut.Lock()
	defer c.mut.Unlock()
	c.chars = cc.chars
	c.oldchars = cc.oldchars
	c.w = cc.w
	c.h = cc.h
	c.cursorVisible = cc.cursorVisible
	c.termCursorVisible = cc.termCursorVisible
	c.lineWrap = cc.lineWrap
	c.runewise = cc.runewise
}
