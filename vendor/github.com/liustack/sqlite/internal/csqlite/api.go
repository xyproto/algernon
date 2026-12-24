// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"unsafe"

	// A Go newer than the one the engine was checked with stops the build.
	_ "github.com/liustack/sqlite/internal/goversion"
)

// The C API of SQLite for the driver. A Conn and its statements are used by
// one goroutine at a time. Strings and out-parameters of a call go on the
// connection's shadow stack, below the shadow pointer the call gets, so a
// call allocates no C memory.

// Result codes and flags of sqlite3.h.
const (
	OK   = 0
	Row  = 100
	Done = 101

	OpenReadOnly     = 0x00000001
	OpenReadWrite    = 0x00000002
	OpenCreate       = 0x00000004
	OpenURI          = 0x00000040
	OpenMemory       = 0x00000080
	OpenNoMutex      = 0x00008000
	OpenFullMutex    = 0x00010000
	OpenSharedCache  = 0x00020000
	OpenPrivateCache = 0x00040000
	OpenExResCode    = 0x02000000

	TypeInteger = 1
	TypeFloat   = 2
	TypeText    = 3
	TypeBlob    = 4
	TypeNull    = 5
)

// Error is a result code of SQLite with its message.
type Error struct {
	code int // the extended result code
	msg  string
	err  error // what is under it, or nil
}

// NewError is an error of the extended result code code with the message
// msg, and cause under it (nil for none).
func NewError(code int, msg string, cause error) *Error {
	return &Error{code: code, msg: msg, err: cause}
}

func (e *Error) Error() string { return fmt.Sprintf("sqlite: %s (%d)", e.msg, e.code) }

// Unwrap is what is under the error: the error that made it, or nil.
func (e *Error) Unwrap() error { return e.err }

// Code is the primary result code, as SQLITE_CONSTRAINT.
func (e *Error) Code() int { return e.code & 0xff }

// ExtendedCode is the extended result code, as SQLITE_CONSTRAINT_UNIQUE. For
// an error that has no extended code it is the primary code.
func (e *Error) ExtendedCode() int { return e.code }

// ErrCollationPanic is under the error of a statement in which a Go collation
// panicked.
var ErrCollationPanic = errors.New("panic in a Go collation")

var initOnce sync.Once
var initErr error

func start() error {
	initOnce.Do(func() {
		s, err := newStack()
		if err != nil {
			initErr = err
			return
		}
		defer s.free()
		if r := int32(go_init(s.sp())); r != OK {
			initErr = &Error{code: int(r), msg: errstr(s.sp(), int(r))}
		}
	})
	return initErr
}

func errstr(sp uintptr, code int) string { return cstring(sqlite3_errstr(sp, uintptr(code))) }

// LibVersion is the version of the SQLite in the engine.
func LibVersion() (string, error) {
	if err := start(); err != nil {
		return "", err
	}
	s, err := newStack()
	if err != nil {
		return "", err
	}
	defer s.free()
	return cstring(sqlite3_libversion(s.sp())), nil
}

// Conn is a connection to a database.
type Conn struct {
	st *stack
	sp uintptr
	db uintptr
	// changed says a statement prepared on the connection changes it
	// (ChangesConn). SQLite applies some of them as it prepares them, such as
	// a PRAGMA that sets a flag, so this holds whatever became of the
	// statement.
	changed bool
	// justChanged says the last Prepare was of such a statement, whether it
	// failed or not.
	justChanged bool
	// failedOnMain says the last Prepare failed after goClassify saw nothing
	// but reads and writes of tables of main (PrepareFailedOnMain).
	failedOnMain bool
	// spent says a call on the connection failed with SQLITE_NOMEM,
	// SQLITE_IOERR or SQLITE_FULL (Spent).
	spent bool
	// stmts counts the statements of Prepare not yet finalized
	// (SetAuthorizer).
	stmts int
	// watch says the calls into SQLite that may commit note whether they
	// did (WatchCommits), and saw that one did since TakeCommitted.
	watch, saw bool
}

// WatchCommits makes each call into SQLite that may commit (a step, a
// reset, a finalize, an Exec) note whether it committed, until it is
// turned off: a call after which the connection wrote pages to its files
// and has no write transaction open. Every commit in WAL mode writes a
// frame, also one with no page changed (it writes page 1), and the pager
// counts each frame it writes for the connection that writes it
// (SQLITE_DBSTATUS_CACHE_WRITE), so no commit of the connection goes
// unseen. A write transaction that spilled pages and is still open is no
// commit. One that spilled and then rolled back in the same call counts as
// one: a wait too many, never one too few. Writes of the temporary or an
// attached database count too. Off, each such call costs a test of a
// field. It clears what was seen.
func (c *Conn) WatchCommits(on bool) { c.watch, c.saw = on, false }

// TakeCommitted says whether a call into SQLite committed on the
// connection since WatchCommits or the last TakeCommitted, as WatchCommits
// says, and clears it.
func (c *Conn) TakeCommitted() bool {
	saw := c.saw
	c.saw = false
	return saw
}

// pagesWritten is the count of pages the connection wrote to its files
// (SQLITE_DBSTATUS_CACHE_WRITE), or -1 on a broken connection.
func (c *Conn) pagesWritten() int64 {
	if c.brokenErr() != nil {
		return -1
	}
	a := c.args()
	cur, hi := a.word(), a.word()
	sqlite3_db_status64(a.top, c.db, 9, cur, hi, 0) // SQLITE_DBSTATUS_CACHE_WRITE
	return *(*int64)(at(cur))
}

// noteCommit notes a call into SQLite that committed (WatchCommits), given
// the pages written before it.
func (c *Conn) noteCommit(before int64) {
	if before < 0 || c.brokenErr() != nil {
		return
	}
	if c.pagesWritten() != before && !c.InWrite() {
		c.saw = true
	}
}

// args builds the strings and out-parameters of one call on the shadow
// stack.
type args struct{ top uintptr }

func (c *Conn) args() args { return args{c.sp} }

// str copies s with a NUL after it.
func (a *args) str(s string) uintptr {
	p := a.top
	b := bytesAt(p, len(s)+1)
	copy(b, s)
	b[len(s)] = 0
	a.top = (p + uintptr(len(s)) + 1 + 15) &^ 15
	return p
}

// bytes copies b.
func (a *args) bytes(b []byte) uintptr {
	p := a.top
	copy(bytesAt(p, len(b)), b)
	a.top = (p + uintptr(len(b)) + 15) &^ 15
	return p
}

// space is room for n bytes.
func (a *args) space(n int) uintptr {
	p := a.top
	a.top = (p + uintptr(n) + 15) &^ 15
	return p
}

// word is room for one out-parameter, zeroed.
func (a *args) word() uintptr {
	p := a.top
	*(*uintptr)(at(p)) = 0
	a.top += 16
	return p
}

// big is the largest string or blob passed on the shadow stack: a larger one
// is passed from malloc'd memory.
const big = 1 << 20

// maxName is the longest file name, VFS name or schema name passed on the
// shadow stack. Real paths are a few KiB at most.
const maxName = 1 << 16

// Open opens a connection. It does not take OpenFullMutex: a connection has
// one shadow stack, so two goroutines cannot run on it at once, and a mutex
// of SQLite could not tell them apart.
func Open(name string, flags int, vfs string) (*Conn, error) {
	return OpenAllowed(name, flags, vfs, nil)
}

// OpenAllowed is Open for a connection whose files are opened and locked
// with allow given to vfs.OpenGuard and vfs.LockGuard: only this
// connection passes with it.
func OpenAllowed(name string, flags int, vfs string, allow any) (*Conn, error) {
	if flags&OpenFullMutex != 0 {
		return nil, &Error{code: 21, msg: "OpenFullMutex is not supported: a connection is used by one goroutine at a time"}
	}
	if len(name) > maxName || len(vfs) > maxName {
		return nil, &Error{code: 18, msg: "file name too long"}
	}
	if err := start(); err != nil {
		return nil, err
	}
	st, err := newStack()
	if err != nil {
		return nil, err
	}
	st.allow = allow
	c := &Conn{st: st, sp: st.sp()}
	a := c.args()
	pdb := a.word()
	zName := a.str(name)
	var zVfs uintptr
	if vfs != "" {
		zVfs = a.str(vfs)
	}
	r := int32(sqlite3_open_v2(a.top, zName, pdb, uintptr(flags|OpenExResCode), zVfs))
	c.db = *(*uintptr)(at(pdb))
	c.st.db = c.db
	if r == OK {
		r = int32(go_classify(c.sp, c.db, c.classifyWord()))
	}
	if r == OK {
		r = int32(go_count_rollbacks(c.sp, c.db, c.st.base+rollbackOffset))
	}
	if r == OK {
		r = c.createTokenizers()
	}
	if r != OK {
		err := c.err(int(r))
		switch {
		case st.broken.Load():
			// No C runs on a broken stack.
			st.closeFiles()
		case c.db != 0:
			sqlite3_close(c.sp, c.db)
			if st.broken.Load() {
				st.closeFiles()
			}
		}
		st.free()
		return nil, err
	}
	return c, nil
}

// classifyWord is where goClassify writes the kind of the statement being
// prepared.
func (c *Conn) classifyWord() uintptr { return c.st.base + classifyOffset }

// The values of goClassifyWord.merging (engine/os.c).
const (
	merging = 1
	refused = 2
)

// SetMerging says whether the connection runs statements of other
// connections' callers (group commit). While it does, a statement that
// SQLite prepares again after a change of the schema and that is no longer
// mergeable fails before it does anything. Turned off, SetMerging reports
// whether that happened since it was turned on: the statement must run on
// its caller's connection, and Reclassify sorts it again.
func (c *Conn) SetMerging(on bool) (wasRefused bool) {
	w := (*int32)(at(c.classifyWord() + 4))
	wasRefused = *w == refused
	*w = 0
	c.st.merges = on
	if on {
		*w = merging
		*(*int32)(at(c.st.base + effectsOffset)) = 0
	}
	return wasRefused
}

// RanEffects reports whether a Go function that may have side effects (one
// not marked FuncInnocuous) ran on the connection since SetMerging(true).
func (c *Conn) RanEffects() bool {
	return *(*int32)(at(c.st.base + effectsOffset)) != 0
}

// The bits goClassify writes (engine/os.c).
const (
	writesMain  = 1
	private     = 2
	changesConn = 4
	// 8 is guarded (replica.go).
	readsWALAuto = 16 // the statement reads PRAGMA wal_autocheckpoint
	// mayWrite: the statement may write though sqlite3_stmt_readonly says it
	// does not (PRAGMA optimize, which runs ANALYZE inside it).
	mayWrite = 32
	// wakes: the statement inserts into the table of a queue of the file
	// (Wakes).
	wakes = 64
)

// Spent says SQLite ran out of memory, failed to read or write a file or
// found the disk full on the connection. These are the errors that make
// SQLite roll a transaction back at once, also when the statement that
// failed is one an extension runs inside a statement of the caller, which is
// still running. FTS5 then goes on with what it had read before the rollback
// and keeps it for its next write: the count of rows it failed to read, as
// zero. SQLite tells no one that this happened, so a connection that gave
// one of these errors is not to start anything more.
//
// A checkpoint the driver runs itself (Checkpoint) does not count: it runs
// no statement, so no extension is in the middle of one.
func (c *Conn) Spent() bool { return c.spent }

// err is the error of result code r, with the connection's message. It
// marks the connection spent for the codes of Spent.
func (c *Conn) err(r int) error {
	switch r & 0xff {
	case sqliteNoMem, sqliteIOErr, sqliteFull:
		c.spent = true
	}
	return c.errOf(r)
}

// errOf is the error of result code r, with the connection's message. It
// is the one place an error is made, so it takes what goClassify and the
// authorizer left for the error of the call (takeRefusal), whatever error it
// makes: neither stays to be the error of a later call.
func (c *Conn) errOf(r int) error {
	var authErr error
	var guarded bool
	if r != OK && r != Row && r != Done {
		authErr, guarded = c.takeRefusal(r)
	}
	if msg := c.st.collatePanic; msg != "" {
		// go_collate_failed made SQLite stop with SQLITE_NOMEM and roll
		// back what the statement did.
		c.st.collatePanic = ""
		if r == OK || r == Row || r == Done {
			// SQLite went on after the panic: nothing it does on this
			// connection can be trusted any more.
			poison(c.st.base, "a Go collation panicked and SQLite went on: "+msg)
		}
		return &Error{code: r, msg: "panic in a Go collation: " + msg, err: ErrCollationPanic}
	}
	tokErr := c.st.tokenizerErr
	c.st.tokenizerErr = ""
	if r == OK || r == Row || r == Done {
		return nil
	}
	if tokErr != "" && (r&0xff == sqliteNoMem || r&0xff == sqliteError) {
		// The tokenizer failed the statement (host_tok_create,
		// host_tok_tokenize): memory did not run out.
		return &Error{code: r, msg: tokErr}
	}
	if guarded && r&0xff == sqliteAuth {
		// goClassify refused a PRAGMA of a replicated database. Its refusal
		// wins over the authorizer's answer.
		return &Error{code: r, msg: guardedMsg, err: ErrGuarded}
	}
	if authErr != nil {
		// The authorizer failed or panicked, and its denial failed the
		// call (takeRefusal).
		return &Error{code: sqliteAuth, msg: "not authorized: " + authErr.Error(), err: authErr}
	}
	if refused := c.st.refused; refused != nil {
		// An open of a main database, as the connection opened or for an
		// ATTACH, that vfs.OpenGuard refused: its reason says more than
		// SQLite's "unable to open database file".
		c.st.refused = nil
		if r&0xff == sqliteCantOpen {
			return &Error{code: r, msg: refused.Error(), err: refused}
		}
	}
	if c.db == 0 {
		return &Error{code: r, msg: errstr(c.sp, r)}
	}
	return &Error{code: r, msg: cstring(sqlite3_errmsg(c.sp, c.db))}
}

// Close closes the connection. Its statements must be finalized first: with
// one open, Close returns SQLITE_BUSY and the connection stays open and usable,
// since SQLite would otherwise keep a half-closed connection that runs on a
// shadow stack already given back. A broken connection runs no C: Close frees
// its stack and returns the error that says so.
func (c *Conn) Close() error {
	if c.db == 0 {
		return errors.New("sqlite: connection already closed")
	}
	if err := c.brokenErr(); err != nil {
		c.db = 0
		c.st.closeFiles()
		c.st.free()
		return err
	}
	if r := int32(sqlite3_close(c.sp, c.db)); r != OK {
		return c.err(int(r))
	}
	c.db = 0
	// A host callback that panicked as SQLite closed the files leaves the
	// rest of them open: SQLite returns OK all the same.
	if c.st.broken.Load() {
		c.st.closeFiles()
	}
	return c.st.free()
}

// Exec runs one or more statements that return no rows.
func (c *Conn) Exec(sql string) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if c.watch {
		defer c.noteCommit(c.pagesWritten())
	}
	if len(sql) > big {
		p := stageAlloc(uintptr(len(sql) + 1))
		if p == 0 {
			return errNoMem()
		}
		defer release(p)
		copy(bytesAt(p, len(sql)), sql)
		*(*byte)(at(p + uintptr(len(sql)))) = 0
		*(*int32)(at(c.classifyWord())) = 0
		return c.execResult(int32(sqlite3_exec(c.sp, c.db, p, 0, 0, 0)))
	}
	a := c.args()
	z := a.str(sql)
	*(*int32)(at(c.classifyWord())) = 0
	return c.execResult(int32(sqlite3_exec(a.top, c.db, z, 0, 0, 0)))
}

// execResult is the error of an Exec that gave r. The error of a denial
// SQLite went past is dropped with the call: errOf took any other.
func (c *Conn) execResult(r int32) error {
	err := c.err(int(r))
	c.st.authErr = nil
	return err
}

// Prepare compiles the first statement of sql. tail is the rest of sql. A
// nil statement with no error is sql with no statement in it.
func (c *Conn) Prepare(sql string) (s *Stmt, tail string, err error) {
	c.justChanged = false
	c.failedOnMain = false
	if err := c.brokenErr(); err != nil {
		return nil, "", err
	}
	if NoStatement(sql) {
		// What follows the last statement of an Exec. SQLite would copy it
		// to find that out, and a copy that got no memory would fail the
		// Exec after its statements committed.
		return nil, "", nil
	}
	return c.prepare(sql)
}

// prepare is Prepare once the connection is known to work and sql is given
// to SQLite.
func (c *Conn) prepare(sql string) (s *Stmt, tail string, err error) {
	a := c.args()
	pStmt := a.word()
	pTail := a.word()
	var z uintptr
	if len(sql) > big {
		z = stageAlloc(uintptr(len(sql) + 1))
		if z == 0 {
			return nil, "", errNoMem()
		}
		defer release(z)
		copy(bytesAt(z, len(sql)), sql)
	} else {
		z = a.bytes([]byte(sql))
	}
	gen := c.askQueues()
	w := (*int32)(at(c.classifyWord()))
	*w = 0
	r := int32(sqlite3_prepare_v2(a.top, c.db, z, uintptr(len(sql)), pStmt, pTail))
	kind := *w
	if kind&readsWALAuto != 0 && int32(go_wal_give(a.top, c.db)) != 0 {
		// SQLite codes what PRAGMA wal_autocheckpoint reads into the
		// statement as it prepares it, and reads 0 while the automatic
		// checkpoints are taken from it (TakeAutoCheckpoint). So the
		// statement is prepared once more with SQLite's own in place.
		if p := *(*uintptr)(at(pStmt)); r == OK && p != 0 {
			sqlite3_finalize(a.top, p)
		}
		*w = 0
		c.st.authErr = nil
		r = int32(sqlite3_prepare_v2(a.top, c.db, z, uintptr(len(sql)), pStmt, pTail))
		kind = *w
		go_wal_take(a.top, c.db)
	}
	c.justChanged = kind&changesConn != 0
	if c.justChanged {
		c.changed = true
	}
	if r != OK {
		c.failedOnMain = kind&^(writesMain|wakes) == 0
		return nil, "", c.err(int(r))
	}
	// The error of a denial SQLite went past stays with this call.
	c.st.authErr = nil
	if t := *(*uintptr)(at(pTail)); t != 0 {
		tail = sql[t-z:]
	}
	p := *(*uintptr)(at(pStmt))
	if p == 0 {
		return nil, tail, nil
	}
	c.stmts++
	// A pragma table named only in JOIN ... USING or NATURAL JOIN is one
	// goClassify does not see: the program of the statement opens it.
	kind |= int32(go_pragma_tables(a.top, p))
	writes := int32(sqlite3_stmt_readonly(a.top, p)) == 0 || kind&mayWrite != 0
	if int32(sqlite3_stmt_isexplain(a.top, p)) != 0 {
		// EXPLAIN lists the program of the statement and runs none of it.
		// goClassify saw the INSERT of an EXPLAIN INSERT, and SQLite counts
		// it as a write, but it writes nothing: it neither merges nor takes
		// the write lock.
		kind &^= writesMain
		writes = false
	}
	// A statement SQLite counts read-only that gives columns ends no
	// transaction (COMMIT, END and RELEASE give none): none of its calls
	// commits on the connection.
	noCommit := !writes && int32(sqlite3_column_count(a.top, p)) > 0
	asks := c.st.auth != nil
	begins := beginsWrite(sql)
	return &Stmt{c: c, p: p, kind: kind, gen: gen, writes: writes, noCommit: noCommit, asks: asks, slow: asks || kind&readsWALAuto != 0,
		begins: begins, writesMain: begins || kind&writesMain != 0}, tail, nil
}

// NoStatement says that SQLite would prepare no statement from sql, and
// give no error: up to its end or its first NUL, where SQLite stops reading,
// it holds nothing but white space, semicolons and comments, as SQLite's
// tokenizer reads them (sqlite3GetToken).
func NoStatement(sql string) bool {
	at := func(i int) byte {
		if i < len(sql) {
			return sql[i]
		}
		return 0
	}
	for i := 0; ; {
		switch at(i) {
		case 0:
			return true
		case ';':
			i++
		case ' ', '\t', '\n', '\f', '\r':
			// A run of white space (sqlite3Isspace), in which a \v counts
			// too, though it starts none.
			for i++; at(i) == ' ' || '\t' <= at(i) && at(i) <= '\r'; i++ {
			}
		case 0xef: // the byte order mark of UTF-8
			if at(i+1) != 0xbb || at(i+2) != 0xbf {
				return false
			}
			i += 3
		case '-':
			if at(i+1) != '-' {
				return false
			}
			for i += 2; at(i) != 0 && at(i) != '\n'; i++ {
			}
		case '/':
			if at(i+1) != '*' || at(i+2) == 0 {
				return false
			}
			// To the end of the comment, or of what SQLite reads: c is the
			// byte before i.
			c := at(i + 2)
			for i += 3; c != '*' || at(i) != '/'; i++ {
				if c = at(i); c == 0 {
					break
				}
			}
			if c != 0 {
				i++
			}
		default:
			return false
		}
	}
}

// beginsWrite says the first statement of sql is BEGIN IMMEDIATE or BEGIN
// EXCLUSIVE, which starts a write transaction on each database of the
// connection: those keywords in any case, with white space and comments
// around them. SQLite prepared the statement, so the rest of it is right.
func beginsWrite(sql string) bool {
	w, i := word(sql, skipBlank(sql, 0))
	if !isWord(w, "begin") {
		return false
	}
	w, _ = word(sql, skipBlank(sql, i))
	return isWord(w, "immediate") || isWord(w, "exclusive")
}

// skipBlank is where the first byte of sql from i that is not white space
// or in a comment is, len(sql) for none.
func skipBlank(sql string, i int) int {
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == ' ' || '\t' <= c && c <= '\r':
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i += 2; i < len(sql) && sql[i] != '\n'; i++ {
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			for i += 2; i < len(sql) && !(sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/'); i++ {
			}
			i += 2
		default:
			return i
		}
	}
	return len(sql)
}

// word is the identifier or keyword of sql that starts at i, and where it
// ends.
func word(sql string, i int) (string, int) {
	j := i
	for j < len(sql) {
		c := sql[j] | 0x20
		if !('a' <= c && c <= 'z' || '0' <= sql[j] && sql[j] <= '9' || sql[j] == '_' || sql[j] == '$' || sql[j] >= 0x80) {
			break
		}
		j++
	}
	return sql[i:j], j
}

// isWord says w is the keyword k, given in lower case, in any case.
func isWord(w, k string) bool {
	if len(w) != len(k) {
		return false
	}
	for i := range len(w) {
		if w[i]|0x20 != k[i] {
			return false
		}
	}
	return true
}

// rollbacks is how many transactions SQLite has rolled back on the
// connection (go_count_rollbacks).
func (c *Conn) rollbacks() uint32 { return *(*uint32)(at(c.st.base + rollbackOffset)) }

// ErrRolledBack is the error of a statement that wrote, at its end, when
// SQLite rolled back its transaction while it ran: another statement of the
// connection failed in a way that ends the transaction (out of memory, an
// I/O error, a full disk, a panic in a Go collation), or ROLLBACK ran.
var ErrRolledBack = errors.New("sqlite: the transaction of the statement was rolled back while it ran: what it wrote is gone")

// Rollbacks is how many transactions SQLite has rolled back on the
// connection, for a count that only grows (it wraps at 2^32).
func (c *Conn) Rollbacks() uint32 { return c.rollbacks() }

// Changes is the number of rows the last statement changed.
func (c *Conn) Changes() int64 { return int64(sqlite3_changes64(c.sp, c.db)) }

// TotalChanges is the number of rows the statements of the connection
// changed since it opened (sqlite3_total_changes64).
func (c *Conn) TotalChanges() int64 { return int64(sqlite3_total_changes64(c.sp, c.db)) }

// LastInsertRowID is the rowid of the last row inserted.
func (c *Conn) LastInsertRowID() int64 { return int64(sqlite3_last_insert_rowid(c.sp, c.db)) }

// SetLastInsertRowID sets what LastInsertRowID and last_insert_rowid() give.
func (c *Conn) SetLastInsertRowID(id int64) { sqlite3_set_last_insert_rowid(c.sp, c.db, uintptr(id)) }

// VirtualTablesInTx says virtual tables take part in the open transaction:
// one was written since it began.
func (c *Conn) VirtualTablesInTx() bool { return int32(go_vtabs_in_tx(c.sp, c.db)) != 0 }

// CorruptTx says a statement found the database corrupt in the open
// transaction (exactly SQLITE_CORRUPT): SQLite refuses the other writes of
// the transaction and its COMMIT, until it rolls back.
func (c *Conn) CorruptTx() bool { return int32(go_corrupt_tx(c.sp, c.db)) != 0 }

// DeferredFKs says foreign key constraints of the transaction are not
// resolved yet (SQLITE_DBSTATUS_DEFERRED_FKS).
func (c *Conn) DeferredFKs() bool {
	a := c.args()
	cur, hi := a.word(), a.word()
	sqlite3_db_status(c.sp, c.db, 10, cur, hi, 0) // SQLITE_DBSTATUS_DEFERRED_FKS
	return *(*int32)(at(cur)) != 0
}

// ReadOnly says the main database is open read-only.
func (c *Conn) ReadOnly() bool {
	a := c.args()
	return int32(sqlite3_db_readonly(c.sp, c.db, a.str("main"))) == 1
}

// AutoCommit says whether no transaction is open.
func (c *Conn) AutoCommit() bool { return int32(sqlite3_get_autocommit(c.sp, c.db)) != 0 }

// InTx says SQLite has a transaction open on the connection, a read one
// too: in autocommit, a query not done holds one, with the snapshot it read.
func (c *Conn) InTx() bool { return int32(sqlite3_txn_state(c.sp, c.db, 0)) != 0 }

// InWrite says SQLite has a write transaction open on the connection
// (SQLITE_TXN_WRITE). In autocommit that is while a statement that writes
// is not done: one with rows not read to the end, and with it every
// statement that wrote since, which commit together when it is.
func (c *Conn) InWrite() bool { return int32(sqlite3_txn_state(c.sp, c.db, 0)) == 2 }

// Active says a statement of the connection is not done: it stepped, and
// neither ran to its end nor was reset (sqlite3_stmt_busy), as the rows of
// a query not read to the end, also one of no table, which holds no
// transaction. While one is, SQLite keeps an interrupt of the connection
// until it is, and every statement the connection starts meanwhile fails
// with it.
func (c *Conn) Active() bool {
	for p := sqlite3_next_stmt(c.sp, c.db, 0); p != 0; p = sqlite3_next_stmt(c.sp, c.db, p) {
		if int32(sqlite3_stmt_busy(c.sp, p)) != 0 {
			return true
		}
	}
	return false
}

// BusyTimeout sets how long a statement waits for a lock.
func (c *Conn) BusyTimeout(ms int) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if err := c.err(int(int32(sqlite3_busy_timeout(c.sp, c.db, uintptr(ms))))); err != nil {
		return err
	}
	go_busy_install(c.sp, c.db)
	return nil
}

// InstallBusy puts the host's busy handler back in the place of SQLite's
// own, which a PRAGMA busy_timeout installs with its timeout as SQLite
// prepares it: in Prepare, in Exec, and in the Step of a statement that is
// run a second time. The caller does it after each statement that changes
// the connection (JustChanged, ChangesConn), failed or not.
func (c *Conn) InstallBusy() {
	if c.brokenErr() == nil {
		go_busy_install(c.sp, c.db)
	}
}

// SetBusy sets how the connection waits when it finds a file locked, nil to
// sleep as SQLite's own handler does. note, when not nil, is told when a
// file of the connection starts or stops holding a lock. Both run on the
// goroutine that called SQLite, inside the call.
func (c *Conn) SetBusy(f BusyFunc, note LockNote) {
	c.st.busy, c.st.lockNote = f, note
}

// SetSleep sets how the connection sleeps between two tries to start a read
// of the WAL, nil to sleep as SQLite asks.
func (c *Conn) SetSleep(f SleepFunc) { c.st.sleep = f }

// BusyTimeoutNow is the busy timeout of the connection in milliseconds, 0
// for none, as PRAGMA busy_timeout reads it. ok is false when the
// connection is broken. It runs no statement, so it also tells after a
// statement that failed, when SQLite may refuse another: an interrupt stays
// while a query of the connection is open.
func (c *Conn) BusyTimeoutNow() (ms int, ok bool) {
	if c.brokenErr() != nil {
		return 0, false
	}
	return int(int32(go_busy_timeout(c.sp, c.db))), true
}

// TakeAutoCheckpoint takes the automatic checkpoints of the connection from
// SQLite, which runs none of them from then on: the caller does. n is the
// wal_autocheckpoint the connection had, 0 for none. ok is false when they
// were taken already. PRAGMA wal_autocheckpoint=N gives them back to SQLite
// with N, as soon as it is prepared, and a call after it takes them again
// and tells N. PRAGMA wal_autocheckpoint reads the same either way.
func (c *Conn) TakeAutoCheckpoint() (n int, ok bool) {
	if c.brokenErr() != nil {
		return 0, false
	}
	n = int(int32(go_wal_take(c.sp, c.db)))
	return n, n >= 0
}

// GiveAutoCheckpoint gives the automatic checkpoints of the connection back
// to SQLite, with the wal_autocheckpoint they were taken with. It says
// whether they were taken.
func (c *Conn) GiveAutoCheckpoint() bool {
	return c.brokenErr() == nil && int32(go_wal_give(c.sp, c.db)) != 0
}

// Attached says the connection has a database attached.
func (c *Conn) Attached() bool {
	return c.brokenErr() == nil && int32(go_attached(c.sp, c.db)) != 0
}

// QueryOnly says PRAGMA query_only is on. It reads a field and runs no
// statement.
func (c *Conn) QueryOnly() (bool, error) {
	if err := c.brokenErr(); err != nil {
		return false, err
	}
	return int32(go_query_only(c.sp, c.db, 2)) != 0, nil
}

// SetQueryOnly turns PRAGMA query_only on or off and says whether it was on.
// Unlike the PRAGMA, it leaves the statements of the connection as they
// were: SQLite does not prepare them again.
func (c *Conn) SetQueryOnly(on bool) (was bool, err error) {
	if err := c.brokenErr(); err != nil {
		return false, err
	}
	var v uintptr
	if on {
		v = 1
	}
	return int32(go_query_only(c.sp, c.db, v)) != 0, nil
}

// Stmt is a prepared statement.
type Stmt struct {
	c    *Conn
	p    uintptr
	kind int32 // what goClassify saw as it was prepared
	// gen is wakeGen as it was before kind was read.
	gen uint32
	// sorted is the count of Reprepares when kind was read, or -1 when the
	// statement must be sorted again.
	sorted int
	// writes says the statement is not read-only. paused says it stopped
	// at a row, when the connection had rolled back rollbacks
	// transactions.
	writes bool
	paused bool
	// noCommit says no call of the statement commits on the connection
	// (CannotCommit): WatchCommits does not watch them.
	noCommit  bool
	rollbacks uint32
	// again says Reprepares was seen above zero (PreparedAgain).
	again bool
	// kept: what the statement wrote before its last step failed stays
	// (Kept).
	kept bool
	// asks says the statement was prepared under an authorizer of the
	// program, so its Step drops the error of a denial SQLite went past.
	// slow says its Step does more than step: it asks, or it reads PRAGMA
	// wal_autocheckpoint (stepBefore).
	asks bool
	slow bool
	// begins says the statement is BEGIN IMMEDIATE or EXCLUSIVE (beginsWrite),
	// and writesMain that it writes the main database, as such a BEGIN or
	// as a write of a table of main (kind): SQLite writes after it starts a
	// read of main in its step, which may reserve the write lock for it
	// (SleepFunc).
	begins     bool
	writesMain bool
}

// lost says whether a statement that writes lost its transaction while it
// stopped at a row: another statement ended it. A rollback inside its own
// step is its own error, already in the result, or SQLite running it again
// after a change of the schema, after which it goes on and commits.
func (s *Stmt) lost() bool {
	lost := s.paused && s.c.rollbacks() != s.rollbacks
	s.paused = false
	return lost
}

// Mergeable says the statement changes tables of the main database and
// touches nothing only its connection has: run on another connection of
// the same file, it does the same. After SQLite prepared the statement again
// (a change of the schema can add a trigger or make a table a virtual one),
// it is sorted again first (Sort).
func (s *Stmt) Mergeable() bool {
	s.Sort()
	return s.kind&^wakes == writesMain
}

// Sort sorts the statement again when SQLite prepared it again since it was
// last sorted, or a WakeTables listed another table, and gives the error of
// the prepare that takes. A statement
// whose SQL no longer prepares is not mergeable: run on its own connection,
// it gives its own error. It is sorted again at the next call, as the error
// may pass (memory that ran out).
//
// SQLite runs statements of its own as it prepares one (it reads the
// schema, and a virtual table reads its tables as it is connected), and
// when one of them runs out of memory it rolls the transaction back. A
// caller in a transaction looks at AutoCommit after an error.
func (s *Stmt) Sort() error {
	p := s.Reprepares()
	if p == s.sorted && s.gen == wakeGen.Load() {
		return nil
	}
	kind, gen, err := s.classify()
	s.kind = kind
	s.slow = s.asks || kind&readsWALAuto != 0
	s.writesMain = s.begins || kind&writesMain != 0
	if err == nil {
		s.sorted, s.gen = p, gen
	}
	return err
}

// Reclassify makes the next Mergeable sort the statement again: SQLite
// failed to prepare it again while the connection merged (SetMerging).
func (s *Stmt) Reclassify() { s.sorted = -1 }

// classify prepares the SQL of the statement once more and gives what
// goClassify sees now. SQLite prepares it again in sqlite3_step from the
// same SQL and the same schema. One that does not prepare is private.
func (s *Stmt) classify() (int32, uint32, error) {
	t, _, err := s.c.Prepare(cstring(sqlite3_sql(s.c.sp, s.p)))
	if err != nil {
		return private, 0, err
	}
	if t == nil {
		return private, wakeGen.Load(), nil
	}
	defer t.Finalize()
	return t.kind, t.gen, nil
}

// ChangesConn says the statement changes the connection itself: a PRAGMA
// that sets something, ATTACH, DETACH, or a temporary table, index, view or
// trigger.
func (s *Stmt) ChangesConn() bool { return s.kind&changesConn != 0 }

// Private says the statement, as prepared, is not plain DML or a query of the
// main database: a PRAGMA, ATTACH, a read of another schema, a function that
// reads the connection's state (goClassify's GO_PRIVATE).
func (s *Stmt) Private() bool { return s.kind&private != 0 }

// IsExplain says the statement is an EXPLAIN or EXPLAIN QUERY PLAN.
func (s *Stmt) IsExplain() bool { return int32(sqlite3_stmt_isexplain(s.c.sp, s.p)) != 0 }

// ChangedItself says a statement that changes the connection was prepared on
// it, run or not.
func (c *Conn) ChangedItself() bool { return c.changed }

// SetChangedItself puts back what ChangedItself said, after a Prepare that
// only looked at a statement the DSN gives every connection of its key.
func (c *Conn) SetChangedItself(v bool) { c.changed = v }

// JustChanged says the last Prepare was of a statement that changes the
// connection, even one that failed after SQLite applied it (PRAGMA
// busy_timeout = 0 junk).
func (c *Conn) JustChanged() bool { return c.justChanged }

// PrepareFailedOnMain says the last Prepare failed after goClassify saw
// nothing but reads and writes of tables of the main database: no PRAGMA,
// no other database, no Go table, nothing that changes the connection. It
// may have seen nothing at all, when the prepare failed before SQLite asked
// about anything.
func (c *Conn) PrepareFailedOnMain() bool { return c.failedOnMain }

// schemaCheck reads nothing, and steps the check of the schema cookie of
// main that SQLite codes for any statement that reads a table of main.
const schemaCheck = "SELECT 1 FROM main.sqlite_schema WHERE 0"

// SchemaWasOld says the schema of main the connection had in memory was
// older than the one of the file, and has read the file's. A connection
// keeps the schema it last read until it steps a statement, and SQLite
// fails some statements as it prepares them against that old schema
// without reading it again: only errors such as "no such table" make
// sqlite3_prepare look at the schema cookie (Parse.checkSchema). The step of
// schemaCheck compares the cookie of the file with the one in memory: when
// they differ SQLite drops the schema, reads it again and prepares the
// statement again, which its count of REPREPARE tells.
//
// It runs only outside a transaction, where the step opens a read of its
// own and ends it, and takes no lock a write holds. The authorizer of the
// program is not asked about it: it is the driver's, as the ROLLBACK of
// RollbackUnasked is. A failure of the check (SQLITE_BUSY once the busy
// handler gave up, an interrupt) says false.
func (c *Conn) SchemaWasOld() bool {
	if c.brokenErr() != nil || !c.AutoCommit() || c.InTx() {
		return false
	}
	w := (*int32)(at(c.classifyWord() + askOffset))
	ask := *w
	*w = 0
	defer func() { *w = ask }()
	s, _, err := c.prepare(schemaCheck)
	if err != nil || s == nil {
		return false
	}
	defer s.Finalize()
	if _, err := s.Step(); err != nil {
		return false
	}
	return s.Reprepares() != 0
}

// Reprepares is how many times SQLite prepared the statement again, after a
// change of the schema or for the value of an argument, counted modulo 2^32
// as SQLite counts it: never negative, so never the -1 of Reclassify.
func (s *Stmt) Reprepares() int { return int(uint32(sqlite3_stmt_status(s.c.sp, s.p, 5, 0))) } // SQLITE_STMTSTATUS_REPREPARE

// PreparedAgain says SQLite prepared the statement again at least once, as
// far as the calls of PreparedAgain saw. Once true it stays true: the count
// of Reprepares comes back to zero after 2^32. Between two runs SQLite
// prepares a statement again a few times at most, so a caller that asks
// before each run sees it.
func (s *Stmt) PreparedAgain() bool {
	if !s.again && s.Reprepares() != 0 {
		s.again = true
	}
	return s.again
}

// Work is what SQLite counted for a statement (sqlite3_stmt_status): steps
// forward through a table in a full scan, sorts, rows put in automatic
// indexes, and steps of the virtual machine.
type Work struct {
	FullScanSteps, Sorts, AutoIndexRows, VMSteps int64
}

// Work is what the statement did since the last call of Work, or since it
// was prepared, and starts those four counts over. SQLite keeps them in 32
// bits, and carries them to the new program when it prepares the statement
// again. Reprepares is neither read nor started over: the caches read it.
//
// Starting VM_STEP over is safe while no progress handler is installed:
// sqlite3VdbeExec reads it only to decide when the handler runs.
func (s *Stmt) Work() Work {
	return Work{
		FullScanSteps: int64(uint32(sqlite3_stmt_status(s.c.sp, s.p, 1, 1))), // SQLITE_STMTSTATUS_FULLSCAN_STEP
		Sorts:         int64(uint32(sqlite3_stmt_status(s.c.sp, s.p, 2, 1))), // SQLITE_STMTSTATUS_SORT
		AutoIndexRows: int64(uint32(sqlite3_stmt_status(s.c.sp, s.p, 3, 1))), // SQLITE_STMTSTATUS_AUTOINDEX
		VMSteps:       int64(uint32(sqlite3_stmt_status(s.c.sp, s.p, 4, 1))), // SQLITE_STMTSTATUS_VM_STEP
	}
}

// MemUsed is about how many bytes the statement holds, the values of its
// parameters included.
func (s *Stmt) MemUsed() int { return int(int32(sqlite3_stmt_status(s.c.sp, s.p, 99, 0))) } // SQLITE_STMTSTATUS_MEMUSED

func (s *Stmt) err(r uintptr) error { return s.c.err(int(int32(r))) }

// Finalize frees the statement.
func (s *Stmt) Finalize() error {
	if s.p != 0 {
		s.c.stmts--
	}
	if err := s.c.brokenErr(); err != nil {
		s.p = 0
		return err
	}
	pw := int64(-1)
	if s.c.watch && !s.noCommit {
		pw = s.c.pagesWritten()
	}
	r := sqlite3_finalize(s.c.sp, s.p)
	s.p = 0
	if pw >= 0 {
		s.c.noteCommit(pw)
	}
	return s.err(r)
}

// Reset makes the statement ready to run again. Bindings stay.
func (s *Stmt) Reset() error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	lost := s.lost()
	pw := int64(-1)
	if s.c.watch && !s.noCommit {
		pw = s.c.pagesWritten()
	}
	// A statement stopped before its end finishes its write here.
	err := s.err(sqlite3_reset(s.c.sp, s.p))
	if pw >= 0 {
		s.c.noteCommit(pw)
	}
	if lost && err == nil {
		err = ErrRolledBack
	}
	return err
}

// ClearBindings sets every parameter to NULL. In SQLite 3.54.1 it makes
// SQLite prepare the statement again at its next step when the plan looked
// at the value of any parameter.
func (s *Stmt) ClearBindings() error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	return s.err(sqlite3_clear_bindings(s.c.sp, s.p))
}

// Step runs the statement to its next row: true when there is one.
func (s *Stmt) Step() (bool, error) {
	s.kept = false
	if err := s.c.brokenErr(); err != nil {
		return false, err
	}
	if s.lost() {
		// The rows still to come are of a write that is gone.
		sqlite3_reset(s.c.sp, s.p)
		return false, ErrRolledBack
	}
	// A statement that may write, sorted before a WakeTables listed a table
	// it did not list, is sorted again: it may insert into that table, and
	// SQLite does not prepare it again for that. On every path it runs by,
	// in a transaction or not. With no table ever listed, this is one load
	// and compare. A prepare that failed may have rolled the transaction
	// back, so the statement does not run then.
	if s.writes && s.gen != wakeGen.Load() && s.kind&changesConn == 0 {
		if err := s.Sort(); err != nil {
			return false, err
		}
	}
	// A statement that does not read PRAGMA wal_autocheckpoint and was
	// prepared with no authorizer costs a test here and one after the
	// step, as before there were authorizers.
	var slow uint8
	if s.slow {
		slow = s.stepBefore()
	}
	// While the file has tables of queues, a statement SQLite prepares again
	// inside the step is sorted by goClassify as it is now: one that inserts
	// into such a table marks the step (Wakes).
	cw := s.c.classifyWord()
	queues := *(*int32)(at(cw + queuesOffset)) != 0
	if queues {
		*(*int32)(at(cw + wakesOffset)) = 0
	}
	if s.writesMain {
		s.c.st.writesMain = true
	}
	pw := int64(-1)
	if s.c.watch && !s.noCommit {
		pw = s.c.pagesWritten()
	}
	s.c.st.reads = !s.writes
	r := int32(sqlite3_step(s.c.sp, s.p))
	s.c.st.reads = false
	if s.writesMain {
		s.c.st.stepped()
	}
	if pw >= 0 {
		s.c.noteCommit(pw)
	}
	if queues && *(*int32)(at(cw + wakesOffset)) != 0 {
		s.kind |= wakes
	}
	// A callback that panicked during the step leaves no trace in r: the
	// row it gave, or its end, may be wrong.
	if err := s.c.brokenErr(); err != nil {
		return false, err
	}
	if slow != 0 {
		s.stepAfter(slow, r)
	}
	switch r {
	case Row:
		if s.writes {
			s.paused, s.rollbacks = true, s.c.rollbacks()
		}
		return true, nil
	case Done:
		return false, nil
	default:
		// Read before the reset, which sets it back. A statement the
		// tokenizer failed keeps nothing: run alone it is rolled back whole
		// (tokenizerFailure).
		s.kept = s.c.st.tokenizerErr == "" && int32(go_stmt_kept(s.c.sp, s.p)) != 0
		return false, s.c.err(int(r))
	}
}

// What stepBefore did, for stepAfter.
const (
	stepSlow  = 1
	stepGiven = 2 // the automatic checkpoints were given back
)

// stepBefore is the part of Step before sqlite3_step for a statement that
// reads PRAGMA wal_autocheckpoint or was prepared under an authorizer. The
// first is prepared again by SQLite each time it runs, so it runs with
// SQLite's own automatic checkpoints in place, as it was prepared
// (Prepare).
func (s *Stmt) stepBefore() uint8 {
	if s.kind&readsWALAuto != 0 && int32(go_wal_give(s.c.sp, s.c.db)) != 0 {
		return stepSlow | stepGiven
	}
	return stepSlow
}

// stepAfter is the part of Step after sqlite3_step that gave r, for a
// statement stepBefore ran for. A step that prepares the statement again,
// or runs one an extension prepares (FTS5, R*Tree), asks the authorizer: the
// error of a denial SQLite went past stays with this step, and the error
// of one that failed it is taken by errOf.
func (s *Stmt) stepAfter(slow uint8, r int32) {
	if slow&stepGiven != 0 {
		go_wal_take(s.c.sp, s.c.db)
	}
	if r == Row || r == Done {
		s.c.st.authErr = nil
	}
}

// Kept says SQLite keeps what the statement wrote before its last step
// failed, as it commits it run alone in autocommit: the statement failed of
// ON CONFLICT FAIL. Otherwise its autocommit transaction rolls back, while
// in a transaction SQLite undoes the statement only when it opened a
// statement journal for it (sqlite3VdbeHalt).
func (s *Stmt) Kept() bool { return s.kept }

// ReadOnly says whether the statement writes nothing: SQLite counts it as
// read-only, or it is an EXPLAIN.
func (s *Stmt) ReadOnly() bool { return !s.writes }

// CannotCommit says no step, reset or finalize of the statement commits on
// the connection: SQLite counts it read-only, or it is an EXPLAIN, and it
// gives columns, which no statement that ends a transaction does.
func (s *Stmt) CannotCommit() bool { return s.noCommit }

// ParamCount is the number of the largest parameter.
func (s *Stmt) ParamCount() int { return int(int32(sqlite3_bind_parameter_count(s.c.sp, s.p))) }

// ParamName is the name of parameter i (from 1), with its prefix, or "".
func (s *Stmt) ParamName(i int) string {
	return cstring(sqlite3_bind_parameter_name(s.c.sp, s.p, uintptr(i)))
}

func (s *Stmt) BindNull(i int) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	return s.err(sqlite3_bind_null(s.c.sp, s.p, uintptr(i)))
}

func (s *Stmt) BindInt64(i int, v int64) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	return s.err(sqlite3_bind_int64(s.c.sp, s.p, uintptr(i), uintptr(v)))
}

func (s *Stmt) BindDouble(i int, v float64) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	return s.err(sqlite3_bind_double(s.c.sp, s.p, uintptr(i), v))
}

// transient tells SQLite to copy a string or blob before the call returns.
const transient = ^uintptr(0)

func (s *Stmt) BindText(i int, v string) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	if len(v) > math.MaxInt32 {
		return &Error{code: 18, msg: "string or blob too big"}
	}
	z, done, err := s.c.stage(unsafe.StringData(v), len(v))
	if err != nil {
		return err
	}
	defer done()
	return s.err(sqlite3_bind_text(s.c.sp+stageRoom(len(v)), s.p, uintptr(i), z, uintptr(len(v)), transient))
}

func (s *Stmt) BindBlob(i int, v []byte) error {
	if err := s.c.brokenErr(); err != nil {
		return err
	}
	if len(v) > math.MaxInt32 {
		return &Error{code: 18, msg: "string or blob too big"}
	}
	if v == nil {
		v = []byte{}
	}
	z, done, err := s.c.stage(unsafe.SliceData(v), len(v))
	if err != nil {
		return err
	}
	defer done()
	return s.err(sqlite3_bind_blob(s.c.sp+stageRoom(len(v)), s.p, uintptr(i), z, uintptr(len(v)), transient))
}

// stage copies n bytes from Go memory to where the C can read them: the
// bottom of the shadow stack when they fit, malloc'd memory when not.
func (c *Conn) stage(b *byte, n int) (uintptr, func(), error) { return stageAt(c.sp, b, n) }

// stageAt is stage from the shadow pointer sp, for a host callback that
// calls the C again.
func stageAt(sp uintptr, b *byte, n int) (uintptr, func(), error) {
	src := unsafe.Slice(b, n)
	if n <= big {
		copy(bytesAt(sp, n), src)
		return sp, func() {}, nil
	}
	p := stageAlloc(uintptr(n))
	if p == 0 {
		return 0, nil, errNoMem()
	}
	copy(bytesAt(p, n), src)
	return p, func() { release(p) }, nil
}

// stageAlloc is where the Go side gets memory for an argument too big for the
// shadow stack. It is a variable so that a test can make it fail.
var stageAlloc = alloc

func errNoMem() error { return &Error{code: sqliteNoMem, msg: "out of memory"} }

// stageRoom is the shadow stack stage takes for n bytes.
func stageRoom(n int) uintptr {
	if n > big {
		return 0
	}
	return (uintptr(n) + 15) &^ 15
}

// ColumnCount is the number of columns of a row.
func (s *Stmt) ColumnCount() int { return int(int32(sqlite3_column_count(s.c.sp, s.p))) }

func (s *Stmt) ColumnName(i int) string {
	return cstring(sqlite3_column_name(s.c.sp, s.p, uintptr(i)))
}

// ColumnDeclType is the declared type of column i, or "".
func (s *Stmt) ColumnDeclType(i int) string {
	return cstring(sqlite3_column_decltype(s.c.sp, s.p, uintptr(i)))
}

func (s *Stmt) ColumnType(i int) int { return int(int32(sqlite3_column_type(s.c.sp, s.p, uintptr(i)))) }

func (s *Stmt) ColumnInt64(i int) int64 { return int64(sqlite3_column_int64(s.c.sp, s.p, uintptr(i))) }

func (s *Stmt) ColumnDouble(i int) float64 { return sqlite3_column_double(s.c.sp, s.p, uintptr(i)) }

// ColumnText is the text of column i, copied. It fails when SQLite has no
// memory for it: it allocates to give as UTF-8 a text it holds as UTF-16
// (a database in UTF-16) or a value that is no text.
func (s *Stmt) ColumnText(i int) (string, error) {
	p := sqlite3_column_text(s.c.sp, s.p, uintptr(i))
	if p == 0 {
		return "", s.columnErr()
	}
	n := int(int32(sqlite3_column_bytes(s.c.sp, s.p, uintptr(i))))
	if n == 0 {
		return "", nil
	}
	return string(bytesAt(p, n)), nil
}

// ColumnBlob is the bytes of column i, copied: nil for NULL and for a blob
// of no bytes. It fails when SQLite has no memory for it.
func (s *Stmt) ColumnBlob(i int) ([]byte, error) {
	p := sqlite3_column_blob(s.c.sp, s.p, uintptr(i))
	if p == 0 {
		return nil, s.columnErr()
	}
	n := int(int32(sqlite3_column_bytes(s.c.sp, s.p, uintptr(i))))
	b := make([]byte, n)
	copy(b, bytesAt(p, n))
	return b, nil
}

// columnErr is the error of a call that gave no pointer for a column: out
// of memory, or nil when the value is NULL or empty. SQLite gives NULL for
// both and tells them apart by the connection's error code only, which a
// step that gave a row left at SQLITE_ROW.
func (s *Stmt) columnErr() error {
	if int32(sqlite3_errcode(s.c.sp, s.c.db))&0xff == sqliteNoMem {
		return s.c.err(sqliteNoMem)
	}
	return nil
}

// sideStacks are shadow stacks for calls made beside a connection's own,
// from another goroutine. They are kept, not unmapped: there are as many as
// such calls ever ran at once.
var sideStacks struct {
	sync.Mutex
	free []*stack
}

func getSideStack() (*stack, error) {
	sideStacks.Lock()
	defer sideStacks.Unlock()
	if n := len(sideStacks.free); n > 0 {
		s := sideStacks.free[n-1]
		sideStacks.free = sideStacks.free[:n-1]
		return s, nil
	}
	return newStack()
}

func putSideStack(s *stack) {
	sideStacks.Lock()
	sideStacks.free = append(sideStacks.free, s)
	sideStacks.Unlock()
}

// Interrupt stops the statement running on the connection, from any
// goroutine. The statement returns SQLITE_INTERRUPT.
func (c *Conn) Interrupt() error {
	s, err := getSideStack()
	if err != nil {
		return err
	}
	sqlite3_interrupt(s.sp(), c.db)
	putSideStack(s)
	// SQLite does not wake a connection that waits for a lock.
	select {
	case c.st.interrupted <- struct{}{}:
	default:
	}
	return nil
}

// Filenames are the absolute names of the files of the databases of the
// connection, main and attached, without memory and temporary ones.
func (c *Conn) Filenames() []string {
	if c.brokenErr() != nil {
		return nil
	}
	var names []string
	for i := 0; ; i++ {
		a := c.args()
		z := sqlite3_db_name(a.top, c.db, uintptr(i))
		if z == 0 {
			return names
		}
		if name := cstring(sqlite3_db_filename(a.top, c.db, z)); name != "" {
			names = append(names, name)
		}
	}
}

// Attachments are the databases attached to the connection (ATTACH) that
// are files: their schema names, and the absolute names of their files.
func (c *Conn) Attachments() (schemas, files []string) {
	if c.brokenErr() != nil {
		return nil, nil
	}
	// 0 is main and 1 is temp.
	for i := 2; ; i++ {
		a := c.args()
		z := sqlite3_db_name(a.top, c.db, uintptr(i))
		if z == 0 {
			return schemas, files
		}
		if name := cstring(sqlite3_db_filename(a.top, c.db, z)); name != "" {
			schemas = append(schemas, cstring(z))
			files = append(files, name)
		}
	}
}

// Filename is the absolute name of the file of database schema ("main"), or
// "" for a memory or temporary database.
func (c *Conn) Filename(schema string) string {
	if len(schema) > maxName || c.brokenErr() != nil {
		return ""
	}
	a := c.args()
	z := a.str(schema)
	return cstring(sqlite3_db_filename(a.top, c.db, z))
}

// AttachedSchemas are the schema names of the databases attached to the
// connection (ATTACH), files or not.
func (c *Conn) AttachedSchemas() []string {
	if c.brokenErr() != nil {
		return nil
	}
	var names []string
	// 0 is main and 1 is temp.
	for i := 2; ; i++ {
		z := sqlite3_db_name(c.sp, c.db, uintptr(i))
		if z == 0 {
			return names
		}
		names = append(names, cstring(z))
	}
}
