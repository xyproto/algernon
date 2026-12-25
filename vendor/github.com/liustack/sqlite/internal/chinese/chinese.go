// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package chinese cuts text into the words of a full text index with a Chinese
// dictionary: the tokenizer chinese1.
//
// Text is folded as multilingual1 folds it (traditional and simplified
// Chinese, case, accents, fullwidth forms), and a run of letters and digits is
// a word, as there. The rest is cut in two ways at once:
//
//   - Every character of a script written without spaces is a word and has a
//     position of its own. A character is a letter with the marks on it.
//   - A run of Han characters is cut into words with the dictionary, in the one
//     way that is the most probable by the counts of the words, as jieba cuts
//     without its model for unknown words. A word of two characters and more
//     has the position of its first character, and so has every word of the
//     dictionary inside it.
//
// So 他在图书馆 gives 他, 在, 图 with 图书 and 图书馆, 书 with 书馆, and 馆. A
// character comes first, and then the words that start with it, the shortest
// first.
//
// Between two characters of such scripts that something separates, such as a
// comma, and that have no word between them, Separator has a position. Without
// it the phrase of characters 海南 would be found in 黄海、东海、南海.
//
// A string of a MATCH query is one word when the rules above cut all of it into
// exactly one word. Otherwise it is its characters one by one, which FTS5 joins
// into a phrase that finds text with the string as it is. That the string is in
// the dictionary is not enough: 过道 is, but its two characters are more
// probable alone, so no index has it as a word unless inside a longer one.
//
// A string with a * after it (FTS5_TOKENIZE_PREFIX) is cut like any other, and
// FTS5 takes its last word as the start of the words to find. So the tokenizer
// is not told of the *.
//
// The rules and the dictionary are frozen. FTS5 takes a row out of an index by
// cutting its text again, so a change of what any text gives would damage the
// indexes that exist. Such a change is a new tokenizer with a new name.
//
// This package holds no dictionary, so that search and the driver can use it
// and leave the program small. Package jieba has the one of chinese1.
package chinese

import (
	"unicode/utf8"

	"github.com/liustack/sqlite/internal/multilingual"
	"github.com/liustack/sqlite/internal/words"
)

// Name is the name of the tokenizer in the schema of a database. It stands for
// these rules with the dictionary of package jieba, and no others.
const Name = "chinese1"

// Separator is the word that stands between two characters with something
// between them that separates. No text gives it as a word: a control character
// is a part of none.
const Separator = "\x01"

// A Dict is a dictionary to cut with, and maybe words of the program. It never
// changes, and any number of goroutines may use it.
type Dict struct{ cutter *words.Cutter }

// New makes a Dict of a dictionary whose words are folded (see Fold).
func New(d *words.Dict) *Dict { return &Dict{words.New(d)} }

// Tokenizer makes a tokenizer, for one goroutine at a time.
func (d *Dict) Tokenizer() *Tokenizer {
	return &Tokenizer{cutter: d.cutter}
}

// Tokenizer cuts one text at a time. It keeps the memory it needed, some 200 KB
// for the longest text there is.
type Tokenizer struct {
	// CamelCase cuts words written in camelCase into their parts, as
	// multilingual1 camelcase does (multilingual.SplitIndex). It is set before
	// Reset.
	CamelCase bool

	cutter *words.Cutter
	query  bool

	// The text, one word of letters or one character at a time. ahead says
	// that m is at one that is not taken yet.
	m      multilingual.Tokenizer
	ahead  bool
	single bool // it is a character of a script without spaces
	han    rune // that character when it is Han and has no marks, or 0

	after bool // the last one given was a character of such a script
	end   int  // and ended here

	// The part of a run of Han characters that is looked at.
	run     words.Run
	chars   []char
	buf     []byte  // the characters, folded, one after the other
	open    bool    // the run goes on after chars
	settled int     // so many of them have their words
	at      int     // the next one to give
	piece   int     // the end of the piece the last one given is in
	inside  []int32 // the ends of the words still to be given at the last one
	whole   bool    // a query that is one word

	token            []byte
	tokStart, tokEnd int
	kind             uint8
	// Of a run of letters and digits given, as multilingual gives it.
	lettersColocated bool
	part, parts      int
	size             int // of the piece the character given starts, or 0
}

// char is a Han character of a run.
type char struct {
	at         int // in buf
	start, end int // in the text
}

// The kinds of words a tokenizer gives.
const (
	letters   = iota // a run of letters and digits
	character        // a character of a script without spaces
	word             // a word of the dictionary
	separator
)

var separatorToken = []byte(Separator)

// Reset starts text. query says that the text is a string of a MATCH query.
// The tokenizer reads text until Next returns false or Reset is called again,
// and never writes it.
func (t *Tokenizer) Reset(text []byte, query bool) {
	t.query, t.whole, t.after = query, false, false
	t.token, t.kind = nil, letters
	t.chars, t.settled, t.at, t.inside = t.chars[:0], 0, 0, nil
	t.m.Split = multilingual.NoSplit
	if t.CamelCase {
		t.m.Split = multilingual.SplitIndex
		if query {
			t.m.Split = multilingual.SplitQuery
		}
	}
	t.m.Reset(text, false)
	t.read()
	if query && t.han != 0 {
		t.start()
		n := len(t.chars)
		t.whole = !t.open && !t.ahead && n > 1 && t.run.Cut(true) == n && t.run.End(0) == n
	}
}

// Token returns the word Next moved to and where it is in the text, in bytes.
// token is valid until the next call of Next or Reset. It may be a part of the
// text itself and must not be written to. start is never less than that of the
// word before.
func (t *Tokenizer) Token() (token []byte, start, end int) {
	return t.token, t.tokStart, t.tokEnd
}

// Colocated reports whether the word Next moved to has the position of the word
// before it (FTS5_TOKEN_COLOCATED). The first word of a text never does.
func (t *Tokenizer) Colocated() bool {
	return t.kind == word && !t.whole || t.kind == letters && t.lettersColocated
}

// Next moves to the next word and reports whether there is one.
func (t *Tokenizer) Next() bool {
	t.size = 0
	if t.whole {
		if t.at > 0 {
			t.token, t.whole = nil, false
			return false
		}
		t.at = len(t.chars)
		t.settled = t.at
		t.give(0, t.at, word)
		return true
	}
	if len(t.inside) > 0 && int(t.inside[0]) <= t.piece {
		t.give(t.at-1, int(t.inside[0]), word)
		t.inside = t.inside[1:]
		return true
	}
	t.inside = nil
	if t.at == t.settled && len(t.chars) > 0 {
		t.goOn()
	}
	if t.at < t.settled {
		t.next()
		return true
	}
	if !t.ahead {
		t.read()
	}
	if !t.ahead {
		t.token, t.kind = nil, letters
		return false
	}
	token, start, end := t.m.Token()
	switch {
	case t.after && t.single && t.m.Apart():
		// What separates may be a part of the symbol before or after, such
		// as ㈱, and then there is nothing between the two.
		t.token, t.tokStart, t.tokEnd, t.kind = separatorToken, min(t.end, start), start, separator
		t.after = false
	case t.han != 0:
		t.start()
		t.next()
	default:
		t.token, t.tokStart, t.tokEnd, t.kind = token, start, end, letters
		t.lettersColocated = t.m.Colocated()
		t.part, t.parts = t.m.Part()
		if t.single {
			t.kind = character
		}
		t.after, t.end, t.ahead = t.single, end, false
	}
	return true
}

// read looks at the next word of letters or character.
func (t *Tokenizer) read() {
	t.ahead, t.han = t.m.NextSingle(), 0
	if !t.ahead {
		return
	}
	n, first := t.m.Chars()
	if t.single = n == 1; t.single {
		// A Han character with a mark that stays on it is in no word.
		if r, size := utf8.DecodeRune(first); size == len(first) && isHan(r) {
			t.han = r
		}
	}
}

// start starts a run with the character looked at.
func (t *Tokenizer) start() {
	t.run.Reset(t.cutter)
	t.chars, t.buf = t.chars[:0], t.buf[:0]
	t.add()
	t.fill()
}

func (t *Tokenizer) add() {
	_, start, end := t.m.Token()
	t.chars = append(t.chars, char{len(t.buf), start, end})
	t.buf = utf8.AppendRune(t.buf, t.han)
	t.run.Add(t.han)
	t.ahead = false
}

// fill reads the characters of the run up to its end or the end of the window,
// and cuts them.
func (t *Tokenizer) fill() {
	for {
		if !t.ahead {
			t.read()
		}
		if t.open = t.ahead && t.han != 0 && !t.m.Apart(); !t.open || len(t.chars) == words.Window {
			break
		}
		t.add()
	}
	t.at, t.piece, t.settled = 0, 0, len(t.chars)
	if !t.query {
		t.settled = t.run.Cut(!t.open)
	}
}

// goOn drops the characters that are given and reads on in the run.
func (t *Tokenizer) goOn() {
	n := t.settled
	rest := t.chars[:copy(t.chars, t.chars[n:])]
	from := len(t.buf)
	if len(rest) > 0 {
		from = rest[0].at
	}
	t.buf = t.buf[:copy(t.buf, t.buf[from:])]
	for i := range rest {
		rest[i].at -= from
	}
	t.chars, t.at, t.settled = rest, 0, 0
	if len(rest) > 0 || t.open {
		t.run.Drop(n)
		t.fill()
	}
}

// next gives the next character of the run.
func (t *Tokenizer) next() {
	i := t.at
	t.at++
	t.give(i, t.at, character)
	t.after, t.end = true, t.chars[i].end
	if !t.query {
		if i == t.piece {
			t.piece = t.run.End(i)
			t.size = t.piece - i
		}
		t.inside = t.run.Words(i)
	}
}

// give gives the characters from i up to end.
func (t *Tokenizer) give(i, end int, kind uint8) {
	to := len(t.buf)
	if end < len(t.chars) {
		to = t.chars[end].at
	}
	t.token, t.kind = t.buf[t.chars[i].at:to:to], kind
	t.tokStart, t.tokEnd = t.chars[i].start, t.chars[end-1].end
}

// isHan reports whether a folded character is Han, by the table and not by
// package unicode, which changes with the version of Go.
func isHan(r rune) bool {
	if r >= 0x4E00 && r <= 0x9FFF {
		return true
	}
	for _, s := range han {
		if r <= s[1] {
			return r >= s[0]
		}
	}
	return false
}

// Part reports which part of a word written in camelCase the run of letters
// and digits Next moved to is, from 1, and how many parts the word has, as
// multilingual.Tokenizer.Part does. It is 0 and 0 for any other word.
func (t *Tokenizer) Part() (i, of int) {
	if t.kind != letters {
		return 0, 0
	}
	return t.part, t.parts
}
