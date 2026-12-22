// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/internal/vfs"
)

type conn struct {
	c      *csqlite.Conn
	begin  string
	closed bool
	// sharedMemory says the database is in memory and the connections of
	// the connector share it (Connector.sharedMemory).
	sharedMemory bool

	wl      *writeLock // the file's write lock, nil for memory
	writing bool       // the connection holds wl
	// leading says the connection runs a batch of the queue (runBatch),
	// which it does holding wl with writing false.
	leading bool
	// queues are those of the connector (Connector.queues), which Stats
	// lists while the connection is open.
	queues *queuehook.Queues
	// shared and keepOut are the connection's part of the counts of wl, and
	// waitCtx is the context of what the connection runs now outside a
	// step: a prepare, a BEGIN, the PRAGMAs of the DSN (busy.go).
	shared, keepOut int32
	waitCtx         context.Context
	// wake says a statement of the write the connection is in, or is about
	// to run, carried queuehook.Wake: the signal of the file fires as the
	// write ends (writeLock.release).
	wake        bool
	busyTimeout time.Duration
	walLimit    int64            // the WAL is started over once it is longer, in bytes: 0 for never, but see walLimitOf (wallimit.go)
	replicated  bool             // the connection is set up for replication of its file: its replicator checkpoints (replhook.go)
	replGen     uint32           // the writeLock.replGen it was set up for
	walWas      int64            // the wal_autocheckpoint it had before it was set up for replication
	attached    []attachment     // the files attached to the connection (replhook.go)
	walEvery    int64            // an automatic checkpoint each so many frames of WAL: 0 for none (checkpoint.go)
	walSQLite   bool             // SQLite runs the automatic checkpoints of the connection, not the driver
	cache       map[string]*stmt // statements of the queue (writer.go)
	control     map[string]*stmt // BEGIN, SAVEPOINT, COMMIT and the like of a batch (writer.go)
	live        *stmt            // the first of its statements that are not finalized (stmt.next)
	queries     map[string]*stmt // statements of QueryContext (cache.go)
	queryTick   uint64           // counts the calls of queryStmt
	queryBytes  int              // what the kept queries hold (stmt.size)
	writes      map[string]*stmt // writes of ExecContext, while the connection never changed itself (cache.go)
	writeTick   uint64           // counts the runs of kept writes
	writeBytes  int              // what the kept writes hold (stmt.size)
	// storedTime says a DATE, DATETIME or TIMESTAMP column is given as SQLite
	// stores it, not as a time.Time (extapi.StoredTime).
	storedTime bool
	// schemaChecks counts the times a failed prepare looked whether the
	// schema of the connection was old (prepare), for the tests.
	schemaChecks int

	// key is the connector's key: group commit merges only between
	// connections of one key (writer.go).
	key string
	// connector is the connector that opened the connection, whose Close
	// runs what replhook.Bind was given.
	connector *Connector
	// settingUp says the connection runs what its connector sets up as it
	// opens: a write of a PRAGMA of the DSN is not a write of the program
	// (writeLock.wrote).
	settingUp bool
	// toQueue says a read that a writer of the process keeps out of the
	// file gets SQLITE_BUSY at once, so that the connection waits for the
	// write lock instead (execPragma).
	toQueue bool
	// holdFrames and holdSalt are the WAL as the connection took the write
	// lock, while the file was not known to be written (walMoved): holdOK
	// is false when the connection had not read the WAL then.
	holdFrames, holdSalt uint32
	holdOK               bool
	// chosen says the driver chose begin, BEGIN IMMEDIATE: the DSN has no
	// _txlock. A connection with PRAGMA query_only on, which cannot write,
	// then starts its transactions with BEGIN: BEGIN IMMEDIATE would wait
	// for the write lock, and SQLite refuses it.
	chosen bool
	// alone says the connection never merges from the start: SQLite opened it
	// read-only, its DSN turns defer_foreign_keys on, or its connector has an
	// authorizer or a limit on the size of a program (options.alone). See
	// private.
	alone bool
	// ruled says the connection has the authorizer of its connector
	// (WithAuthorizer): its BeginTx checks what the authorizer did to BEGIN,
	// and it runs no write of a queue.
	ruled bool
	// limited says the connector sets LimitLength or LimitSQLLength, which
	// the name of an attached database must fit (schemaFits).
	limited bool
	// readOnlyTx says a read-only transaction is open: it takes no write
	// lock.
	readOnlyTx bool
	// tx is the transaction of database/sql that is open, or nil.
	tx *tx
	// bad says the connection is in a state it cannot leave (a transaction
	// that would not roll back): database/sql must drop it.
	bad bool

	// What Stats counts (stats.go). heldChanges and heldRollbacks are the
	// rows the connection changed and the transactions it rolled back, as
	// it took the write lock or last counted a commit, and runTime the time
	// of the call that just ran when it may have committed, until endWrite
	// (a statement, a COMMIT). hits and misses count
	// its queries and writes that found their statement kept, and those
	// that prepared it: Stats reads them as they run.
	heldChanges   int64
	heldRollbacks uint32
	runTime       time.Duration
	hits, misses  atomic.Int64

	// For TrackSQL (sqlstats.go): tracking says the write that runs now is
	// counted, waited is the time the call waited for the write lock, or in
	// the queue until a batch took its statement, and taken is when a batch
	// of another connection took it (clock), 0 when none did.
	tracking      bool
	waited, taken time.Duration

	// gate is the gate of the file (replica.SyncCommit, gate.go), nil for
	// none, as the connection last set itself up for its file or took its
	// write lock, and call what the call that runs now did while it is on.
	// syncFull says synchronous was read FULL or more since the
	// connection last changed.
	gate     *replhook.Gate
	call     gatedCall
	syncFull bool
	// txCtx is the context of the BeginTx of the transaction open now,
	// which its Commit waits with on a gated file (gate.go). It is kept
	// here, not in tx, so that a tx fits in 16 bytes.
	txCtx context.Context
	// bufs holds the rows of each query of c read before it returned
	// (rows.buffer), until the rows close.
	bufs map[*rows]*rowBuf
}

var (
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)
)

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, sql, err := c.prepareOne(ctx, query)
	if err != nil {
		return nil, c.noteErr(err)
	}
	return newStmt(c, s, sql, false), nil
}

// errOneStatement is the error of a query or a prepared statement whose text
// holds more than one statement, or one statement and then something else.
var errOneStatement = errors.New("sqlite: a prepared statement or a query takes one statement: use Exec for several")

// prepareOne prepares a query of one statement, which may be followed by
// spaces and comments. It returns the statement's own text.
func (c *conn) prepareOne(ctx context.Context, query string) (*csqlite.Stmt, string, error) {
	if c.retired() {
		return nil, "", c.refusal()
	}
	s, tail, err := c.prepare(ctx, query)
	if err != nil {
		return nil, "", err
	}
	if s == nil {
		return nil, "", errors.New("sqlite: no statement in the query")
	}
	if !csqlite.NoStatement(tail) {
		// The rest is not prepared to find out: SQLite applies a PRAGMA
		// that sets something as it prepares it.
		s.Finalize()
		return nil, "", errOneStatement
	}
	return s, query[:len(query)-len(tail)], nil
}

// prepare prepares the first statement of query. SQLite runs a PRAGMA that
// sets something as it prepares it, whether the statement runs, or even
// prepares without an error, or not. So after a statement that changes the
// connection, the driver reads its settings again (changed), and the
// statements kept for queries and writes go: they were prepared with the
// settings of before. The connection keeps no write after that (keepsWrite).
//
// For the same reason c is set up for the replication of its file as it is
// now before each prepare (checkReplication), not only as a call starts: a
// PRAGMA the guard refuses would change the connection even so, and
// replication may start during a call, between two statements of an Exec.
//
// Preparing reads the schema the first time, and after it changed, and
// that waits for a lock: a ctx that is done ends the wait (busyWait).
func (c *conn) prepare(ctx context.Context, query string) (*csqlite.Stmt, string, error) {
	if c.closed {
		return nil, "", driver.ErrBadConn
	}
	if err := c.checkReplication(); err != nil {
		return nil, "", err
	}
	c.waitCtx = ctx
	s, tail, err := c.c.Prepare(query)
	if err != nil && c.schemaMayBeOld(ctx, query, err) {
		c.schemaChecks++
		if c.c.SchemaWasOld() {
			s, tail, err = c.c.Prepare(query)
		}
	}
	c.waitCtx = nil
	if err != nil {
		err = ctxErr(ctx, err)
	}
	if c.c.JustChanged() {
		c.changed()
		c.dropQueries()
		c.dropWrites()
	}
	return s, tail, err
}

// schemaMayBeOld says the prepare of query, which failed with err, may have
// failed on a schema of main older than the file's, and may be prepared
// once more after the connection read the schema again (SchemaWasOld). A
// connection keeps the schema it last read until it steps a statement, and
// SQLite fails some statements as it prepares them against that old schema
// without reading it again, as "table t has 3 columns but 2 values were
// supplied": the prepare looks at the schema again only for errors such as
// "no such table". A connection whose writes merge into the batches of
// others steps none of them, and keeps an old schema as long as it only
// writes.
//
// Only an error of code SQLITE_ERROR of a statement that goClassify saw
// reading or writing nothing but tables of main, outside a transaction (a
// statement in one reads the schema of its snapshot), and for a ctx not
// done. Never a PRAGMA: SQLite applies some as it prepares them, so the
// text is not prepared again when it holds the word, as a PRAGMA may fail
// before goClassify sees it (PRAGMA nosuch.user_version = 1). This runs
// only after a prepare failed, and costs nothing otherwise.
func (c *conn) schemaMayBeOld(ctx context.Context, query string, err error) bool {
	var se *csqlite.Error
	return errors.As(err, &se) && se.Code() == ERROR && c.c.PrepareFailedOnMain() &&
		c.c.AutoCommit() && !c.c.InTx() && ctx.Err() == nil && !containsFold(query, "pragma")
}

// containsFold says s holds word in any case of ASCII letters.
func containsFold(s, word string) bool {
	for i := 0; i+len(word) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(word)], word) {
			return true
		}
	}
	return false
}

func newStmt(c *conn, s *csqlite.Stmt, sql string, once bool) *stmt {
	st := &stmt{c: c, s: s, sql: sql, nparams: s.ParamCount(), readOnly: s.ReadOnly(), changesConn: s.ChangesConn(), explain: s.IsExplain(), once: once}
	st.next = c.live
	if c.live != nil {
		c.live.prev = st
	}
	c.live = st
	return st
}

// unlink takes s, which is finalized, out of the statements of c.
func (c *conn) unlink(s *stmt) {
	if s.prev != nil {
		s.prev.next = s.next
	} else {
		c.live = s.next
	}
	if s.next != nil {
		s.next.prev = s.prev
	}
	s.prev, s.next = nil, nil
}

// private says the connection runs differently from the others of its key,
// so it never merges: it opened read-only, or a statement that changes it (a
// PRAGMA that sets something, ATTACH, a temporary object) was prepared on
// it. That counts from the prepare, as SQLite applies some as it prepares
// them, even for a statement the driver then refuses.
func (c *conn) private() bool { return c.alone || c.c.ChangedItself() }

func (c *conn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	// Its statements end first, those with rows open too, which a program
	// that uses the driver without database/sql can leave: SQLite does not
	// close a connection that has a statement. A write with rows open
	// commits as its rows end, and the write lock goes back then (endWrite).
	c.dropQueries()
	c.dropWrites()
	for s := c.live; s != nil; s = c.live {
		if s.rows != nil {
			s.rows.Close()
		}
		s.Close()
	}
	// The write lock goes on once SQLite holds nothing of the file.
	held := false
	if c.writing {
		c.writing = false
		// A broken connection runs no C, and what SQLite holds for it is let
		// go as its files close. A panic out of the C may have left SQLite
		// holding the file's lock in autocommit.
		broken := c.c.Broken()
		if !broken && !c.c.AutoCommit() && (controlFault == nil || controlFault(c, "ROLLBACK") == nil) {
			// A transaction that would not roll back made c bad. Try once
			// more before the lock goes on, without asking the authorizer:
			// no rule keeps the lock.
			c.c.RollbackUnasked()
		}
		if !broken && c.c.AutoCommit() {
			c.wl.release(c)
		} else {
			// It will not roll back: closing c ends it, and the lock goes
			// on after.
			held = true
		}
	}
	if c.wl != nil {
		c.wl.leave()
	}
	err := c.c.Close()
	if held {
		c.wl.release(nil)
	}
	if c.wl != nil {
		closeWriteLock(c.wl, c)
	}
	c.forgetLocks()
	// Once the files are closed: until then they are open.
	for _, a := range c.attached {
		dropAttachment(a.l)
	}
	return err
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.checkReplication(); err != nil {
		return nil, c.noteErr(err)
	}
	if c.gate != nil {
		c.beginCall()
	}
	t, err := c.beginTx(ctx, opts)
	if c.call.on {
		// A BEGIN commits nothing: this only says a refusal.
		if err = c.endCall(ctx, err); err != nil {
			t = nil
		}
	}
	return t, c.noteErr(err)
}

func (c *conn) beginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.retired() {
		return nil, c.refusal()
	}
	if c.ruled && !c.c.AutoCommit() {
		// A SAVEPOINT of the program opened one, and a BEGIN the
		// authorizer ignored would leave the program in it.
		return nil, errTxOpen
	}
	t := &tx{c: c, readOnly: opts.ReadOnly}
	c.txCtx = ctx
	begin := c.begin
	if opts.ReadOnly {
		begin = "BEGIN"
		was, err := c.c.SetQueryOnly(true)
		if err != nil {
			return nil, err
		}
		t.setQueryOnly = !was
		c.readOnlyTx = true
	} else {
		if c.chosen {
			on, err := c.c.QueryOnly()
			if err != nil {
				return nil, err
			}
			if on {
				begin = "BEGIN"
			}
		}
		if begin != "BEGIN" {
			// BEGIN IMMEDIATE and EXCLUSIVE take SQLite's write lock at
			// once.
			if err := c.beginWrite(ctx, false); err != nil {
				return nil, err
			}
		}
	}
	// BEGIN IMMEDIATE waits for the write lock of another process.
	c.waitCtx = ctx
	err := c.execTx(begin)
	c.waitCtx = nil
	if err == nil && c.ruled && c.c.AutoCommit() {
		// The authorizer ignored BEGIN, which SQLite then runs as nothing.
		err = errBeginIgnored
	}
	if err != nil {
		t.restore()
		c.endWrite()
		return nil, ctxErr(ctx, err)
	}
	c.tx = t
	// BEGIN IMMEDIATE on a connection that cannot write starts no write
	// transaction.
	c.endWrite()
	return t, nil
}

// errTxOpen is the error of a BeginTx on a connection with an authorizer
// that is in a transaction already.
var errTxOpen = errors.New("sqlite: BeginTx on a connection in a transaction: a SAVEPOINT or BEGIN run with Exec opened it")

// errBeginIgnored is the error of a BeginTx whose BEGIN the authorizer
// answered with AuthIgnore, which SQLite runs as nothing.
var errBeginIgnored = errors.New("sqlite: BeginTx: the authorizer ignored BEGIN, and no transaction began")

type tx struct {
	c        *conn
	readOnly bool
	// setQueryOnly says BeginTx turned query_only on, for the transaction.
	setQueryOnly bool
}

// end ends the transaction with sql. A COMMIT that fails can leave the
// transaction open (a deferred foreign key, SQLITE_BUSY), and so can one
// the authorizer ignored, which SQLite runs as nothing: it is rolled back
// then, since database/sql is done with it either way, and the Commit
// fails. A ROLLBACK the authorizer refused or ignored is run again without
// asking it (RollbackUnasked): no rule keeps a transaction, or the write
// lock, past the call. Rollback still gives the refusal.
func (t *tx) end(sql string) error {
	c := t.c
	c.tx = nil
	if c.closed {
		// Close rolled the transaction back.
		return driver.ErrBadConn
	}
	if c.bad && sql == "COMMIT" {
		// A connection gone bad runs nothing more (retired), a COMMIT
		// neither: the transaction is rolled back, here or as the
		// connection is closed.
		t.end("ROLLBACK")
		return c.refusal()
	}
	if c.c.AutoCommit() {
		// SQLite ended the transaction before: an error rolled it back, or
		// a statement of the transaction ended it.
		err := t.restore()
		c.endWrite()
		if sql == "COMMIT" {
			return errTxEnded
		}
		return err
	}
	if c.call.on && sql == "COMMIT" && c.c.InWrite() {
		if serr := c.wl.stoppedErr(); serr != nil {
			// The writes to the file stopped while the transaction ran:
			// it rolls back, and nothing of it committed.
			c.call.refused = true
			t.end("ROLLBACK")
			return serr
		}
	}
	held := c.writing
	start := time.Now()
	err := c.execTx(sql)
	c.runTime = time.Since(start)
	if c.call.on && held && sql == "COMMIT" && c.c.AutoCommit() {
		// The write transaction ended with COMMIT: it may have committed.
		c.call.wait = true
	}
	if !c.c.AutoCommit() {
		if err == nil && sql == "COMMIT" {
			err = errCommitIgnored
		}
		if rerr := c.c.RollbackUnasked(); rerr != nil || !c.c.AutoCommit() {
			c.bad = true
		}
	}
	if rerr := t.restore(); err == nil {
		err = rerr
	}
	c.endWrite()
	return err
}

// execTx runs sql, the BEGIN, COMMIT or ROLLBACK of a transaction of
// database/sql. A connection that never changed itself and has no authorizer
// runs the statement it keeps for it (execControl), as a batch runs its own,
// and does not prepare it again on every call. Any other prepares it each
// time, as SQLite runs it with sqlite3_exec. SQLite codes the databases of the
// connection into a BEGIN IMMEDIATE or EXCLUSIVE as it prepares it, and one
// kept from before an ATTACH would not lock the attached file: an ATTACH
// changes the connection. And a BEGIN or COMMIT the authorizer ignored is
// found after it ran (errBeginIgnored, errCommitIgnored): its answers are
// asked for each time.
func (c *conn) execTx(sql string) error {
	if c.ruled || c.c.ChangedItself() {
		return c.c.Exec(sql)
	}
	return c.execControl(sql)
}

// errCommitIgnored is the error of a Commit after whose COMMIT SQLite was
// still in the transaction, with no error: the authorizer ignored it. The
// transaction is rolled back.
var errCommitIgnored = errors.New("sqlite: Commit: COMMIT did not end the transaction (the authorizer ignored it), and it was rolled back")

// errTxEnded is the error of the statements, and the Commit, of a
// transaction that SQLite ended before them.
var errTxEnded = errors.New("sqlite: the transaction already ended: an error rolled it back, or a statement of it ended it")

// txEnded fails a statement of a database/sql transaction that SQLite ended
// already. Run as an autocommit statement, it would commit on its own.
func (c *conn) txEnded() error {
	if c.tx != nil && c.c.AutoCommit() {
		return errTxEnded
	}
	return nil
}

// restore undoes what BeginTx set for a read-only transaction.
func (t *tx) restore() error {
	if !t.readOnly {
		return nil
	}
	t.c.readOnlyTx = false
	if !t.setQueryOnly {
		return nil
	}
	if _, err := t.c.c.SetQueryOnly(false); err != nil {
		t.c.bad = true
		return err
	}
	return nil
}

func (t *tx) Commit() error {
	c := t.c
	ctx := c.txCtx
	c.txCtx = nil
	if c.gate == nil {
		return c.noteErr(t.end("COMMIT"))
	}
	c.beginCall()
	err := t.end("COMMIT")
	return c.noteErr(c.endCall(ctx, err))
}

func (t *tx) Rollback() error {
	t.c.txCtx = nil
	return t.c.noteErr(t.end("ROLLBACK"))
}

// errExecCut is the error of a statement of an Exec, after its first, that
// its connection no longer runs (retired, or the batch it led would not roll
// back).
var errExecCut = errors.New("sqlite: the connection can no longer be used: the statements of the Exec before this one ran, and this one and those after it did not")

// ExecContext runs every statement of query in turn. The arguments go to the
// statements in order: each takes as many as it has parameters, and the last
// every one left, so that arguments that do not fit fail it before it runs.
// A statement that fails ends it: the statements before it stay done.
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	defer c.unmark()
	if err := c.checkReplication(); err != nil {
		return nil, c.noteErr(err)
	}
	if c.gate != nil {
		c.beginCall()
	}
	r, err := c.execAll(ctx, query, args)
	if c.call.on {
		if err = c.endCall(ctx, err); err != nil {
			r = nil
		}
	}
	return r, c.noteErr(err)
}

func (c *conn) execAll(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	// res is the result of the last statement, given as it is: a copy
	// would escape, and cost every Exec an allocation.
	var res *result
	whole := query
	for first := true; ; first = false {
		if !first && csqlite.NoStatement(query) {
			// What follows the last statement: the Exec is done, also when
			// its statements left c retired.
			break
		}
		// A statement before can leave c retired, as it gives the lock back
		// to a batch that would not roll back. c then prepares nothing
		// more: SQLite applies a PRAGMA that sets something as it prepares
		// it, also one that sets something for the whole process
		// (soft_heap_limit).
		if c.retired() {
			if !first {
				return nil, errExecCut
			}
			return nil, c.refusal()
		}
		if first && !c.private() {
			if s := c.writes[whole]; s != nil {
				c.hits.Add(1)
				return c.execKept(ctx, whole, s, args)
			}
		}
		if first {
			c.misses.Add(1)
		}
		s, tail, err := c.prepare(ctx, query)
		if err != nil {
			return nil, err
		}
		if s == nil {
			break
		}
		st := newStmt(c, s, query[:len(query)-len(tail)], false)
		n := min(st.nparams, len(args))
		if csqlite.NoStatement(tail) {
			// The last statement takes every argument left, so that its
			// bind refuses one too many before it runs, as it refuses one
			// too few, alone or in a batch. Found after it ran, they would
			// fail an Exec that committed.
			n = len(args)
		}
		part := make([]driver.NamedValue, n)
		for i := range part {
			part[i] = args[i]
			part[i].Ordinal = i + 1 // its place in this statement
		}
		r, err := st.exec(ctx, part)
		if first && err == nil && csqlite.NoStatement(tail) && c.keepsWrite(st) {
			c.keepWrite(whole, st)
		} else {
			st.Close() // st.s, which prepareAgain may have replaced
		}
		if err != nil {
			if !first && (errors.Is(err, driver.ErrBadConn) || errors.Is(err, errConnHeld)) {
				// database/sql would run the whole Exec again on another
				// connection, and the statements before this one ran.
				err = errExecCut
			}
			return nil, err
		}
		res = r
		args = args[n:]
		query = tail
	}
	if len(args) > 0 {
		return nil, errors.New("sqlite: more arguments than parameters")
	}
	if res == nil {
		// The query holds no statement.
		return &result{}, nil
	}
	return res, nil
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if sqlTrack.Load() {
		return c.queryTracked(ctx, query, args)
	}
	defer c.unmark()
	if err := c.checkReplication(); err != nil {
		return nil, c.noteErr(err)
	}
	st, err := c.queryStmt(ctx, query)
	if err != nil {
		if c.gate != nil {
			// Not known to be a read: it committed nothing (gate.go).
			c.beginCall()
			err = c.endCall(ctx, err)
		}
		return nil, c.noteErr(err)
	}
	if c.gate != nil && !st.s.CannotCommit() {
		c.beginCall()
	}
	r, err := st.query(ctx, args)
	if c.call.on {
		r, err = c.endQuery(ctx, r, err)
	}
	if err != nil {
		if st.kept != "" {
			c.dropQuery(st)
		} else {
			st.Close()
		}
		return nil, c.noteErr(err)
	}
	return r, nil
}

func (c *conn) Ping(ctx context.Context) error {
	if !c.usable() {
		return c.refusal()
	}
	return nil
}

// ResetSession drops a connection IsValid would drop, as database/sql takes
// it from its pool.
func (c *conn) ResetSession(ctx context.Context) error {
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return nil
}

// IsValid says database/sql may keep the connection in its pool: it asks as
// the connection goes back there. A connection that is closed or broken is
// dropped, and so is one still in a transaction (a BEGIN run with Exec and
// never ended): idle in the pool it would hold the file's write lock, which
// every other writer then waits for, and give its next user a transaction
// it did not open. Closing it rolls the transaction back.
func (c *conn) IsValid() bool {
	return c.usable() && c.c.AutoCommit()
}

// usable says the connection can run a statement. One in a transaction its
// program began is usable: a sql.Conn stays with its program between two
// statements, and a Ping there must not drop it.
func (c *conn) usable() bool {
	return !c.closed && !c.bad && !c.c.Broken() && !c.c.Spent() && !c.stopped()
}

// retired says c starts nothing more: it is closed, broken or bad, or SQLite
// ran out of memory, failed an I/O or found the disk full on it
// (csqlite.Conn.Spent) and it is out of its transaction. database/sql drops such a connection
// (IsValid), and what reaches it anyway is refused before it runs
// (refusal), so database/sql runs it on another connection, or closes the
// sql.Conn or sql.Tx it came by.
//
// A bad connection may hold a transaction that only its Close rolls back
// (abandon): a write run in it would succeed, and then be rolled back. Its
// transaction of database/sql commits nothing either (tx.end).
//
// A transaction the error left open goes on to its end: SQLite then undid
// the one statement, as for any other error, and a program may make room
// after SQLITE_FULL and go on. A transaction of database/sql the error ended
// keeps answering that it ended (txEnded) until database/sql is done with it.
func (c *conn) retired() bool {
	return c.closed || c.bad || c.c.Broken() || c.c.Spent() && c.tx == nil && c.c.AutoCommit()
}

// errConnHeld is the error of a call a connection refuses (retired) while
// database/sql still holds it: rows of it are open, or a transaction.
var errConnHeld = errors.New("sqlite: the connection can no longer be used, and ran nothing: close its rows and end its transaction, then close its sql.Conn")

// refusal is the error of a call c refuses, which ran nothing: it is
// retired, or a Ping finds it not usable. It is driver.ErrBadConn, on which
// database/sql runs the call on another connection, or closes the sql.Conn
// or sql.Tx it came by, unless database/sql still holds c: rows of c are
// open, or a transaction of database/sql (tx). Then c is the connection of
// a sql.Conn, or of a sql.Tx that ignores driver.ErrBadConn on its
// statements. database/sql closes a sql.Conn before the call returns, and
// the close waits for its rows and its transaction, which the program ends
// only once the call returned: the call would never return. So then the
// error is one database/sql hands to the program as it is, and the sql.Conn
// stays open until the program closes it. A bad connection keeps the write
// lock until then: every writer of the file waits for that close.
//
// The transaction's own Commit or Rollback gives driver.ErrBadConn when no
// rows are open (tx.end forgets the transaction first): database/sql lets go
// of the transaction's hold before it closes the sql.Conn.
func (c *conn) refusal() error {
	if c.tx != nil {
		return errConnHeld
	}
	for s := c.live; s != nil; s = s.next {
		if s.rows != nil {
			return errConnHeld
		}
	}
	return driver.ErrBadConn
}

// stopped says a failed sync stopped the WAL or the rollback journal of a
// database of c. The WAL opens again only once every connection that has it
// open is closed, and a connection with locking_mode=EXCLUSIVE keeps its
// stopped journal open until it closes. c cannot use the database meanwhile:
// database/sql must drop c.
func (c *conn) stopped() bool {
	wal, journal := vfs.WALsStopped(), vfs.JournalsStopped()
	if !wal && !journal {
		return false
	}
	for _, name := range c.c.Filenames() {
		if wal && vfs.WALStopped(name) || journal && vfs.JournalStopped(name) {
			return true
		}
	}
	return false
}

// unmark drops the mark of queuehook.Wake as a statement ends without the
// write lock in the hands of the connection: the write it was for is over
// and has fired, or the statement failed before it had the lock, and then
// the mark must not wait for a later write that has nothing to do with it.
func (c *conn) unmark() {
	if !c.writing {
		c.wake = false
	}
}

func (c *conn) CheckNamedValue(v *driver.NamedValue) error {
	if _, ok := v.Value.(queuehook.Wake); ok {
		if c.ruled {
			// A write of a queue (PublishTx), whose SQL is not the
			// program's to rule.
			return errRuled("a write of package queue")
		}
		c.wake = true
		return driver.ErrRemoveArgument
	}
	var err error
	v.Value, err = convert(v.Value)
	return err
}
