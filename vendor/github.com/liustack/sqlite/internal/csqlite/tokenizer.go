// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"fmt"

	"github.com/liustack/sqlite/internal/chinese"
	"github.com/liustack/sqlite/internal/multilingual"
)

// A Tokenizer cuts the text of the tables of FTS5 made with its name. FTS5
// uses one from one call at a time, on the goroutine that runs the C.
type Tokenizer interface {
	// Tokenize gives out each token of text, in the order they stand in
	// it. text is SQLite's memory: it holds until Tokenize returns, and
	// must not be changed or kept. flags are FTS5's (Tokenize*). An error
	// fails the statement (tokenizerFailure), with its text as the reason.
	Tokenize(text []byte, flags int, out *Tokens) error
}

// FTS5_TOKENIZE_* (sqlite3.h): why FTS5 asks for the tokens of a text.
const (
	TokenizeQuery    = 1 // a string of a MATCH query
	TokenizePrefix   = 2 // with TokenizeQuery: the last token is a prefix
	TokenizeDocument = 4 // a row is written, deleted or checked
	TokenizeAux      = 8 // a function such as highlight() asks where the tokens are
)

// FTS5_TOKEN_COLOCATED (sqlite3.h): the token is at the place of the one
// before it.
const tokenColocated = 1

// MaxToken is FTS5_MAX_TOKEN_SIZE: FTS5 takes no more bytes of a token.
const MaxToken = 32768

// Tokens takes the tokens of one call of Tokenize, and is of no use after
// it.
type Tokens struct {
	sp, a uintptr
	// rc is what FTS5 answered the token it refused: it wants no more, and
	// its answer is the result of the call, whatever Tokenize returns.
	rc uintptr
	// inC says the code that runs is FTS5 taking a token, and not the
	// tokenizer.
	inC bool
}

// Add gives FTS5 a token, cut from the bytes start to end of the text, and
// reports whether FTS5 wants more. colocated puts it at the place of the
// token before it. FTS5 copies the token. Past MaxToken bytes it is cut
// short, as FTS5 cuts it.
func (t *Tokens) Add(token []byte, start, end int, colocated bool) bool {
	if t.rc != OK || t.a == 0 {
		return false
	}
	// The shadow stack has room for a token, which is far below big.
	return t.give(copy(bytesAt(t.sp, min(len(token), MaxToken)), token), start, end, colocated)
}

// AddString is Add for a token that is a string.
func (t *Tokens) AddString(token string, start, end int, colocated bool) bool {
	if t.rc != OK || t.a == 0 {
		return false
	}
	return t.give(copy(bytesAt(t.sp, min(len(token), MaxToken)), token), start, end, colocated)
}

// give hands FTS5 the n bytes staged at the shadow pointer.
func (t *Tokens) give(n, start, end int, colocated bool) bool {
	var tflags uintptr
	if colocated {
		tflags = tokenColocated
	}
	t.inC = true
	r := go_fts5_token(t.sp+stageRoom(n), t.a, tflags, t.sp, uintptr(n), uintptr(start), uintptr(end))
	t.inC = false
	if int32(r) != OK {
		// FTS5 asks for no more: it has what it wanted, or it failed.
		t.rc = r
		return false
	}
	return true
}

// tokenizerReg is a tokenizer by its name, as a connection has it.
type tokenizerReg struct {
	name string
	// make gives the tokenizer of a table from the arguments after the
	// name in its tokenize=.
	make func(args []string) (Tokenizer, error)
	// own says the registration is of one connection, which gives it back
	// as it closes. The driver's own are of every connection.
	own bool
}

// tokenizerInst is the tokenizer of one table on one connection.
type tokenizerInst struct {
	t    Tokenizer
	name string
	out  Tokens
}

var (
	tokenizerRegs table[tokenizerReg]
	tokenizers    table[tokenizerInst]
)

// builtinTokenizers are the registrations every connection has, those the
// replica opens for itself included: without its tokenizer a table can be
// neither searched, nor written, nor checked (PRAGMA integrity_check).
var builtinTokenizers = []uintptr{
	tokenizerRegs.add(&tokenizerReg{name: multilingual.Name, make: makeMultilingual}),
	tokenizerRegs.add(&tokenizerReg{name: chinese.Name, make: makeChinese}),
}

// tokenizing runs before each text is cut. It is a variable so that a test
// can make it panic.
var tokenizing func(text []byte)

// createTokenizers gives FTS5 on the connection the tokenizers of the driver.
func (c *Conn) createTokenizers() int32 {
	for _, reg := range builtinTokenizers {
		a := c.args()
		z := a.str(tokenizerRegs.get(reg).name)
		if r := int32(go_create_tokenizer(a.top, c.db, z, reg)); r != OK {
			return r
		}
	}
	return OK
}

// CreateTokenizer gives FTS5 on the connection the tokenizer name, for
// tables made with tokenize='name args...': make gives the tokenizer of a
// table from its args, each time a connection first needs it. A later one
// of the same name takes its place. The caller checks the name.
func (c *Conn) CreateTokenizer(name string, make func(args []string) (Tokenizer, error)) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if len(name) > maxName {
		return &Error{code: 21, msg: "tokenizer name too long"}
	}
	reg := tokenizerRegs.add(&tokenizerReg{name: name, make: make, own: true})
	a := c.args()
	z := a.str(name)
	r := int32(go_create_tokenizer(a.top, c.db, z, reg))
	if r != OK {
		// FTS5 drops a tokenizer it refused without a word.
		tokenizerRegs.remove(reg)
	}
	return c.err(int(r))
}

// host_tok_destroy gives back the registration of a connection that closes.
func host_tok_destroy(sp, reg uintptr) {
	defer failQuiet(sp)
	if tokenizerRegs.get(reg).own {
		tokenizerRegs.remove(reg)
	}
}

// host_tok_create makes the instance for a table made with the tokenizer of
// reg. FTS5 makes the instance as a connection first needs it, which may be
// in the middle of a write, after the row is in the table and before it is
// in the index: see tokenizerFailure.
func host_tok_create(sp, reg, argv, argc, tok uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteNoMem)
	r := tokenizerRegs.get(reg)
	// making says the code that runs is the tokenizer's: a panic in it
	// leaves the C whole, and is the error of the statement.
	making := true
	defer func() {
		if making {
			tokenizerFailed(sp, fmt.Sprintf("panic in the tokenizer %s: %v", r.name, panicked(recover())))
			ret = tokenizerFailure(sp)
		}
	}()
	var args []string
	for i := range int(int32(argc)) {
		args = append(args, cstring(*(*uintptr)(at(argv + uintptr(i)*8))))
	}
	t, err := r.make(args)
	making = false
	switch {
	case err != nil:
		tokenizerFailed(sp, err.Error())
		return tokenizerFailure(sp)
	case t == nil:
		tokenizerFailed(sp, fmt.Sprintf("the tokenizer %s made no tokenizer", r.name))
		return tokenizerFailure(sp)
	}
	*(*uintptr)(at(tok)) = tokenizers.add(&tokenizerInst{t: t, name: r.name})
	return OK
}

func host_tok_delete(sp, tok uintptr) {
	defer failQuiet(sp)
	tokenizers.remove(tok)
}

// host_tok_tokenize cuts the text of a (struct host_tok_args of
// engine/host.h) and gives FTS5 its tokens.
func host_tok_tokenize(sp, tok, a uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteNoMem)
	inst := tokenizers.get(tok)
	out := &inst.out
	// A panic of the tokenizer leaves the C whole: it is the error of the
	// statement. One while FTS5 takes a token is the driver's or the
	// runtime's, and failWith's.
	cutting := true
	defer func() {
		out.a = 0
		if cutting && !out.inC {
			tokenizerFailed(sp, fmt.Sprintf("panic in the tokenizer %s: %v", inst.name, panicked(recover())))
			ret = tokenizerFailure(sp)
		}
	}()
	out.sp, out.a, out.rc, out.inC = sp, a, OK, false
	text := bytesAt(*(*uintptr)(at(a + 16)), int(*(*int32)(at(a + 24))))
	if tokenizing != nil {
		tokenizing(text)
	}
	err := inst.t.Tokenize(text, int(*(*int32)(at(a + 28))), out)
	cutting = false
	switch {
	case out.rc != OK:
		// What FTS5 answered goes back to it as it is, whatever the
		// tokenizer made of it.
		return out.rc
	case err != nil:
		tokenizerFailed(sp, err.Error())
		return tokenizerFailure(sp)
	}
	return OK
}

// multilingualTokenizer is multilingual1 for FTS5.
type multilingualTokenizer struct {
	t         multilingual.Tokenizer
	camelCase bool
}

// makeMultilingual makes the tokenizer of a table made with
// tokenize='multilingual1', or with camelcase after it. An argument it does
// not know is of a newer version of the driver, which cuts the text in
// another way.
func makeMultilingual(args []string) (Tokenizer, error) {
	args, camelCase := multilingual.TakeCamelCase(args)
	if len(args) != 0 {
		return nil, fmt.Errorf("this version of the driver does not know the argument %q of the tokenizer %s", args[0], multilingual.Name)
	}
	return &multilingualTokenizer{camelCase: camelCase}, nil
}

func (m *multilingualTokenizer) Tokenize(text []byte, flags int, out *Tokens) error {
	query := flags&TokenizeQuery != 0
	m.t.Split = multilingual.NoSplit
	if m.camelCase {
		m.t.Split = multilingual.SplitIndex
		if query {
			m.t.Split = multilingual.SplitQuery
		}
	}
	m.t.Reset(text, query)
	for m.t.Next() {
		token, start, end := m.t.Token()
		if !out.Add(token, start, end, m.t.Colocated()) {
			break
		}
	}
	return nil
}

// chineseTokenizer is chinese1 for FTS5.
type chineseTokenizer struct{ t *chinese.Tokenizer }

// makeChinese makes the tokenizer of a table made with tokenize='chinese1',
// or with the name of a set of words of the program after it, and with
// camelcase last. Every
// connection has the name, and the dictionary only in a program that
// imports it: without it, or without the words the table was made with,
// the table fails as one with an argument this version does not know, since
// its rows would be cut into other words than its index holds.
func makeChinese(args []string) (Tokenizer, error) {
	d, camelCase, err := chinese.Lookup(args)
	if err != nil {
		return nil, err
	}
	t := d.Tokenizer()
	t.CamelCase = camelCase
	return &chineseTokenizer{t}, nil
}

func (c *chineseTokenizer) Tokenize(text []byte, flags int, out *Tokens) error {
	c.t.Reset(text, flags&TokenizeQuery != 0)
	for c.t.Next() {
		token, start, end := c.t.Token()
		if !out.Add(token, start, end, c.t.Colocated()) {
			break
		}
	}
	return nil
}

// tokenizerFailed keeps why the tokenizer failed for the error of the call
// (errOf).
func tokenizerFailed(sp uintptr, msg string) {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		v.(*stack).tokenizerErr = msg
	}
}

// tokenizerFailure is what a failed tokenizer returns to FTS5. FTS5 may ask
// for tokens in the middle of a write, after the row is in the table and
// before it is in the index, and a statement that writes one row of a
// virtual table has no statement journal. So the failure is SQLITE_NOMEM:
// SQLite then rolls back what the statement did, or the whole transaction
// when it cannot undo the statement alone, where a plain error would leave
// the row without its index.
//
// Two cases need no such thing, and get a plain error, which fails the
// statement and nothing else. The statements of a batch each run in a
// savepoint, which the driver rolls back for one the tokenizer failed
// (Stmt.Kept), so the writes of the other callers of the batch commit. And
// a statement that writes nothing has nothing to leave half done, so a
// search that fails in a transaction leaves the transaction as it was.
func tokenizerFailure(sp uintptr) uintptr {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		if st := v.(*stack); st.merges || st.reads {
			return sqliteError
		}
	}
	return sqliteNoMem
}
