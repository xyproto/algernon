// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package replhook gives the replicator (replica/internal/capture) what it
// needs of the driver and the driver does not offer its users. Package
// sqlite fills it in as it is initialized.
package replhook

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
)

// WALWait is how long a checkpoint that starts the WAL over, once it is
// past the limit of a connection, waits for the readers: by the driver for
// a file that is not replicated, by the replicator for one that is.
const WALWait = 100 * time.Millisecond

// AttachOpen makes the database file path ready for replication, for
// every connection the driver has open to it and opens from then on: no
// automatic checkpoints, and the PRAGMAs that would checkpoint refused
// (csqlite.Conn.SetGuard). The file must exist. It is found by what it is,
// so a connection that names it another way (case, a short windows name) is
// covered too.
//
// It takes the file's write lock as a writer does, waiting until ctx is
// done, so that every commit of this process to the file comes before it or
// after it, and holding the lock: it fails when the file is attached
// already, or attached to a connection of the process (ATTACH), or when a
// statement of this process wrote to it since the driver opened it, while
// it was not attached (an error under ErrWritten), a PRAGMA of a DSN run as
// a connection opens aside. Then it attaches the file: a connection open
// now sets itself up before its next statement, one opened later as it
// opens. It runs held, and gives the lock back. When held fails, the file is
// detached again and its error returned. A statement that started before
// may still checkpoint once: the WAL then goes on in a way the replicator
// did not see. detach ends it: each connection is as before from its next
// statement on.
//
// committed, if not nil, is called each time a connection of the driver that
// held the file's write lock ends its transaction, before the lock goes to
// the next writer, with the frames in the WAL as it is then and a number
// that changes each time the WAL starts over (csqlite.Conn.WALNow). A
// connection that never read the WAL does not call it: it wrote nothing
// there. It runs on the writer's goroutine and holds the lock meanwhile: the
// writers of the file wait for it, and it must not take the lock (Lock).
// limit is the length of the WAL in bytes past which that connection wants
// it started over, 0 for never (its _wal_limit): on an attached file the
// driver leaves that to committed.
var AttachOpen func(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error) (detach func(), err error)

// AttachGated is AttachOpen with gate, when not nil, the gate of the file
// from the moment it is attached: every call of the program that may
// commit to it waits before it returns (replica.SyncCommit). The gate stays
// with the file once it is detached, until it is attached again, and once
// its writes stop (Stop), until the process ends: it then says what became
// of a call.
var AttachGated func(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error, gate *Gate) (detach func(), err error)

// A Gate makes each call of the program that may have committed to a file
// wait, before it returns, until what it committed is in the replica
// (replica.SyncCommit). The driver calls it on the goroutine of the call,
// with no lock of its own held.
type Gate struct {
	// Refuse is the error of a write about to start in a call that
	// committed nothing yet, nil to let it run. It satisfies what
	// Done says of a refusal.
	Refuse func() error
	// Lo is the mark of the last state staged as a call starts: its
	// commits are staged after it. ok is false while there is none: then
	// only lo.Cut says something.
	Lo func() (lo Mark, ok bool)
	// Done is what the call c gives its caller: it waits first when the
	// call may have committed (c.Wait), for the commits made before.
	Done func(ctx context.Context, c Call) error
}

// A Mark is a TXID staged and the numbering it is of: the TXIDs after a
// damaged staged file are given out again, in the next numbering.
type Mark struct {
	TXID      uint64
	Numbering int
	// Cut is the number of the last cut of a WAL the process made
	// (vfs.WALCutSeq), for a check that no cut after took the commits.
	Cut uint64
}

// A Call is what a call of the program did, for Gate.Done.
type Call struct {
	// Err is the error of the call, nil for none.
	Err error
	// Refused says Err is a refusal: Gate.Refuse, a stop of the writes to
	// the file (Stop), or a connection whose synchronous is below FULL.
	// The statement it is of did not run.
	Refused bool
	// Wait says the call may have committed: a call into SQLite of it
	// committed, it gave the write lock back in autocommit after a
	// statement ran, or a batch that ran a statement of it committed.
	Wait bool
	// Changed says a statement of the call changed rows that committed
	// on this disk, as SQLite counts them: run alone in autocommit, with no
	// error or one whose rows SQLite kept, or in a batch whose COMMIT
	// succeeded, not undone by its SAVEPOINT.
	Changed bool
	// Unknown says SQLite could not tell whether a commit of the call
	// went through: an I/O error, or a full disk, as it committed.
	Unknown bool
	// Lo is Gate.Lo as the call started, when LoOK.
	Lo   Mark
	LoOK bool
}

// ErrWritten is under the error of AttachOpen when a statement of this
// process wrote to the file before it.
var ErrWritten = errors.New("sqlite: written before replication started")

// Bind is what package replica gets from a connection of a database/sql
// pool (sql.Conn.Raw): the database file, as SQLite names it, and onClose,
// which makes f run as the pool closes (DB.Close calls the Close of its
// connector) until remove: onClose gives ok false, and f never runs, once
// the pool closed. It fails for a connection of another driver, and for a
// database in memory, temporary, open read-only or not in WAL mode.
var Bind func(driverConn any) (path string, onClose func(f func() error) (remove func(), ok bool), err error)

// SchemaOf is what a check of a database of the program needs beyond
// SQLite: the functions and collations of the connector of driverConn (a
// connection of a database/sql pool, sql.Conn.Raw), which its indexes may
// use, as a function that gives them to a connection. The modules of
// virtual tables are left out: PRAGMA integrity_check skips a table whose
// module is missing, and a module written in Go has nothing to check.
var SchemaOf func(driverConn any) (func(*csqlite.Conn) error, error)

// SchemaFrom is SchemaOf for opts, sqlite.Option values, after the options
// sqlite.Register gave.
var SchemaFrom func(opts []any) (func(*csqlite.Conn) error, error)

// Lock takes the driver's write lock of an attached file, as a writer does,
// waiting until ctx is done: until unlock, no connection of this process
// writes to the file.
var Lock func(ctx context.Context, path string) (unlock func(), err error)

// TryLock takes the driver's write lock of an attached file only if no one
// holds it: ok is false when a writer does.
var TryLock func(path string) (unlock func(), ok bool, err error)

// Stats is how replication of a file stands, for sqlite.Stats, as
// replica.State says: the phase, the process that uploads, the newest state
// in the replica and its time, how long the oldest staged commit not
// uploaded has waited, the bytes staged and not uploaded, what keeps the
// replica behind ("" when nothing does), the replica, the epoch, the
// staging folder and the version of the head, the fork point once
// another machine took the replica over, and the restores and full copies
// since Start.
type Stats struct {
	Phase        string
	Replicator   int
	LatestTXID   uint64
	LatestTime   time.Time
	Lag          time.Duration
	Pending      int64
	Err          string
	Replica      string
	Epoch        uint64
	Lineage      string
	HeadVersion  uint64
	Fork         string
	Restores     int64
	LastRestore  time.Time
	FullCopies   int64
	LastFullCopy time.Time
}

// SetStats gives the driver the function it calls for the Stats of the
// file path, attached or followed, from any goroutine, until the file is
// neither. The function must return soon and take no lock a write holds.
// SetStats fails when the file is neither.
var SetStats func(path string, stats func() Stats) error

// LockFile is the lock of the staging of the database file db, which the
// process that replicates db holds (an flock on unix, LockFileEx of a byte
// past the end on windows): <db>-replica/lock. The lock goes with the
// process. A lock file holds no data and stays readable while it is held.
func LockFile(db string) string {
	return filepath.Join(db+"-replica", "lock")
}

// Held says another process holds the lock of the staging of the database
// file db, LockFile(db): it replicates db. It takes a shared lock of the
// file for a moment, so a process that tries to take the lock just then
// fails, and tries again. It creates nothing. A lock file that is not
// there is held by no one, and one this process cannot open, such as one
// of another user, is held: the process that holds it may be uploading.
func Held(db string) bool { return HeldFile(LockFile(db)) }

// Staging says whether the lock file of the staging of the database file
// db is there, LockFile(db), and held as Held says, with one open of it: a
// replicator made the staging folder and may start again from it. A lock
// file this process cannot open is there and held.
func Staging(db string) (there, held bool) {
	f, err := os.Open(LockFile(db))
	if err != nil {
		if NoLock(err) {
			return false, false
		}
		return true, true
	}
	defer f.Close()
	return true, heldFile(f)
}

// HeldFile says another process holds the lock of the lock file name, as
// Held does for the lock of the staging.
func HeldFile(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return !NoLock(err)
	}
	defer f.Close()
	return heldFile(f)
}

// Follow sets the database file path up as a file another process
// replicates, for every connection the driver has open to it and opens
// from then on, until unfollow: no automatic checkpoints, and the PRAGMAs
// that would checkpoint refused, as AttachOpen does, so that the frames of
// this process stay in the WAL for the process that stages them. It takes
// the file's write lock as a writer does, waiting until ctx is done, and
// fails as AttachOpen does when a statement of this process wrote to the
// file before (ErrWritten), or the file is attached to a connection
// (ATTACH). AttachOpen may come while it follows, when this process takes
// over.
var Follow func(ctx context.Context, path string) (unfollow func(), err error)

// Stop stops the writes of the program to the database file path in this
// process, until the process ends: every statement that would take the
// driver's write lock of the file gets err instead, before it runs, also
// those that wait for the lock or sit in the queue of group commit as it
// stops. A transaction that holds the lock then ends as it would. Reads
// go on, and so do the replicator's own takes of the lock (Lock,
// TryLock). Another database cannot ATTACH the file from then on. The
// first err given stays.
var Stop func(path string, err error) error

// Stopped is the err of Stop for the database file path, nil when its
// writes did not stop in this process.
var Stopped func(path string) error

// NoLock says err, of opening LockFile, means there is no lock file: no
// process replicates the database. Any other error does not tell.
func NoLock(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// The lock files of the staging this process holds (HoldStaging): each
// open file, which the note keeps from the collector, so that a lock noted
// as held is held, and what it is, to compare.
var holding struct {
	sync.Mutex
	files []heldStaging
}

type heldStaging struct {
	f  *os.File
	st os.FileInfo
}

// HoldStaging notes that this process holds the lock of the staging whose
// open lock file is f, until letGo: CheckpointGuard lets its checkpoints
// through. While noted, f stays open even when nothing else refers to it:
// the collector would close it, and its lock would go with it.
func HoldStaging(f *os.File) (letGo func(), err error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	holding.Lock()
	holding.files = append(holding.files, heldStaging{f, st})
	holding.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			holding.Lock()
			defer holding.Unlock()
			holding.files = slices.DeleteFunc(holding.files, func(h heldStaging) bool { return h.f == f })
		})
	}, nil
}

// heldHere says this process holds the lock of the lock file st.
func heldHere(st os.FileInfo) bool {
	holding.Lock()
	defer holding.Unlock()
	return slices.ContainsFunc(holding.files, func(h heldStaging) bool { return os.SameFile(h.st, st) })
}

// CheckpointGuard is vfs.CheckpointGuard: while the staging folder of the
// database db is there (its lock file, LockFile), a checkpoint of db goes
// only in the process that holds the lock of the staging, the replicator,
// which checkpoints as it chooses. In another process no frame is copied
// into the database and dropped from the WAL: one the replicator has not
// staged yet, or one of a process that did not call Start, as a migration
// run while the server is stopped, which the next Start stages from the WAL.
// The one exception is permitted, the checkpoint the driver runs to start
// the WAL over once it is past the _wal_limit of the connection
// (vfs.File.PermitCheckpoint), while no process holds the lock: it then
// takes that lock shared until done, so that a process that tries to take it
// meanwhile fails, and tries again later (it follows until then). With no
// lock file, every checkpoint goes. A lock file this process cannot open
// counts as held (Held).
func CheckpointGuard(db string, permitted bool) (done func(), ok bool) {
	f, err := os.Open(LockFile(db))
	if err != nil {
		return nil, NoLock(err)
	}
	if st, err := f.Stat(); err == nil && heldHere(st) {
		f.Close()
		return nil, true
	}
	if !permitted || !lockShared(f) {
		f.Close()
		return nil, false
	}
	return func() {
		unlockShared(f)
		f.Close()
	}, true
}

// LockShared takes the lock of the open lock file f shared, without
// waiting, until unlock: ok is false when another process holds it.
func LockShared(f *os.File) (unlock func(), ok bool) {
	if !lockShared(f) {
		return nil, false
	}
	return func() { unlockShared(f) }, true
}

// RemovingFile is the note that a replica.RemoveLocal of the database file
// db did not end: while it is there, no connection of the driver opens db
// (OpenGuard).
func RemovingFile(db string) string { return db + ".removing" }

// A ticket lets the one connection opened with it (csqlite.OpenAllowed)
// open the database db while its RemovingFile is there (AllowOpen).
type ticket struct{ db string }

// allowed are the tickets that let a connection in, until their done.
var allowed struct {
	sync.Mutex
	tickets map[*ticket]bool
}

// AllowOpen gives allow, which lets the connection opened with it
// (csqlite.OpenAllowed) open the database file db while its RemovingFile
// is there, until done: RemoveLocal opens it so. Any other connection,
// of this process too, stays out.
func AllowOpen(db string) (allow any, done func()) {
	t := &ticket{db: db}
	allowed.Lock()
	if allowed.tickets == nil {
		allowed.tickets = map[*ticket]bool{}
	}
	allowed.tickets[t] = true
	allowed.Unlock()
	return t, func() {
		allowed.Lock()
		defer allowed.Unlock()
		delete(allowed.tickets, t)
	}
}

// OpenGuard is vfs.OpenGuard and vfs.LockGuard: a database whose
// RemovingFile is there does not open, so that no program makes an empty
// database at its path, whose first connection would delete the WAL a
// RemoveLocal stopped half way left there, nor writes to it as RemoveLocal
// removes it. Only the connection given a ticket of AllowOpen for db
// passes. It costs a look at one name each time a connection opens a
// database file, and at its first lock.
func OpenGuard(db string, allow any) error {
	if _, err := os.Lstat(RemovingFile(db)); err != nil {
		// Not there, or not to be seen: then the database cannot be opened
		// either.
		return nil
	}
	if t, ok := allow.(*ticket); ok && t.db == db {
		allowed.Lock()
		live := allowed.tickets[t]
		allowed.Unlock()
		if live {
			return nil
		}
	}
	return fmt.Errorf("a replica.RemoveLocal of %s did not end (%s is there): run it again before opening the database", db, RemovingFile(db))
}

// ExclusiveGuard is vfs.ExclusiveGuard: while the staging folder of the
// database db is there (its lock file, LockFile), no connection takes the
// EXCLUSIVE lock of db in WAL mode, in any process, so that the last
// connection of db that closes leaves the WAL as it is: only the
// replicator checkpoints, with its own checkpoints, and the next Start
// stages what a process that did not call Start wrote. With no lock file
// the lock goes.
func ExclusiveGuard(db string) (done func(), ok bool) {
	f, err := os.Open(LockFile(db))
	if err != nil {
		return nil, NoLock(err)
	}
	f.Close()
	return nil, false
}
