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
)

// Authorizer is the program's rules for the statements of a connection, as
// sqlite3_set_authorizer takes them: op is SQLite's action code, and a, b,
// db and trigger its four strings, "" for none. It returns SQLITE_OK (0),
// SQLITE_DENY (1) or SQLITE_IGNORE (2). An error, a panic or another answer
// denies, and becomes the error of the call that asked.
type Authorizer func(op int, a, b, db, trigger string) (int, error)

// The words of goClassifyWord (engine/os.c) after guard, from the start of
// the word.
const (
	askOffset     = 20 // not 0 while the connection has an authorizer
	cleanupOffset = 24 // not 0 while RollbackUnasked runs
)

// SQLite's answers of an authorizer (sqlite3.h).
const (
	authOK     = 0
	authDeny   = 1
	authIgnore = 2
)

// actFunction is SQLITE_FUNCTION, the action of a call of a function: its
// denial fails the statement with SQLITE_ERROR, not SQLITE_AUTH.
const actFunction = 31

// SetAuthorizer makes f the authorizer of the connection, nil for none.
// goClassify asks it about everything SQLite asks goClassify about, once it
// sorted the statement: every statement the connection prepares, and every
// statement SQLite prepares beneath one (triggers, views, what FTS5 and
// R*Tree prepare). It is not asked about the driver's own read of a Go
// virtual table (goVtabBestIndex), which plain SQLite does not make, nor
// about the ROLLBACK of RollbackUnasked, nor about the read of
// Synchronous. Like sqlite3_set_authorizer, it
// expires every statement of the connection (Expire): those SQLite and its
// extensions keep. It is refused while a statement of Prepare is open: Step
// drops the error of a denial SQLite went past only for a statement prepared
// under an authorizer (Stmt.asks), and so costs nothing on a connection with none.
func (c *Conn) SetAuthorizer(f Authorizer) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if c.stmts != 0 {
		return errors.New("csqlite: an authorizer is set while a statement is open")
	}
	c.st.auth = f
	c.st.authErr = nil
	var v int32
	if f != nil {
		v = 1
	}
	*(*int32)(at(c.classifyWord() + askOffset)) = v
	return c.Expire()
}

// Expire expires every statement of the connection, as
// sqlite3_set_authorizer does (sqlite3ExpirePreparedStatements): SQLite
// prepares each again at its next sqlite3_step, under the authorizer and
// the limits the connection has then. That holds for the statements FTS5
// and R*Tree keep too. A statement running goes on to its end. sqlite3_limit
// expires nothing, and SQLite has no other call that expires them all, so
// this installs goClassify again, with the same word.
func (c *Conn) Expire() error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	return c.err(int(int32(go_classify(c.sp, c.db, c.classifyWord()))))
}

// host_authorize asks the authorizer of the connection of sp, and allows
// a statement of the driver's own (stack.unasked). A panic of the host
// here marks the connection broken and denies.
func host_authorize(sp, op, a, b, db, trigger uintptr) (ret uintptr) {
	defer failWith(sp, &ret, authDeny)
	v, ok := stacks.Load(stackBase(sp))
	if !ok {
		panic("csqlite: an authorizer ran on a stack the host did not make")
	}
	s := v.(*stack)
	if s.unasked {
		return authOK
	}
	var r int
	var err error
	if s.auth == nil {
		err = errors.New("the connection has no authorizer")
	} else {
		r, err = authorize(s.auth, int(int32(op)), cstring(a), cstring(b), cstring(db), cstring(trigger))
	}
	if err == nil && r != authOK && r != authDeny && r != authIgnore {
		err = fmt.Errorf("the authorizer answered %d", r)
	}
	if err != nil || r == authDeny {
		// SQLite reports the last denial of a statement: each one replaces
		// the message of the one before (sqlite3ErrorMsg). A denial that
		// SQLite went past, beneath the statement, is replaced as well.
		s.authErr, s.authFunc = err, int32(op) == actFunction
		return authDeny
	}
	return uintptr(r)
}

// authorize runs the program's authorizer, a panic in it made an error.
func authorize(f Authorizer, op int, a, b, db, trigger string) (r int, err error) {
	returned := false
	defer func() {
		if !returned {
			r, err = authDeny, fmt.Errorf("panic in the authorizer: %v", panicked(recover()))
		}
	}()
	r, err = f(op, a, b, db, trigger)
	returned = true
	return r, err
}

// RollbackUnasked runs ROLLBACK without asking the authorizer of the
// connection about it: the driver ends so a transaction the program did
// not end, or whose ROLLBACK the authorizer refused, so that no rule keeps
// a transaction, or the file's write lock, past a call of the program.
// ROLLBACK prepares nothing beneath it, and the limits of the connection
// hold for it as for any statement.
func (c *Conn) RollbackUnasked() error {
	if c.db == 0 {
		return errors.New("sqlite: connection already closed")
	}
	w := (*int32)(at(c.classifyWord() + cleanupOffset))
	*w = 1
	defer func() { *w = 0 }()
	return c.Exec("ROLLBACK")
}

// SetLimit sets the run-time limit id of the connection to n
// (sqlite3_limit), which SQLite lowers to the most it was built with, and
// raises to 30 for SQLITE_LIMIT_LENGTH. It gives the limit as it is now.
// It expires no statement: the caller does (Expire).
func (c *Conn) SetLimit(id, n int) (int, error) {
	if err := c.brokenErr(); err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxInt32 {
		// sqlite3_limit takes a C int, and reads a negative one as a
		// question.
		return 0, fmt.Errorf("csqlite: limit %d: %d is not from 0 to %d", id, n, math.MaxInt32)
	}
	sqlite3_limit(c.sp, c.db, uintptr(id), uintptr(n))
	return c.Limit(id), nil
}

// Limit is the run-time limit id of the connection, -1 for no such limit.
func (c *Conn) Limit(id int) int {
	if c.brokenErr() != nil {
		return -1
	}
	return int(int32(sqlite3_limit(c.sp, c.db, uintptr(id), ^uintptr(0))))
}

// dbconfigDefensive is SQLITE_DBCONFIG_DEFENSIVE.
const dbconfigDefensive = 1010

// SetDefensive turns SQLITE_DBCONFIG_DEFENSIVE on for the connection.
func (c *Conn) SetDefensive() error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	a := c.args()
	// The variable arguments, as the engine takes them: an int, 1, and a
	// null int*, each in a slot of 8 bytes.
	p := a.space(16)
	*(*uintptr)(at(p)) = 1
	*(*uintptr)(at(p + 8)) = 0
	return c.err(int(int32(sqlite3_db_config(a.top, c.db, dbconfigDefensive, p))))
}

// Defensive says SQLITE_DBCONFIG_DEFENSIVE is on.
func (c *Conn) Defensive() bool {
	if c.brokenErr() != nil {
		return false
	}
	a := c.args()
	out := a.word()
	p := a.space(16)
	*(*uintptr)(at(p)) = ^uintptr(0) // -1: only read it
	*(*uintptr)(at(p + 8)) = out
	sqlite3_db_config(a.top, c.db, dbconfigDefensive, p)
	return *(*int32)(at(out)) != 0
}

// ResetSchema makes the connection read the schema of each of its
// databases again before its next statement, under the limits it has then:
// those on what a schema holds are checked only as it is read. No statement
// of the connection may be running.
func (c *Conn) ResetSchema() error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	go_reset_schema(c.sp, c.db)
	return nil
}

// PageSize is the page size of the main database, as PRAGMA page_size
// reads it once SQLite read the schema. It prepares no statement. 0 when
// the connection is broken.
func (c *Conn) PageSize() int {
	if c.brokenErr() != nil {
		return 0
	}
	return int(int32(go_page_size(c.sp, c.db)))
}

// Synchronous is the synchronous of the main database of the connection,
// as PRAGMA synchronous reads it: 0 OFF, 1 NORMAL, 2 FULL, 3 EXTRA. The
// read is the driver's own: the authorizer of the connection is not asked
// about it, nor about what SQLite prepares for it, and allows.
func (c *Conn) Synchronous() (int, error) {
	if err := c.brokenErr(); err != nil {
		return 0, err
	}
	c.st.unasked = true
	defer func() { c.st.unasked = false }()
	s, _, err := c.Prepare("PRAGMA main.synchronous")
	if err != nil {
		return 0, err
	}
	defer s.Finalize()
	row, err := s.Step()
	if err != nil {
		return 0, err
	}
	if !row {
		return 0, errors.New("csqlite: PRAGMA synchronous gave no row")
	}
	return int(s.ColumnInt64(0)), nil
}

// WALAutoCheckpoint is the wal_autocheckpoint of the connection, as PRAGMA
// wal_autocheckpoint reads it, also while TakeAutoCheckpoint has them. It
// prepares no statement.
func (c *Conn) WALAutoCheckpoint() (int, error) {
	if err := c.brokenErr(); err != nil {
		return 0, err
	}
	return int(int32(go_wal_autocheckpoint(c.sp, c.db))), nil
}

// SetWALAutoCheckpoint sets wal_autocheckpoint as PRAGMA
// wal_autocheckpoint=n does (sqlite3_wal_autocheckpoint): SQLite runs the
// automatic checkpoints of the connection again, each n frames, none for 0.
// It prepares no statement.
func (c *Conn) SetWALAutoCheckpoint(n int) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if n < 0 || n > math.MaxInt32 {
		n = 0 // as the PRAGMA reads a negative one
	}
	return c.err(int(int32(sqlite3_wal_autocheckpoint(c.sp, c.db, uintptr(n)))))
}

// funcDenied starts the message of SQLite for a function its authorizer
// denied ("not authorized to use function: %#T", in sqlite3ResolveExprNames
// and authFunctions). A later error of the statement replaces it.
const funcDenied = "not authorized to use function: "
