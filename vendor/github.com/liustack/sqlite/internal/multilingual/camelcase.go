// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package multilingual

// CamelCase is the argument of a tokenizer that cuts identifiers written in
// camelCase into their parts: tokenize='multilingual1 camelcase'.
const CamelCase = "camelcase"

// Split says what a tokenizer gives for a word written in camelCase, such as
// NewDetectorConfig.
type Split uint8

const (
	// NoSplit gives the word, as multilingual1 does.
	NoSplit Split = iota
	// SplitIndex gives its parts (new, detector, config), each at a place of
	// its own, and the whole word at the place of the first part, for the
	// text of a row.
	SplitIndex
	// SplitQuery gives its parts only, for a string of a query: FTS5 takes
	// them as a phrase, which finds the parts in the index.
	SplitQuery
)

// CaseParts gives where a word of letters and digits, as it stands in the
// text, is cut into the parts of an identifier written in camelCase: the
// offsets of the parts after the first, in order. A word with a byte that is
// not an ASCII letter or digit has no parts.
//
// A part starts at an upper case letter that follows a lower case letter or a
// digit (parse|URL, utf8|Decode), or that follows an upper case letter and is
// followed by a lower case one (HTTP|Server), as Rails cuts a name with
// underscore. Digits stay with the letters around them (sqlite3). A run of
// upper case letters keeps an s after it that ends the word or comes before
// an upper case letter: URLs, get|IDs|By|Name.
//
// The rules are frozen with those of the tokenizers that use them.
func CaseParts(word []byte) []int { return appendCaseParts(nil, word) }

func appendCaseParts(at []int, word []byte) []int {
	for _, c := range word {
		if ascii[c] != asciiPlain && ascii[c] != asciiUpper {
			return at
		}
	}
	upper := func(i int) bool { return i < len(word) && ascii[word[i]] == asciiUpper }
	lower := func(i int) bool { return i < len(word) && word[i] >= 'a' && word[i] <= 'z' }
	for i := 1; i < len(word); i++ {
		switch {
		case !upper(i):
		case ascii[word[i-1]] == asciiPlain: // a lower case letter or a digit
			at = append(at, i)
		case lower(i+1) && !(word[i+1] == 's' && (i+2 == len(word) || upper(i+2))):
			at = append(at, i)
		}
	}
	return at
}

// split starts giving the parts of the word just read, when it has some.
func (t *Tokenizer) split() {
	r := &t.word
	if t.Split == NoSplit || r.cut > 0 {
		return
	}
	t.parts = appendCaseParts(t.parts[:0], t.text[r.start:r.end])
	if len(t.parts) == 0 {
		return
	}
	// The word is ASCII, so its token is its text in lower case, byte for
	// byte.
	t.whole, t.wholeStart = t.token, r.start
	t.step = 0
	t.givePart(0)
}

// givePart makes part i of the word the token.
func (t *Tokenizer) givePart(i int) {
	from, to := 0, len(t.whole)
	if i > 0 {
		from = t.parts[i-1]
	}
	if i < len(t.parts) {
		to = t.parts[i]
	}
	t.token, t.tokStart, t.tokEnd = t.whole[from:to:to], t.wholeStart+from, t.wholeStart+to
	t.part, t.colocated = i+1, false
}

// queued moves to what is still to be given of a word with parts, and reports
// whether there was any.
func (t *Tokenizer) queued() bool {
	if t.whole == nil {
		return false
	}
	t.step++
	next := t.step // the part, from 0
	if t.Split == SplitIndex {
		if t.step == 1 {
			t.token, t.tokStart, t.tokEnd = t.whole, t.wholeStart, t.wholeStart+len(t.whole)
			t.part, t.colocated = 0, true
			return true
		}
		next = t.step - 1
	}
	if next > len(t.parts) {
		t.whole, t.part, t.colocated = nil, 0, false
		return false
	}
	t.givePart(next)
	return true
}

// Colocated reports whether the word Next moved to is a whole word with parts,
// at the place of its first part (FTS5_TOKEN_COLOCATED).
func (t *Tokenizer) Colocated() bool { return t.colocated }

// Part reports which part of a word with parts the word Next moved to is,
// from 1, and how many parts the word has. It is 0 and 0 for a word without
// parts, and for the whole word.
func (t *Tokenizer) Part() (i, of int) {
	if t.part == 0 {
		return 0, 0
	}
	return t.part, len(t.parts) + 1
}

// Whole gives the whole word, in lower case, while Next is at one of its
// parts, and where it is in the text. It is valid as the token is.
func (t *Tokenizer) Whole() (word []byte, start, end int) {
	return t.whole, t.wholeStart, t.wholeStart + len(t.whole)
}

// TakeCamelCase reads the arguments a table gives multilingual1 or chinese1
// after the name: whether the last is camelcase, and the others.
func TakeCamelCase(args []string) (rest []string, camelCase bool) {
	if n := len(args); n > 0 && equalFold(args[n-1], CamelCase) {
		return args[:n-1], true
	}
	return args, false
}

// equalFold compares ASCII without case, as SQLite compares the names of
// options.
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if ascii[x] == asciiUpper {
			x += 'a' - 'A'
		}
		if ascii[y] == asciiUpper {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
