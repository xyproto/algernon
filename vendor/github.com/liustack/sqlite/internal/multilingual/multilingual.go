// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package multilingual cuts text of any language into the words of a full text
// index: the tokenizer multilingual1.
//
// Text of scripts written without spaces (Chinese, Japanese, Korean, Thai and
// others) is cut into every two characters that stand side by side, and the
// last character of a run alone: 北京大学 gives 北京, 京大, 大学 and 学. A
// character is a letter with the marks on it. In other scripts a run of
// letters and digits is a word. Everything else separates.
//
// Characters that people write for one another are one in the index: case,
// accents, fullwidth forms, traditional and simplified Chinese. The rules are
// in gen/rules.go, which makes the tables.
//
// The rules are frozen. FTS5 takes a row out of an index by cutting its text
// again, so a change of what any text gives would damage the indexes that
// exist. Such a change is a new tokenizer with a new name.
package multilingual

import "unicode/utf8"

// Name is the name of the tokenizer in the schema of a database. It stands for
// these rules and no others.
const Name = "multilingual1"

const (
	// maxToken is where FTS5 cuts a word (FTS5_MAX_TOKEN_SIZE). Cut here, a
	// word never ends inside a character.
	maxToken = 32768
	// maxMarks bounds the marks a character keeps, so that the work and the
	// memory of a long run of them do too. The rest are skipped.
	maxMarks = 32
)

// kindEnd is the kind after the last character.
const kindEnd = kindRecord - 1

// Tokenizer cuts one text at a time. The zero value is ready to use. It keeps
// at most some 70 KB of buffers, whatever the text.
type Tokenizer struct {
	// Split says how a word written in camelCase is cut. It is set before Reset.
	Split Split

	text  []byte
	pos   int // the next character of text
	query bool

	// The character being looked at, or a piece of one that folds to several.
	kind       uint8 // a mark is kindMark
	rank       uint8 // of a mark, its place in the order of marks
	plain      bool  // it is in the index as it is in text
	closed     bool  // a mark after it makes no other letter of it
	fold       string
	start, end int
	pieces     int // left of the character
	record     int // where the next one is

	word  run    // the word being read
	chars [2]run // characters of a script without spaces, this one and the last
	cur   int    // which of them is the last one read
	pend  bool   // the last one read is still to be given
	more  bool   // it is not the first of its run
	pair  []byte
	apart bool // see Apart

	token              []byte
	tokStart, tokEnd   int
	nchars, firstBytes int

	// A word with parts (camelcase.go): its parts after the first, the whole
	// word in lower case and where it starts, what was given of it, and
	// what the token is.
	parts      []int
	whole      []byte
	wholeStart int
	step       int
	part       int
	colocated  bool
}

// run is a word, or one character of a script without spaces.
type run struct {
	buf   []byte
	plain bool // the bytes are text[start:upto], not buf
	start int
	upto  int
	end   int // in text, with what was left out at the end

	base        int // where the bytes of the last letter start
	before      int // where those of the letter before it do
	marked      int // where those of its marks do
	marks       int
	marksBefore int
	rank        uint8 // of the last mark, 0 when the next one stays after it
	full        bool  // no more marks
	closed      bool
	cut         int // where the word is too long, or 0
}

// Reset starts text. query says that the text is a string of a MATCH query:
// the last character of a run of two and more is then not given alone when
// nothing comes after it, so that 北京 also finds 北京大学. The tokenizer reads
// text until Next returns false or Reset is called again, and never writes it.
func (t *Tokenizer) Reset(text []byte, query bool) {
	t.text, t.query = text, query
	t.pos, t.pieces, t.pend = 0, 0, false
	t.token, t.nchars, t.firstBytes = nil, 0, 0
	t.whole, t.part, t.colocated = nil, 0, false
	t.advance()
}

// Token returns the word Next moved to and where it is in the text, in bytes.
// token is valid until the next call of Next or Reset. It may be a part of the
// text itself and must not be written to. Neither start nor end is ever less
// than that of the word before.
func (t *Tokenizer) Token() (token []byte, start, end int) {
	return t.token, t.tokStart, t.tokEnd
}

// Chars returns how many characters of a script without spaces the word is
// made of, 1 or 2, and the bytes of the first one, valid as long as the word.
// For a word of another script it returns 0 and nil.
func (t *Tokenizer) Chars() (n int, first []byte) {
	if t.nchars == 0 {
		return 0, nil
	}
	return t.nchars, t.token[:t.firstBytes:t.firstBytes]
}

// Next moves to the next word and reports whether there is one.
func (t *Tokenizer) Next() bool {
	if t.queued() {
		return true
	}
	if t.pend {
		last := &t.chars[t.cur]
		if t.kind == kindShort || t.kind == kindJamo {
			next := &t.chars[t.cur^1]
			t.char(next)
			t.cur ^= 1
			t.more = true
			t.join(last, next)
			return true
		}
		t.pend = false
		if !t.query || !t.more {
			t.single(last)
			return true
		}
		// A query gives it only when another word follows, which then
		// must stand after the end of the run.
		if t.skip(); t.kind != kindEnd {
			t.single(last)
			return true
		}
	}
	switch t.skip(); t.kind {
	case kindWord:
		t.readWord()
		t.split()
		return true
	case kindEnd:
		t.text, t.token, t.nchars = nil, nil, 0
		return false
	}
	t.char(&t.chars[t.cur])
	t.pend, t.more = true, false
	return t.Next()
}

// NextSingle is Next for a tokenizer that makes no pairs: in a script without
// spaces it moves to the next character alone. A text is read with Next or
// with NextSingle, not with both.
func (t *Tokenizer) NextSingle() bool {
	if t.queued() {
		t.apart = false
		return true
	}
	// All that goes with a character was read with it, so what comes next is
	// a letter or separates.
	t.apart = t.kind != kindWord && t.kind != kindShort && t.kind != kindJamo
	switch t.skip(); t.kind {
	case kindWord:
		t.readWord()
		t.split()
	case kindEnd:
		t.text, t.token, t.nchars = nil, nil, 0
		return false
	default:
		t.char(&t.chars[0])
		t.single(&t.chars[0])
	}
	return true
}

// Apart reports whether something that separates stands before the word or
// character NextSingle moved to. It may be a part of one symbol, such as the
// parentheses of ㈱, so that the offsets do not tell it.
func (t *Tokenizer) Apart() bool { return t.apart }

// skip moves to the next letter or to the end. A mark with no letter before it
// is on nothing, and is skipped.
func (t *Tokenizer) skip() {
	for t.kind != kindWord && t.kind != kindShort && t.kind != kindJamo && t.kind != kindEnd {
		if t.pieces == 0 {
			for t.pos < len(t.text) && ascii[t.text[t.pos]] == asciiSep {
				t.pos++
			}
		}
		t.advance()
	}
}

func (t *Tokenizer) single(r *run) {
	t.token, t.tokStart, t.tokEnd = t.bytes(r), r.start, r.end
	t.nchars, t.firstBytes = 1, len(t.token)
}

func (t *Tokenizer) join(a, b *run) {
	t.tokStart, t.tokEnd, t.nchars = a.start, b.end, 2
	if a.plain && b.plain && a.upto == b.start {
		t.token, t.firstBytes = t.text[a.start:b.upto:b.upto], a.upto-a.start
		return
	}
	t.pair = append(append(t.pair[:0], t.bytes(a)...), t.bytes(b)...)
	t.token, t.firstBytes = t.pair, a.size()
}

func (t *Tokenizer) bytes(r *run) []byte {
	if r.plain {
		return t.text[r.start:r.upto:r.upto]
	}
	return r.buf
}

func (r *run) size() int {
	if r.plain {
		return r.upto - r.start
	}
	return len(r.buf)
}

// The classes of ASCII.
const (
	asciiSep   = iota
	asciiPlain // a to z, 0 to 9
	asciiUpper
	asciiNot
)

var ascii = func() (t [256]uint8) {
	for c := range t {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			t[c] = asciiPlain
		case c >= 'A' && c <= 'Z':
			t[c] = asciiUpper
		case c >= 0x80:
			t[c] = asciiNot
		}
	}
	return t
}()

// kindOf returns the entry of r in the table.
func kindOf(r rune) uint16 {
	switch {
	case uint32(r) < 0x10000:
		return kinds[int(index[r>>blockShift])<<blockShift|int(r&(1<<blockShift-1))]
	case uint32(r) < tableEnd:
		b := int(upper[(r-0x10000)>>upperShift]) << (upperShift - blockShift)
		b |= int(r & (1<<upperShift - 1) >> blockShift)
		return kinds[int(upperIndex[b])<<blockShift|int(r&(1<<blockShift-1))]
	case r >= 0xE0000 && r <= 0xE0FFF: // tags and variation selectors
		return kindDrop
	case r >= 0xF0000 && r <= 0xFFFFD, r >= 0x100000 && r <= 0x10FFFD: // for private use
		return kindWord
	}
	return kindSep
}

// advance looks at the next character, or the next piece of this one. A byte
// that is not UTF-8 separates.
func (t *Tokenizer) advance() {
	if t.pieces > 0 {
		t.piece()
		return
	}
	if t.pos >= len(t.text) {
		t.kind = kindEnd
		return
	}
	r, n := rune(t.text[t.pos]), 1
	if r >= utf8.RuneSelf {
		r, n = utf8.DecodeRune(t.text[t.pos:])
	}
	t.start = t.pos
	t.pos += n
	t.end = t.pos
	k := kindOf(r) // kindSep for what is not UTF-8: it reads as U+FFFD
	if k < kindRecord {
		t.set(k)
		return
	}
	t.record = int(k) - kindRecord
	h := records[t.record]
	t.record++
	if h&0x80 != 0 {
		t.pieces = int(h & 0x1F)
		t.piece()
		return
	}
	t.kind = kindWord + h>>6
	t.closed = h&0x20 != 0
	t.plain = false
	t.fold = records[t.record : t.record+int(h&0x1F)]
}

func (t *Tokenizer) set(k uint16) {
	t.plain, t.closed = true, false
	if k >= kindMark {
		t.kind, t.rank = kindMark, uint8(k-kindMark)
		return
	}
	t.kind = uint8(k)
}

// piece looks at the next piece of a character that folds to several, such as
// ㍿, which is 株式会社. All of them stand where the character does.
func (t *Tokenizer) piece() {
	t.pieces--
	h := records[t.record]
	n := int(h & 0x1F)
	t.fold = records[t.record+1 : t.record+1+n]
	t.record += 1 + n
	if h>>5 == 3 {
		r, _ := utf8.DecodeRuneInString(t.fold)
		t.set(kindOf(r))
	} else {
		t.kind, t.closed = h>>5, false
	}
	t.plain = false
}

// begin starts r with the letter looked at.
func (t *Tokenizer) begin(r *run) {
	r.plain = t.plain
	r.start, r.upto, r.end = t.start, t.end, t.end
	r.base, r.marked = 0, t.end-t.start
	if !r.plain {
		r.buf = append(r.buf[:0], t.fold...)
		r.marked = len(r.buf)
	}
	r.marks, r.rank, r.full, r.closed, r.cut = 0, 0, false, t.closed, 0
}

// char reads one character of a script without spaces into r.
func (t *Tokenizer) char(r *run) {
	t.begin(r)
	t.advance()
	for t.mark(r) {
		t.advance()
	}
}

// readWord reads a word of a script with spaces.
func (t *Tokenizer) readWord() {
	r := &t.word
	t.begin(r)
	for {
		if t.pieces == 0 && t.pos < len(t.text) && t.text[t.pos] < utf8.RuneSelf {
			t.readASCII(r)
		}
		t.advance()
		for t.mark(r) {
			t.advance()
		}
		if t.kind != kindWord {
			break
		}
		r.end = t.end
		t.anusvara(r)
		if !r.fits() {
			continue
		}
		t.own(r, false)
		r.before, r.marksBefore = r.base, r.marks
		if r.plain {
			r.base = r.upto - r.start
			r.upto = t.end
		} else {
			r.base = len(r.buf)
			if t.plain {
				r.buf = append(r.buf, t.text[t.start:t.end]...)
			} else {
				r.buf = append(r.buf, t.fold...)
			}
		}
		r.marked = r.size()
		r.marks, r.rank, r.full, r.closed = 0, 0, false, t.closed
	}
	r.fits()
	t.token = t.bytes(r)
	if r.cut > 0 {
		t.token = t.token[:r.cut]
	}
	t.tokStart, t.tokEnd, t.nchars = r.start, r.end, 0
}

// anusvara writes the last letter of r as ं on the one before, when it is a
// nasal without a vowel and the letter looked at is a stop of its group: Hindi
// writes both हिन्दी and हिंदी, सम्बन्ध and संबंध. जन्म and अन्न have no such
// letter after the nasal and stay.
func (t *Tokenizer) anusvara(r *run) {
	const letter, virama = len("न"), "\u094D"
	if r.marks != 1 || r.base == 0 || r.cut > 0 || r.size()-r.base != letter+len(virama) {
		return
	}
	b := t.bytes(r)[r.base:]
	if string(b[letter:]) != virama {
		return
	}
	nasal, _ := utf8.DecodeRune(b)
	next := rune(0)
	if t.plain {
		next, _ = utf8.DecodeRune(t.text[t.start:t.end])
	} else {
		next, _ = utf8.DecodeRuneInString(t.fold)
	}
	switch nasal {
	case 'ङ', 'ञ', 'ण', 'न', 'म':
	default:
		return
	}
	if next < nasal-4 || next >= nasal {
		return // the four stops of a group stand right before its nasal
	}
	t.own(r, true)
	r.buf = r.buf[:r.base]
	r.base, r.marks = r.before, r.marksBefore
	if r.marks < maxMarks {
		r.buf = append(r.buf, "ं"...)
		r.marks++
	}
}

// readASCII adds to r the letters and digits of ASCII that come next.
func (t *Tokenizer) readASCII(r *run) {
	i, text := t.pos, t.text
	if r.plain && r.upto == i {
		for i < len(text) && ascii[text[i]] == asciiPlain {
			i++
		}
		if i == t.pos {
			return
		}
		fits := r.fits()
		t.pos, r.upto, r.end = i, i, i
		if !fits {
			return
		}
	} else {
		if c := ascii[text[i]]; c != asciiPlain && c != asciiUpper {
			return
		}
		fits := r.fits()
		if fits {
			t.own(r, true)
		}
		for ; i < len(text); i++ {
			c := text[i]
			if k := ascii[c]; k == asciiUpper {
				c += 'a' - 'A'
			} else if k != asciiPlain {
				break
			}
			if fits && len(r.buf) <= maxToken {
				r.buf = append(r.buf, c)
			}
		}
		t.pos, r.end = i, i
		if !fits {
			return
		}
	}
	n := r.size()
	if n > maxToken {
		r.cut = maxToken // every letter of the run fits up to there
	}
	r.base, r.marked = n-1, n
	r.marks, r.rank, r.full, r.closed = 0, 0, false, false
}

// fits reports whether r still takes letters. Once the last letter with its
// marks does not fit in maxToken, the word ends before it, and what follows is
// read and left out.
func (r *run) fits() bool {
	if r.cut == 0 && r.size() > maxToken {
		r.cut = r.base
	}
	return r.cut == 0
}

// own gives r bytes of its own, when what is added next does not follow in
// text or change is set.
func (t *Tokenizer) own(r *run, change bool) {
	if r.plain && (change || !t.plain || t.start != r.upto) {
		r.plain = false
		r.buf = append(r.buf[:0], t.text[r.start:r.upto]...)
	}
}

// mark takes what is looked at into the last letter of r, if it is a mark or
// nothing at all, and reports whether it was.
//
// Texts that Unicode calls equal, such as й in one character or in two, must
// give the same bytes. So a mark that stays is written in the decomposed form
// and in the canonical order, and one that makes another letter does so
// wherever it stands among the marks of the letter.
func (t *Tokenizer) mark(r *run) bool {
	switch t.kind {
	default:
		return false
	case kindDrop:
	case kindCompose:
		if r.cut == 0 && !r.closed {
			t.compose(r)
		}
	case kindMark:
		if r.cut == 0 {
			t.keep(r, t.rank)
		}
	case kindJamo:
		// The vowel or the last consonant of a Korean syllable.
		last, _ := utf8.DecodeRune(t.bytes(r)[r.base:r.marked])
		if !hangul(last) {
			return false
		}
		jamo, _ := utf8.DecodeRune(t.text[t.start:t.end])
		if s := syllable(last, jamo); s != 0 && r.marks == 0 {
			t.replace(r, s)
		} else {
			t.keep(r, 0)
		}
	}
	r.end = t.end
	return true
}

// compose makes another letter of the last one and the mark looked at, as и
// and a breve make й, if they do.
func (t *Tokenizer) compose(r *run) {
	b := t.bytes(r)[r.base:r.marked]
	if b[len(b)-1] < utf8.RuneSelf {
		return
	}
	last, _ := utf8.DecodeLastRune(b)
	mark := rune(0)
	if t.plain {
		mark, _ = utf8.DecodeRune(t.text[t.start:t.end])
	} else {
		mark, _ = utf8.DecodeRuneInString(t.fold)
	}
	key := uint32(last)<<16 | uint32(mark)
	lo, hi := 0, len(pairs)
	for lo < hi {
		if m := int(uint(lo+hi) >> 1); pairs[m].key < key {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if last > 0xFFFF || lo == len(pairs) || pairs[lo].key != key {
		return
	}
	t.replace(r, rune(pairs[lo].to))
	r.closed = true
}

// replace writes another letter over the last one. It has as many bytes: gen
// checks that.
func (t *Tokenizer) replace(r *run, to rune) {
	t.own(r, true)
	utf8.EncodeRune(r.buf[r.marked-utf8.RuneLen(to):r.marked], to)
}

// keep adds the mark looked at to the last letter of r, in its place among the
// marks. Of more than maxMarks, the first in the canonical order stay. A second
// virama of Malayalam is not added: ൻ folds to ന and one, and ൻ്റ is another way
// to write ന്റ.
func (t *Tokenizer) keep(r *run, rank uint8) {
	if r.full {
		return
	}
	last := rank == 0 || rank >= r.rank
	if last && r.marks == maxMarks {
		// A mark of rank 0 starts a new order after it, of which nothing
		// fits.
		r.full = rank == 0
		return
	}
	b := t.bytes(r)
	at := len(b)
	for !last && at > r.marked {
		m, n := utf8.DecodeLastRune(b[r.marked:at])
		if rankOf(m) <= rank {
			break
		}
		at -= n
	}
	if at > r.marked && string(b[at-len(chilluVirama):at]) == chilluVirama && t.is(chilluVirama) {
		return
	}
	t.own(r, !last)
	if r.plain {
		r.upto = t.end
		r.marks++
		r.rank = rank
		return
	}
	n := t.end - t.start
	if t.plain {
		r.buf = append(r.buf, t.text[t.start:t.end]...)
	} else {
		n = len(t.fold)
		r.buf = append(r.buf, t.fold...)
	}
	if last {
		r.marks++
		r.rank = rank
		return
	}
	// Move what comes after the mark behind it.
	var m [utf8.UTFMax]byte
	copy(m[:], r.buf[len(r.buf)-n:])
	copy(r.buf[at+n:], r.buf[at:len(r.buf)-n])
	copy(r.buf[at:], m[:n])
	if r.marks < maxMarks {
		r.marks++
		return
	}
	_, n = utf8.DecodeLastRune(r.buf)
	r.buf = r.buf[:len(r.buf)-n]
}

// chilluVirama is the mark of Malayalam that says a letter has no vowel.
const chilluVirama = "\u0D4D"

// is reports whether what is looked at is s in the index.
func (t *Tokenizer) is(s string) bool {
	if t.plain {
		return string(t.text[t.start:t.end]) == s
	}
	return t.fold == s
}

func rankOf(mark rune) uint8 {
	if k := kindOf(mark); k >= kindMark && k < kindRecord {
		return uint8(k - kindMark)
	}
	return 0 // a part of a Korean syllable
}

func hangul(r rune) bool {
	return r >= 0xAC00 && r <= 0xD7A3 || r >= 0x1100 && r <= 0x11FF ||
		r >= 0xA960 && r <= 0xA97C || r >= 0xD7B0 && r <= 0xD7FB
}

// syllable returns the Korean syllable of r and the jamo after it, or 0.
func syllable(r, jamo rune) rune {
	const s, l, v, t = 0xAC00, 0x1100, 0x1161, 0x11A7
	switch {
	case r >= l && r < l+19 && jamo >= v && jamo < v+21:
		return s + ((r-l)*21+(jamo-v))*28
	case r >= s && r < s+19*21*28 && (r-s)%28 == 0 && jamo > t && jamo < t+28:
		return r + jamo - t
	}
	return 0
}

// Unspaced reports whether r is, or first folds to, a letter of a script written
// without spaces, whose text is cut into every two characters.
func Unspaced(r rune) bool {
	k := kindOf(r)
	if k < kindRecord {
		return k == kindShort || k == kindJamo
	}
	at := int(k) - kindRecord
	h := records[at]
	if h&0x80 == 0 {
		return h&0x40 != 0
	}
	at++
	for range h & 0x1F {
		if p := records[at] >> 5; p == kindWord || p == kindShort {
			return p == kindShort
		}
		at += 1 + int(records[at]&0x1F)
	}
	return false
}

// AppendFold appends what r is in the index when it stands alone, which is
// nothing for a separator and a character that is left out.
func AppendFold(dst []byte, r rune) []byte {
	k := kindOf(r)
	if k < kindRecord {
		if k == kindSep || k == kindDrop || k == kindCompose {
			return dst
		}
		return utf8.AppendRune(dst, r)
	}
	at := int(k) - kindRecord
	h := records[at]
	at++
	if h&0x80 == 0 {
		return append(dst, records[at:at+int(h&0x1F)]...)
	}
	for range h & 0x1F {
		n := int(records[at] & 0x1F)
		if p := records[at+1 : at+1+n]; records[at]>>5 != 3 || stays(p) {
			dst = append(dst, p...)
		}
		at += 1 + n
	}
	return dst
}

func stays(mark string) bool {
	r, _ := utf8.DecodeRuneInString(mark)
	return kindOf(r) >= kindMark
}
