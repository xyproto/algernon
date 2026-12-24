// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

// Package sqlite is a SQLite driver for database/sql that needs no cgo.
//
// Open opens a database with what a server needs already chosen:
//
//	db, err := sqlite.Open("app.db")
//
// The driver also registers itself as "sqlite", and sql.Open("sqlite",
// "app.db") opens the same database with the pool of database/sql (OptimizePool
// gives it the pool of Open). modernc.org/sqlite and
// github.com/glebarez/go-sqlite register the same name, so a program that
// imports one of them as well panics at start.
//
// # What the driver chooses
//
// A database opened with nothing but its name is not as SQLite alone would
// open it. The driver chooses when a call waits and where the bytes go,
// never what a statement returns or whether a commit is on the disk:
//
//   - The file is put in WAL mode (PRAGMA journal_mode=WAL), where readers
//     and the writer do not wait for each other. Not when the DSN has a
//     _pragma=journal_mode of its own (_pragma=journal_mode(delete) for a
//     rollback journal, _pragma=journal_mode to leave the file as it is),
//     and not on a connection that only reads (mode=ro, a file that cannot
//     be written, _pragma=query_only). A file that cannot be put in WAL
//     mode as a connection opens is opened in the mode it has.
//   - A transaction starts with BEGIN IMMEDIATE: it waits its turn for the
//     write lock, so one that reads and then writes does not fail halfway
//     with "database is locked". Start a transaction that only reads with
//     sql.TxOptions{ReadOnly: true}, or it holds the write lock while it
//     reads, and the writers that wait for it longer than the busy timeout
//     fail. _txlock=deferred starts transactions as SQLite does, and so
//     does a connection that cannot write (mode=ro, PRAGMA query_only).
//   - A connection waits 5 seconds for a lock (busy_timeout).
//
// synchronous is SQLite's FULL, and foreign keys are off, as in SQLite.
//
// # The data source name
//
// A file name, ":memory:", or a URI ("file:app.db?mode=ro"), which SQLite
// reads itself (https://sqlite.org/uri.html). These parameters are the
// driver's and SQLite does not see them:
//
//   - _pragma=name(value): a PRAGMA run on every new connection, in order.
//     It may be given more than once. Not optimize, which may write: run it
//     with Exec once the database is open.
//   - _txlock=immediate, deferred or exclusive: how BEGIN starts a
//     transaction (immediate by default, see above). A read-only
//     transaction always starts deferred, and so does every transaction of
//     a connection SQLite opened read-only, unless _txlock is given.
//   - _time_format=sqlite: how a time.Time is written. The only format, and
//     the default, is "2006-01-02 15:04:05.999999999-07:00".
//   - _wal_limit=bytes: the length of the WAL past which the driver starts
//     it over, waiting up to 100 ms for the readers that still use it. In
//     WAL mode, reads that overlap without a gap otherwise let the WAL grow
//     as long as they last. 67108864 (64 MiB) by default, 0 for no limit.
//
// In WAL mode the driver runs the automatic checkpoints of its connections:
// one each time the WAL has grown by wal_autocheckpoint frames, where SQLite
// runs one after every commit once the WAL is that long. PRAGMA
// wal_autocheckpoint reads and sets it as before.
//
// # Foreign keys in a migration
//
// PRAGMA foreign_keys does nothing inside a transaction
// (https://sqlite.org/pragma.html#pragma_foreign_keys). So with
// _pragma=foreign_keys(1), a migration that rebuilds a table as SQLite
// describes (https://sqlite.org/lang_altertable.html#otheralter) inside a
// transaction runs with foreign keys on, also when it runs PRAGMA
// foreign_keys=OFF itself. Its DROP TABLE then deletes, without an error,
// every row of another table that refers to the table with ON DELETE
// CASCADE. Migration tools such as goose and golang-migrate run each file in
// a transaction by default. Turn foreign keys off on a connection of its
// own before BEGIN, check them before COMMIT, and close that connection so
// that the pool never hands it out:
//
//	conn, err := db.Conn(ctx)
//	if err != nil {
//		return err
//	}
//	// Returning driver.ErrBadConn closes conn and takes it out of the pool.
//	defer conn.Raw(func(any) error { return driver.ErrBadConn })
//	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
//		return err
//	}
//	tx, err := conn.BeginTx(ctx, nil)
//	if err != nil {
//		return err
//	}
//	defer tx.Rollback()
//	// The migration, then PRAGMA foreign_key_check with tx: any row it
//	// gives is a reference the migration broke, so return before Commit.
//	return tx.Commit()
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
	"github.com/liustack/sqlite/internal/replhook"
)

func init() {
	sql.Register("sqlite", &Driver{})
}

// Driver is the database/sql driver.
type Driver struct{}

// Open opens a connection to the database named by dsn.
func (d *Driver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

// OpenConnector parses dsn once for every connection of a pool.
func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	return NewConnector(dsn)
}

// Connector opens connections to one database.
type Connector struct {
	name    string // what SQLite opens
	pragmas []string
	// setsWAL says which of pragmas does nothing but put the main database
	// in WAL mode: setUp runs those as it runs its own (conn.setWAL).
	setsWAL []bool
	begin   string
	// chosen says the driver chose begin, as the DSN has no _txlock: a
	// connection SQLite opened read-only then starts its transactions
	// with BEGIN, as it has nothing to wait its turn for.
	chosen bool
	// wal says the DSN has no _pragma=journal_mode: a connection that can
	// write puts the database in WAL mode as it opens.
	wal bool
	// walLimit is _wal_limit: the length in bytes past which the driver
	// starts the WAL over, 0 for never but while the staging folder keeps the
	// WAL (wallimit.go).
	walLimit int64
	opts     options // what Register and NewConnector gave
	// key is the same for connectors that open a file the same way: group
	// commit merges statements only between connections of one key.
	key string
	// queues are the queues opened on the database of the connector, for
	// Stats (queuehook.Register).
	queues queuehook.Queues
	// closers are run by Close, in order (onClose). closed says Close ran.
	// signal is the signal of the file of the connector, once a queue asked
	// for it (queuehook.Of), which Close fires. It is weak, so that the
	// driver lets go of the signal (addSignal) while the program keeps the
	// sql.DB.
	closeMu sync.Mutex
	closers []*func() error
	closed  bool
	signal  weak.Pointer[queuehook.Signal]
}

// NewConnector parses dsn, for sql.OpenDB. Its connections get what
// Register gave, then opts.
func NewConnector(dsn string, opts ...Option) (*Connector, error) {
	c := &Connector{begin: "BEGIN IMMEDIATE", chosen: true, wal: true, walLimit: defaultWALLimit}
	c.queues.OnClose = c.onClose
	o, setKey, err := applyOptions(opts)
	if err != nil {
		return nil, err
	}
	c.opts = o
	if strings.IndexByte(dsn, 0) >= 0 {
		// SQLite would read the name up to it, and the driver all of it.
		return nil, errors.New("sqlite: data source name: a NUL byte")
	}
	name, query, _ := strings.Cut(dsn, "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		return nil, fmt.Errorf("sqlite: data source name %q: %w", dsn, err)
	}
	for _, p := range q["_pragma"] {
		if strings.EqualFold(pragmaName(p), "optimize") {
			// It may run ANALYZE, a write, as the connection opens, which
			// takes no write lock of the driver (setUp): it would fail with
			// SQLITE_BUSY, or wait in SQLite's busy handler, while another
			// connection of the process writes.
			return nil, errors.New("sqlite: _pragma=optimize: run it once the database is open, db.Exec(\"PRAGMA optimize=0x10002\") at start and db.Exec(\"PRAGMA optimize\") now and then, so that it waits for the write lock as a write does")
		}
		if strings.EqualFold(pragmaName(p), "journal_mode") {
			c.wal = false
		}
		c.pragmas = append(c.pragmas, "PRAGMA "+p)
		c.setsWAL = append(c.setsWAL, pragmaSetsWAL(p))
	}
	switch l := q.Get("_txlock"); l {
	case "":
	case "deferred":
		c.begin, c.chosen = "BEGIN", false
	case "immediate", "exclusive":
		c.begin, c.chosen = "BEGIN "+strings.ToUpper(l), false
	default:
		return nil, fmt.Errorf("sqlite: _txlock=%s: want deferred, immediate or exclusive", l)
	}
	switch f := q.Get("_time_format"); f {
	case "", "sqlite":
	default:
		return nil, fmt.Errorf("sqlite: _time_format=%s: the only format is sqlite", f)
	}
	if v, ok := q["_wal_limit"]; ok {
		n, err := strconv.ParseInt(v[len(v)-1], 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("sqlite: _wal_limit=%s: want a size in bytes, or 0 for no limit", v[len(v)-1])
		}
		c.walLimit = n
	}
	if q.Get("cache") == "shared" {
		// SQLite is built without shared cache (engine/sqlite.c), and would
		// open each connection its own database without a word.
		return nil, errors.New("sqlite: cache=shared is not built in: use file:/name?vfs=memdb for a memory database that connections share")
	}
	for k := range q {
		switch {
		case k == "_pragma", k == "_txlock", k == "_time_format", k == "_wal_limit":
			q.Del(k)
		case strings.HasPrefix(k, "_"):
			return nil, fmt.Errorf("sqlite: unknown parameter %s: the driver takes _pragma, _txlock, _time_format and _wal_limit (for example _pragma=foreign_keys(1))", k)
		}
	}
	if strings.HasPrefix(name, "file:") {
		if len(q) > 0 {
			name += "?" + q.Encode()
		}
	} else if len(q) > 0 {
		return nil, fmt.Errorf("sqlite: data source name %q: SQLite reads parameters only from a file: URI", dsn)
	}
	c.name = name
	c.key = name + "\x00" + strings.Join(c.pragmas, "\x00") + "\x00" + setKey
	return c, nil
}

// Connect opens a connection.
func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	cc, err := csqlite.Open(c.name, csqlite.OpenReadWrite|csqlite.OpenCreate|csqlite.OpenURI|csqlite.OpenNoMutex, "")
	if err != nil {
		return nil, err
	}
	conn := &conn{c: cc, begin: c.begin, key: c.key, walLimit: c.walLimit, sharedMemory: c.sharedMemory(), queues: &c.queues, connector: c}
	// A connection that does not open is ended as any connection is, also
	// when its init panics: a PRAGMA of the DSN, or an init, that failed
	// with a write transaction open holds the write lock, which goes back
	// once SQLite holds nothing of the file.
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	// A PRAGMA of the DSN may wait for a lock.
	conn.waitCtx = ctx
	conn.settingUp = true
	alone, err := c.setUp(conn)
	conn.waitCtx, conn.settingUp = nil, false
	if err != nil {
		return nil, ctxErr(ctx, err)
	}
	// The init writes as the program does, and the connection stays alone
	// until its rules are on.
	if err := c.activate(ctx, conn); err != nil {
		return nil, err
	}
	if conn.gate != nil && conn.c.TakeCommitted() {
		// A PRAGMA of the DSN, or the init, committed: the connection goes
		// to the program once that is in the replica (gate.go).
		if err := conn.gate.Done(ctx, replhook.Call{Wait: true}); err != nil {
			return nil, err
		}
	}
	conn.alone = alone || c.opts.alone()
	ok = true
	return conn, nil
}

// setUp makes conn, just opened, what the connector says. alone says conn
// runs differently from the others of its key, so that it never merges:
// Connect makes it conn.alone once the init and the rules are on too.
func (c *Connector) setUp(conn *conn) (alone bool, err error) {
	cc := conn.c
	// A write of a PRAGMA below gives the lock back as any write does, which
	// would run a batch of the queue on this connection, with the PRAGMAs
	// after it not applied yet. alone, until Connect sets it.
	conn.alone = true
	var attached bool
	if path := cc.Filename("main"); path != "" {
		if conn.wl, err = openWriteLock(path, conn); err != nil {
			return false, err
		}
		cc.SetWakeTables(queueTables{conn.wl})
		// Another process may replicate the file: the connection then
		// writes as its replicator needs. Or its staging folder is there:
		// the connection leaves the WAL for the next replica.Start.
		conn.wl.probe(path)
		conn.wl.mu.Lock()
		attached, conn.replGen = conn.wl.keepWAL, conn.wl.replGen.Load()
		gate := conn.wl.gate
		conn.wl.mu.Unlock()
		if gate != nil {
			// A PRAGMA of the DSN that commits makes Connect wait (gate.go).
			conn.setGate(gate)
		}
		cc.SetBusy(conn.busyWait, conn.noteLock)
		cc.SetSleep(conn.sleepRead)
	} else {
		cc.SetBusy(conn.busyWait, nil)
	}
	if attached {
		// The replicator runs every checkpoint, after it has read the
		// frames (replhook.AttachOpen), also against the PRAGMAs of the
		// connector.
		if err := conn.replicate(true); err != nil {
			return false, err
		}
	}
	if err := c.opts.setUp(cc); err != nil {
		return false, err
	}
	if err := cc.BusyTimeout(5000); err != nil {
		return false, err
	}
	// The statements of the PRAGMAs wait for the write lock as long as SQLite
	// would (beginWrite).
	conn.changed()
	for i, p := range c.pragmas {
		var err error
		if c.setsWAL[i] {
			err = conn.setWAL(p)
		} else {
			err = conn.execPragmas(p)
		}
		if err != nil {
			return false, fmt.Errorf("sqlite: %s: %w", p, err)
		}
		// PRAGMA busy_timeout puts SQLite's own busy handler back.
		conn.changed()
	}
	if err := c.choose(conn); err != nil {
		return false, err
	}
	// A connection SQLite opened read-only, as when the file is, runs
	// differently from the others of its key. So does one the DSN gave
	// defer_foreign_keys, which SQLite turns off at the end of each
	// transaction: connections that had one and connections that had none
	// differ.
	if cc.ReadOnly() {
		return true, nil
	}
	if len(c.pragmas) > 0 {
		dfk, err := pragmaInt(cc, "defer_foreign_keys")
		if err != nil {
			return false, err
		}
		return dfk != 0, nil
	}
	return false, nil
}

// choose gives conn what the driver chooses where the DSN says nothing:
// BEGIN IMMEDIATE for its transactions and WAL mode for its file. It runs
// after the PRAGMAs of the DSN, which come first in everything: a page size
// for a new file, a busy timeout, query_only.
//
// What the driver chooses does not fail an open that would work without
// it. A file that cannot be put in WAL mode now (a directory that cannot be
// written, a disk that is full, another program that holds the file) is
// opened in the mode it has, and the next connection asks again. Two things
// end the open: the end of the context, and a file that is not a database,
// which no statement would get past.
func (c *Connector) choose(conn *conn) error {
	cc := conn.c
	if cc.ReadOnly() {
		// It cannot write: BEGIN IMMEDIATE would take the write lock of
		// the process for nothing.
		if c.chosen {
			conn.begin = "BEGIN"
		}
		return nil
	}
	conn.chosen = c.chosen
	var queryOnly, deferFK bool
	if len(c.pragmas) > 0 {
		var err error
		if queryOnly, err = cc.QueryOnly(); err != nil {
			return err
		}
		on, err := pragmaInt(cc, "defer_foreign_keys")
		if err != nil {
			return err
		}
		deferFK = on != 0
	}
	if !c.wal || conn.wl == nil || queryOnly {
		return nil
	}
	err := conn.setWAL(chosenWAL)
	if deferFK {
		// SQLite turns it off at the end of every transaction, that of
		// the PRAGMA too: it is for the first one of the program.
		if err := cc.Exec("PRAGMA defer_foreign_keys=1"); err != nil {
			return err
		}
	}
	if err == nil {
		return nil
	}
	if ctx := conn.waitCtx; ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var e *csqlite.Error
	if errors.As(err, &e) && e.Code() == 26 { // SQLITE_NOTADB
		return err
	}
	return nil
}

// chosenWAL is the PRAGMA the driver runs where the DSN names no journal
// mode.
const chosenWAL = "PRAGMA main.journal_mode=WAL"

// setWAL runs stmt, a PRAGMA that puts the main database of c in WAL mode:
// chosenWAL, or the one of the DSN.
//
// The change of the mode writes the file, and SQLite reads the file before
// it takes the lock to write it. Of two connections that ask at once, the
// second finds the file changed under it, and SQLite gives it SQLITE_BUSY
// without calling the busy handler: every program that opens a new
// database with more than one connection would see "database is locked"
// now and then. So the connections of the process ask one after the other,
// under the write lock of the file, and one that another process was ahead
// of asks again, for as long as it would wait for a lock.
func (c *conn) setWAL(stmt string) error {
	if c.wl == nil {
		return c.c.Exec(stmt) // no file: nothing changes
	}
	// A file in WAL mode already is only read, which waits for no writer.
	mode, err := c.journalMode()
	if err != nil {
		return err
	}
	if strings.EqualFold(mode, "wal") {
		if stmt == chosenWAL {
			return nil
		}
		return c.c.Exec(stmt) // it may name attached databases too
	}
	ms, _ := c.c.BusyTimeoutNow()
	timeout := time.Duration(ms) * time.Millisecond
	if err := c.wl.acquireWrite(c.waitCtx, timeout, nil); err != nil {
		return err
	}
	defer c.wl.release(nil)
	deadline := time.Now().Add(timeout)
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err := c.c.Exec(stmt)
		var e *csqlite.Error
		if !errors.As(err, &e) || e.ExtendedCode() != 5 || !time.Now().Before(deadline) {
			return err
		}
		t := time.NewTimer(wait)
		select {
		case <-c.waitCtx.Done():
			t.Stop()
			return err // SQLITE_BUSY: Connect gives the error of the context
		case <-t.C:
		}
	}
}

// journalMode is the journal mode of the main database, read.
func (c *conn) journalMode() (mode string, err error) {
	s, _, err := c.c.Prepare("PRAGMA main.journal_mode")
	if err != nil {
		return "", err
	}
	row, err := s.Step()
	if err == nil && row {
		mode, err = s.ColumnText(0)
	}
	s.Finalize()
	return mode, err
}

// execPragmas runs p, a _pragma value of the DSN, one statement at a time,
// as execAll runs the statements of an Exec. A PRAGMA may be followed by
// other statements, ATTACH too: the attached files are brought in line
// after each (syncAttached), so that an ATTACH of a replicated file fails
// before a statement after it writes to the file. Each statement is
// prepared only to find where it ends, once the ones before it ran: one may
// name a schema an ATTACH before it makes. A value that sets a rollback
// journal mode is one statement, and is not prepared here: the first read
// of the file waits in turn with the writers (execPragma).
func (c *conn) execPragmas(p string) error {
	if _, ok := pragmaSetsJournalMode(strings.TrimPrefix(p, "PRAGMA ")); ok {
		return c.execPragma(p)
	}
	was := c.c.ChangedItself()
	for rest := p; ; {
		s, tail, err := c.c.Prepare(rest)
		c.c.SetChangedItself(was)
		if err != nil {
			return err
		}
		if s == nil {
			return nil
		}
		s.Finalize()
		if err := c.execPragma(rest[:len(rest)-len(tail)]); err != nil {
			return err
		}
		if err := c.syncAttached(); err != nil {
			return err
		}
		// What it set holds for the statements after it, its busy timeout
		// too, as after a statement of an Exec that changes the connection.
		c.changed()
		if csqlite.NoStatement(tail) {
			return nil
		}
		rest = tail
	}
}

// execPragma runs stmt, a statement of a _pragma value of the DSN that does
// not put the main database in WAL mode, as the connection opens.
//
// One that writes the file (user_version, application_id,
// incremental_vacuum) takes the write lock of the file first, as a write
// does: the writers of the process wait for each other in its queue, and off
// the queue this one would meet them at SQLite's lock, sleep as its busy
// handler does and, beside writers that never pause, wait its whole
// busy timeout. It also keeps the replicator's rule that no frame comes
// while the lock is held. The lock is taken and given back as for a
// statement of an Exec (beginWrite, endWrite): a write in a transaction an
// earlier statement of the value began finds it held already, and the
// statement that ends the transaction gives it back, so the replicator
// learns of the commit and the checkpoints are counted.
//
// SQLite says whether it writes: the statement is prepared and asked
// (sqlite3_stmt_readonly). Preparing only looks: the connection does not
// count as changed, as it does not for the PRAGMA run by Exec, since every
// connection of the DSN has it.
func (c *conn) execPragma(stmt string) error {
	if c.wl == nil {
		return c.c.Exec(stmt)
	}
	var writes bool
	// SQLite compiles journal_mode with no value to the opcode that changes
	// it, and calls the statement a write, but it only reads the mode. Of
	// the PRAGMAs with no value, only this one is read-only in effect and
	// not read-only for SQLite (the others are incremental_vacuum, optimize
	// and wal_checkpoint, which write or checkpoint).
	if _, name, rest := pragmaParts(strings.TrimPrefix(stmt, "PRAGMA ")); strings.EqualFold(name, "journal_mode") &&
		strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ";")) == "" {
		writes = false
	} else if _, ok := pragmaSetsJournalMode(strings.TrimPrefix(stmt, "PRAGMA ")); ok {
		// It sets a rollback journal mode. SQLite keeps only WAL mode in
		// the file: a rollback mode is the connection's own, and to change
		// from one to another writes nothing (it may delete a journal file
		// it would have kept, when no other connection writes). Only
		// leaving WAL mode writes the file. So the mode of the file is
		// read, as in setWAL, and the write lock taken only for WAL.
		//
		// That read is the first of the file, which with a rollback
		// journal a writer of the process keeps out while it commits.
		// Waiting for the gap after that commit, the connection would race
		// the next writer, and with every core busy the writers win each
		// time: it would wait half its busy timeout (gapWait) before it
		// opened. So then it waits for the write lock, in turn with the
		// writers, and runs the PRAGMA under it. A write transaction that
		// has not started to commit does not keep the read out, and the
		// connection does not wait for it.
		c.toQueue = true
		mode, err := c.journalMode()
		c.toQueue = false
		writes = err != nil || strings.EqualFold(mode, "wal")
	} else {
		var err error
		if writes, err = c.pragmaWrites(stmt); err != nil {
			return err
		}
	}
	if err := c.beginWrite(c.waitCtx, !writes); err != nil {
		return err
	}
	err := c.c.Exec(stmt)
	c.endWrite()
	return err
}

// pragmaWrites says one of the statements of stmt may write the database.
// A statement after the first that SQLite cannot prepare yet, as one that
// needs an ATTACH of an earlier one, counts as a write: the lock costs
// little, and Exec tells the error.
func (c *conn) pragmaWrites(stmt string) (bool, error) {
	was := c.c.ChangedItself()
	defer c.c.SetChangedItself(was)
	for first := true; ; first = false {
		s, tail, err := c.c.Prepare(stmt)
		if err != nil {
			if first {
				return false, err
			}
			return true, nil
		}
		if s == nil {
			return false, nil
		}
		writes := !s.ReadOnly()
		s.Finalize()
		if writes {
			return true, nil
		}
		if tail == "" {
			return false, nil
		}
		stmt = tail
	}
}

// pragmaSetsWAL says p, a _pragma value, does nothing but put the main
// database in WAL mode (and with no schema, the attached ones):
// "journal_mode(WAL)", "main.journal_mode = 'wal'".
func pragmaSetsWAL(p string) bool {
	mode, ok := pragmaSetsJournalMode(p)
	return ok && strings.EqualFold(mode, "wal")
}

// pragmaSetsJournalMode says p, a _pragma value, sets the journal mode of
// the main database (and with no schema, the attached ones) and runs
// nothing else, and to which mode:
// "journal_mode(delete)", "main.journal_mode = 'delete'".
func pragmaSetsJournalMode(p string) (mode string, ok bool) {
	schema, name, rest := pragmaParts(p)
	if !strings.EqualFold(name, "journal_mode") || schema != "" && !strings.EqualFold(schema, "main") {
		return "", false
	}
	rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ";"))
	switch {
	case strings.HasPrefix(rest, "="):
		rest = rest[1:]
	case strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")"):
		rest = rest[1 : len(rest)-1]
	default:
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if strings.Contains(rest, ";") {
		// Another statement follows, which may write.
		return "", false
	}
	if n := len(rest); n >= 2 && (rest[0] == '\'' || rest[0] == '"') && rest[n-1] == rest[0] {
		rest = rest[1 : n-1]
	}
	return rest, true
}

// pragmaName is the name of the PRAGMA a _pragma value starts with, without
// its schema: optimize for "main.optimize(0x10002)". A name in quotes is
// read without them. "" when the value starts with something else.
func pragmaName(p string) string {
	_, name, _ := pragmaParts(p)
	return name
}

// pragmaParts splits a _pragma value into the schema it names ("" for
// none), the name of the PRAGMA, and what follows the name.
func pragmaParts(p string) (schema, name, rest string) {
	quotes := map[byte]byte{'"': '"', '\'': '\'', '`': '`', '[': ']'}
	ident := func(s string) (string, string) {
		s = strings.TrimLeft(s, " \t\r\n")
		if s == "" {
			return "", s
		}
		if end, ok := quotes[s[0]]; ok {
			i := strings.IndexByte(s[1:], end)
			if i < 0 {
				return "", ""
			}
			return s[1 : 1+i], s[2+i:]
		}
		i := 0
		for i < len(s) && (s[i] == '_' || s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z' || s[i] >= 0x80) {
			i++
		}
		return s[:i], s[i:]
	}
	name, rest = ident(p)
	if r := strings.TrimLeft(rest, " \t\r\n"); strings.HasPrefix(r, ".") {
		schema = name
		name, rest = ident(r[1:])
	}
	return schema, name, rest
}

// pragmaInt reads the value of a PRAGMA that is a number.
func pragmaInt(c *csqlite.Conn, name string) (int64, error) {
	s, _, err := c.Prepare("PRAGMA " + name)
	if err != nil {
		return 0, err
	}
	defer s.Finalize()
	row, err := s.Step()
	if err != nil || !row {
		return 0, err
	}
	return s.ColumnInt64(0), nil
}

// Close runs what package replica set to run as the database closes, as it
// ends replication, and package queue, as it ends a round of cleanup:
// database/sql calls it from DB.Close, once the connections that are not in
// use are closed.
func (c *Connector) Close() error {
	c.closeMu.Lock()
	fs := c.closers
	c.closers = nil
	c.closed = true
	sig := c.signal.Value()
	c.closeMu.Unlock()
	var errs []error
	for _, f := range fs {
		errs = append(errs, (*f)())
	}
	// A queue that waits on the database looks again, and finds it closed.
	if sig != nil {
		sig.Fire()
	}
	return errors.Join(errs...)
}

// onClose makes Close run f, until remove. ok is false, and f never runs,
// when Close ran already.
func (c *Connector) onClose(f func() error) (remove func(), ok bool) {
	p := &f
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil, false
	}
	c.closers = append(c.closers, p)
	c.closeMu.Unlock()
	return func() {
		c.closeMu.Lock()
		c.closers = slices.DeleteFunc(c.closers, func(q *func() error) bool { return q == p })
		c.closeMu.Unlock()
	}, true
}

// Driver is the driver of the connector.
func (c *Connector) Driver() driver.Driver { return &Driver{} }
