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
// replica behind ("" when nothing does), the lease, and the restores and
// full copies since Start.
type Stats struct {
	Phase         string
	Replicator    int
	LatestTXID    uint64
	LatestTime    time.Time
	Lag           time.Duration
	Pending       int64
	Err           string
	LeaseHolder   string
	LeaseRenewed  time.Duration
	LeaseRefusing bool
	Restores      int64
	LastRestore   time.Time
	FullCopies    int64
	LastFullCopy  time.Time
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

// NoLock says err, of opening LockFile, means there is no lock file: no
// process replicates the database. Any other error does not tell.
func NoLock(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// The lock files of the staging this process holds (HoldStaging).
var holding struct {
	sync.Mutex
	files []os.FileInfo
}

// HoldStaging notes that this process holds the lock of the staging whose
// open lock file is f, until letGo: CheckpointGuard lets its checkpoints
// through.
func HoldStaging(f *os.File) (letGo func(), err error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	holding.Lock()
	holding.files = append(holding.files, st)
	holding.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			holding.Lock()
			defer holding.Unlock()
			if i := slices.Index(holding.files, st); i >= 0 {
				holding.files = slices.Delete(holding.files, i, i+1)
			}
		})
	}, nil
}

// heldHere says this process holds the lock of the lock file st.
func heldHere(st os.FileInfo) bool {
	holding.Lock()
	defer holding.Unlock()
	return slices.ContainsFunc(holding.files, func(h os.FileInfo) bool { return os.SameFile(h, st) })
}

// CheckpointGuard is vfs.CheckpointGuard: a checkpoint of the database db
// goes only while no other process replicates it, so that no frame that
// process has not staged is copied into the database and dropped from the
// WAL. When no other process holds the lock of the staging, it takes that
// lock shared until done: a process that tries to take it meanwhile fails,
// and tries again later (it follows until then). The process that holds the
// lock checkpoints as it chooses. A lock file this process cannot open
// counts as held (Held).
func CheckpointGuard(db string) (done func(), ok bool) {
	f, err := os.Open(LockFile(db))
	if err != nil {
		return nil, NoLock(err)
	}
	if st, err := f.Stat(); err == nil && heldHere(st) {
		f.Close()
		return nil, true
	}
	if !lockShared(f) {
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

// The names of the databases this process opens while their RemovingFile
// is there (AllowOpen), by name, with the number of opens under way.
var allowed struct {
	sync.Mutex
	names map[string]int
}

// AllowOpen lets this process open the database file db while its
// RemovingFile is there, until done: RemoveLocal opens it so.
func AllowOpen(db string) (done func()) {
	allowed.Lock()
	if allowed.names == nil {
		allowed.names = map[string]int{}
	}
	allowed.names[db]++
	allowed.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			allowed.Lock()
			defer allowed.Unlock()
			if allowed.names[db]--; allowed.names[db] == 0 {
				delete(allowed.names, db)
			}
		})
	}
}

// OpenGuard is vfs.OpenGuard: a database whose RemovingFile is there does
// not open, so that no program makes an empty database at its path, whose
// first connection would delete the WAL a RemoveLocal stopped half way left
// there, nor writes to it as RemoveLocal removes it. It costs a look at one
// name each time a connection opens a database file.
func OpenGuard(db string) error {
	if _, err := os.Lstat(RemovingFile(db)); err != nil {
		// Not there, or not to be seen: then the database cannot be opened
		// either.
		return nil
	}
	allowed.Lock()
	n := allowed.names[db]
	allowed.Unlock()
	if n > 0 {
		return nil
	}
	return fmt.Errorf("a replica.RemoveLocal of %s did not end (%s is there): run it again before opening the database", db, RemovingFile(db))
}

// ExclusiveGuard is vfs.ExclusiveGuard: while a process holds the lock of
// the staging of the database db, this one too, no connection takes the
// EXCLUSIVE lock of db in WAL mode, so that the last connection of db that
// closes, in any process, leaves the WAL as it is: only the replicator
// checkpoints, with its own checkpoints. Otherwise the lock of the staging
// is held shared until the EXCLUSIVE lock goes, so that no process starts
// to replicate db while it checkpoints. A lock file this process cannot
// open counts as held (Held).
func ExclusiveGuard(db string) (done func(), ok bool) {
	f, err := os.Open(LockFile(db))
	if err != nil {
		return nil, NoLock(err)
	}
	if !lockShared(f) {
		f.Close()
		return nil, false
	}
	return func() {
		unlockShared(f)
		f.Close()
	}, true
}
