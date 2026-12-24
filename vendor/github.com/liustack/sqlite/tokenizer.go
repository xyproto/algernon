// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/multilingual"
)

// A Tokenizer cuts text into the tokens of an FTS5 table: the words a
// search of the table finds.
//
// It is code of the program inside SQLite, and the driver promises little
// about it. It must give the same tokens for the same text every time, on
// every connection and in every version of the program: FTS5 cuts the text
// of a row again to delete it, and a search finds only the tokens the rows
// gave. It must not wait, and must not use the database: a write runs it
// while it holds the write lock of the file, and a cancelled context does
// not stop it. See docs/guides/full-text-search.md for what goes wrong
// otherwise.
type Tokenizer interface {
	// Tokenize gives add each token of text, in the order they stand in
	// it. The token stands at text[start:end], the bytes highlight() and
	// snippet() mark, and an empty token is text[start:end] itself.
	// colocated puts the token at the place of the one before it, so that
	// a search for either finds the row: the first token cannot be one.
	// start and end are never less than those of the token before, except
	// for a colocated token. why says what FTS5 wants the tokens for.
	//
	// When add returns an error, return it: FTS5 wants no more tokens, or
	// the token broke a rule above. add is of this call only, and of the
	// goroutine that runs it.
	//
	// An error or a panic fails the statement, and nothing the statement
	// wrote stays. Outside a batch of merged writes, a write that fails so
	// ends its whole transaction, as when memory runs out.
	Tokenize(text string, why TokenizeFlag, add func(token string, start, end int, colocated bool) error) error
}

// TokenizeFlag says what FTS5 wants the tokens of a text for.
type TokenizeFlag int

const (
	// TokenizeQuery: the text is a word or a quoted string of a MATCH
	// query.
	TokenizeQuery = TokenizeFlag(csqlite.TokenizeQuery)
	// TokenizePrefix comes with TokenizeQuery when a * follows the text
	// in the query: FTS5 takes the last token as a prefix.
	TokenizePrefix = TokenizeFlag(csqlite.TokenizePrefix)
	// TokenizeDocument: the text is of a row that is written, deleted or
	// checked.
	TokenizeDocument = TokenizeFlag(csqlite.TokenizeDocument)
	// TokenizeAux: a function such as highlight() or snippet() asks where
	// the tokens of a row are.
	TokenizeAux = TokenizeFlag(csqlite.TokenizeAux)
)

// maxTokenizerName is the longest name of a tokenizer.
const maxTokenizerName = 255

// reservedTokenizers are the names of FTS5's own tokenizers and of the
// driver's: a table made with one of them would quietly get the program's.
var reservedTokenizers = []string{"unicode61", "ascii", "porter", "trigram", multilingual.Name, "chinese1"}

type tokenizer struct {
	name string // in lower case: FTS5 compares names without case
	make func(args []string) (csqlite.Tokenizer, error)
}

// WithTokenizer makes newTokenizer the FTS5 tokenizer name on every
// connection of the connector, for tables made with tokenize='name args...'
// (https://sqlite.org/fts5.html#custom_tokenizers). FTS5 asks newTokenizer
// for the tokenizer of each table that names it, on each connection, the
// first time the connection needs it, with the args. It may return the same
// Tokenizer every time: that one is then used from several goroutines at
// once.
//
// Names are compared without case, as FTS5 compares them. A later option of
// the same name takes the place of an earlier one, and the names of FTS5's
// own tokenizers and of the driver's are refused. FTS5 wraps the tokenizer
// as it wraps its own: tokenize='porter name' stems what it gives.
//
// Every connector that opens the database needs the tokenizer: give it to
// Register to have it on all of them. Without it a search of the table and
// a write to it fail with "no such tokenizer".
func WithTokenizer(name string, newTokenizer func(args []string) (Tokenizer, error)) Option {
	return Option{func(o *options) error {
		lower := strings.ToLower(name)
		switch {
		case name == "":
			return errors.New("sqlite: a tokenizer without a name")
		case strings.ContainsRune(name, 0):
			return fmt.Errorf("sqlite: tokenizer %q: a NUL in the name", name)
		case len(name) > maxTokenizerName:
			return fmt.Errorf("sqlite: tokenizer %.20q...: the name is longer than %d bytes", name, maxTokenizerName)
		case newTokenizer == nil:
			return fmt.Errorf("sqlite: tokenizer %s is nil", name)
		}
		for _, r := range reservedTokenizers {
			if lower == r {
				return fmt.Errorf("sqlite: tokenizer %s: the name is taken by FTS5 or by the driver", name)
			}
		}
		make := func(args []string) (csqlite.Tokenizer, error) {
			t, err := newTokenizer(args)
			switch {
			case err != nil:
				return nil, fmt.Errorf("tokenizer %s: %s", name, err)
			case t == nil:
				return nil, fmt.Errorf("tokenizer %s: it made no tokenizer", name)
			}
			return &goTokenizer{name: name, t: t}, nil
		}
		for i := range o.tokenizers {
			if o.tokenizers[i].name == lower {
				o.tokenizers[i].make = make
				return nil
			}
		}
		o.tokenizers = append(o.tokenizers, tokenizer{lower, make})
		return nil
	}}
}

// goTokenizer is a Tokenizer of the program for FTS5.
type goTokenizer struct {
	name string
	t    Tokenizer
}

// tokenizeCall is one call of Tokenize: what its add checks and keeps.
type tokenizeCall struct {
	name       string
	text       string
	out        *csqlite.Tokens
	over       atomic.Bool // Tokenize returned
	any        bool        // a token was added
	start, end int         // of the last token that is not colocated
	err        error       // the first failure of add
}

var errTokensEnough = errors.New("sqlite: FTS5 needs no more tokens")

// Tokenize runs the program's tokenizer on a copy of the text, so that it
// can neither change nor keep SQLite's memory.
func (g *goTokenizer) Tokenize(text []byte, flags int, out *csqlite.Tokens) error {
	c := &tokenizeCall{name: g.name, text: string(text), out: out}
	// Also after a panic: the add of this call must not reach a later one.
	defer c.over.Store(true)
	err := g.t.Tokenize(c.text, TokenizeFlag(flags), c.add)
	switch {
	case c.err != nil && c.err != errTokensEnough:
		// A token that broke a rule fails the call, whatever the
		// tokenizer made of the error add gave it.
		return c.err
	case err != nil && err != errTokensEnough:
		return fmt.Errorf("tokenizer %s: %s", g.name, err)
	}
	return nil
}

// add checks a token and gives it to FTS5. What it refuses could make
// highlight() read past the text, or mark the wrong bytes.
func (c *tokenizeCall) add(token string, start, end int, colocated bool) error {
	switch {
	case c.over.Load():
		return fmt.Errorf("sqlite: tokenizer %s: add called after Tokenize returned", c.name)
	case c.err != nil:
		return c.err
	case start < 0 || start >= end || end > len(c.text):
		c.err = fmt.Errorf("tokenizer %s: token %.40q at %d to %d of a text of %d bytes: want 0 <= start < end <= the length", c.name, token, start, end, len(c.text))
	case colocated && !c.any:
		c.err = fmt.Errorf("tokenizer %s: token %.40q: the first token of a text cannot be colocated", c.name, token)
	case !colocated && c.any && (start < c.start || end < c.end):
		c.err = fmt.Errorf("tokenizer %s: token %.40q at %d to %d after one at %d to %d: start and end never go back", c.name, token, start, end, c.start, c.end)
	}
	if c.err != nil {
		return c.err
	}
	if token == "" {
		token = c.text[start:end]
	}
	if !colocated {
		c.start, c.end = start, end
	}
	c.any = true
	if !c.out.AddString(token, start, end, colocated) {
		c.err = errTokensEnough
	}
	return c.err
}
