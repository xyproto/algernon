// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

import (
	"fmt"
	"runtime"
)

// walCkptLock is WAL_CKPT_LOCK, the slot of the wal-index every checkpoint
// takes exclusive first, alone. The recovery of the wal-index takes it with
// the slot after it. walWriteLock is WAL_WRITE_LOCK, which a writer holds
// for its transaction, and a checkpoint other than PASSIVE after the first.
// walReadLock0 is WAL_READ_LOCK(0), which a reader holds shared when it reads
// the database file alone, none of the WAL, and walReaders the number of
// read slots, WAL_NREADER.
const (
	walWriteLock = 0
	walCkptLock  = 1
	walReadLock0 = 3
	walReaders   = 5
)

// SetOnWriteLock makes fn run each time this File takes WAL_WRITE_LOCK of
// the wal-index, once it holds it, until SetOnWriteLock(nil): no connection
// of any process commits to the WAL until it lets the lock go. When fn
// returns an error or panics, the lock goes at once and the call that took
// it fails with SQLITE_IOERR_SHMLOCK, so that SQLite never holds a lock it
// was told it did not get. Only the goroutine that runs the C of the File's
// connection may call it.
func (f *File) SetOnWriteLock(fn func() error) { f.onWriteLock = fn }

// SetOnRestart makes fn run each time this File asks for WAL_READ_LOCK(1) to
// WAL_READ_LOCK(4) exclusive, before it does, until SetOnRestart(nil).
// SQLite asks for them only to start the WAL over: a checkpoint RESTART or
// TRUNCATE once it copied every frame into the database (walCheckpoint), and
// a writer that finds every frame copied (walRestartLog). When fn returns an
// error or panics, the lock is refused with SQLITE_IOERR_SHMLOCK. Only the
// goroutine that runs the C of the File's connection may call it.
func (f *File) SetOnRestart(fn func() error) { f.onRestart = fn }

// restarting runs onRestart, with a panic as its error.
func (f *File) restarting() (err error) {
	returned := false
	defer func() {
		if !returned {
			err = fmt.Errorf("vfs: the function run before the WAL starts over panicked: %v", panicked(recover()))
		}
	}()
	err = f.onRestart()
	returned = true
	return err
}

// ReadsDatabaseAlone says whether the File holds WAL_READ_LOCK(0) shared: a
// read transaction that reads the database file alone, none of the WAL,
// begun when every frame of the WAL was copied into the database. While it
// lasts, no checkpoint copies a frame (it takes WAL_READ_LOCK(0) exclusive
// first), and the WAL starts over only while it holds no frame not copied.
// Only the goroutine that runs the C of the File's connection may call it.
func (f *File) ReadsDatabaseAlone() bool {
	return f.shm != nil && f.shm.shared&(1<<walReadLock0) != 0
}

// writeLocked runs onWriteLock, with a panic as its error.
func (f *File) writeLocked() (err error) {
	returned := false
	defer func() {
		if !returned {
			err = fmt.Errorf("vfs: the function run as the write lock of the WAL was taken panicked: %v", panicked(recover()))
		}
	}()
	err = f.onWriteLock()
	returned = true
	return err
}

// panicked gives what a function that did not return panicked with, as
// recover gave it: for a panic(nil) that recover gives as nil
// (GODEBUG=panicnil=1), the *runtime.PanicNilError it is by default. The
// functions run here tell a panic by a flag set once the function returned,
// never by what recover gives.
func panicked(p any) any {
	if p == nil {
		return new(runtime.PanicNilError)
	}
	return p
}

// CheckpointGuard, when set, is asked before a connection takes the
// checkpoint lock of the WAL of the database name alone, as every
// checkpoint does before it copies a frame: with ok false the lock is
// refused, and the checkpoint fails with SQLITE_BUSY having copied
// nothing. done, when not nil, runs once the connection lets the lock go.
// permitted says the File of the connection holds a permit
// (PermitCheckpoint), which no other File of the database shares. It is the
// one place every checkpoint of the process passes: automatic, PRAGMA
// wal_checkpoint, the C API, through an attached database. Package sqlite
// sets it before any file opens.
var CheckpointGuard func(name string, permitted bool) (done func(), ok bool)

// PermitCheckpoint gives the File a permit, or takes it back: until then
// CheckpointGuard is asked with permitted true for its checkpoints. It is
// kept in memory only, on this File: no other connection of the database,
// in this process or another, has it. Only the goroutine that runs the C of
// the File's connection may call it.
func (f *File) PermitCheckpoint(on bool) { f.permit = on }

// ShmLock locks or unlocks n slots of the wal-index from offset, as the
// xShmLock of os_unix and os_win (shmLock), asks CheckpointGuard first for
// the checkpoint lock, runs onWriteLock once it took the write lock, and
// onRestart before it asks to start the WAL over. SQLite that asks for the
// write lock the File reserved for it gets it at once (ReserveWriteLock).
// A build with the tag sqlite_testhooks runs the function of
// SetShmLockHook before each lock.
func (f *File) ShmLock(offset, n, flags int) int {
	if shmHooks && flags&ShmLock != 0 {
		runShmLockHook(offset, n, flags)
	}
	if offset == walReadLock0+1 && n == walReaders-1 && flags == ShmLock|ShmExclusive && f.onRestart != nil {
		if err := f.restarting(); err != nil {
			return IOErrShmLock
		}
	}
	if f.shm == nil || offset > walCkptLock || n != 1 {
		return f.shmLock(offset, n, flags)
	}
	if offset == walWriteLock {
		if f.shm.reserved && flags&ShmExclusive != 0 {
			f.shm.reserved = false
			if flags&ShmLock != 0 {
				// SQLite takes the lock the File reserved for it.
				return OK
			}
		}
		rc := f.shmLock(offset, n, flags)
		if rc == OK && flags == ShmLock|ShmExclusive && f.onWriteLock != nil {
			if err := f.writeLocked(); err != nil {
				f.shmLock(offset, n, ShmUnlock|ShmExclusive)
				return IOErrShmLock
			}
		}
		return rc
	}
	if flags&ShmUnlock != 0 {
		rc := f.shmLock(offset, n, flags)
		f.ckptLetGo()
		return rc
	}
	if flags&ShmExclusive == 0 || CheckpointGuard == nil {
		return f.shmLock(offset, n, flags)
	}
	done, ok := CheckpointGuard(f.path, f.permit)
	if !ok {
		return Busy
	}
	rc := f.shmLock(offset, n, flags)
	if rc != OK {
		if done != nil {
			done()
		}
		return rc
	}
	f.ckptDone = done
	return rc
}

// ReserveWriteLock takes WAL_WRITE_LOCK of the wal-index for the File before
// SQLite asks for it, and reports whether it did. SQLite starts a read of
// the WAL by reading the header of the index, taking a read slot, and
// reading the header again: when another process committed in between, it
// tries again, and after a few tries it sleeps longer each time, up to a
// third of a second. Beside a process that commits more often than a try
// takes, it can lose every try. While the File holds the lock no process
// commits, and the next try starts the read. When SQLite asks for the lock
// next, it gets it with no wait, and from then on holds it as any lock it
// took. The File refuses when it holds the lock already, reserved or taken
// by SQLite, or has no wal-index. It lets go of a lock SQLite did not take
// with DropReservedWriteLock, or as it detaches from the index. SQLite
// built with SQLITE_ENABLE_SETLK_TIMEOUT takes the lock before the read in
// the same way, blocking for it, when a writer begins with no transaction
// open. Only the goroutine that runs the C of the File's connection may
// call it.
func (f *File) ReserveWriteLock() bool {
	if !f.CanReserveWriteLock() || f.ShmLock(walWriteLock, 1, ShmLock|ShmExclusive) != OK {
		return false
	}
	f.shm.reserved = true
	return true
}

// CanReserveWriteLock says ReserveWriteLock could take the lock, when no
// other connection holds it: the File has a wal-index, and holds the lock
// neither reserved nor taken by SQLite. Only the goroutine that runs the C
// of the File's connection may call it.
func (f *File) CanReserveWriteLock() bool {
	s := f.shm
	return s != nil && !s.reserved && s.excl&(1<<walWriteLock) == 0
}

// IsDatabase says whether the File is a database: the main one of a
// connection or one it attached, and not a journal, a WAL or a temporary
// file.
func (f *File) IsDatabase() bool { return !f.noLock }

// DropReservedWriteLock lets go of the lock ReserveWriteLock took, when
// SQLite did not take it. Only the goroutine that runs the C of the File's
// connection may call it.
func (f *File) DropReservedWriteLock() {
	if s := f.shm; s != nil && s.reserved {
		f.ShmLock(walWriteLock, 1, ShmUnlock|ShmExclusive)
	}
}

// ckptLetGo runs what CheckpointGuard gave for the checkpoint lock the
// File held.
func (f *File) ckptLetGo() {
	if done := f.ckptDone; done != nil {
		f.ckptDone = nil
		done()
	}
}

// ExclusiveGuard, when set, is asked before a connection takes the
// EXCLUSIVE lock of the database name while it has the WAL's shared memory
// open. SQLite does so as the last connection of the database closes, to
// checkpoint the WAL and delete it with no lock of the shared memory taken
// (CheckpointGuard is not asked then), and as a connection leaves WAL mode.
// With ok false the lock is refused with SQLITE_BUSY: a closing connection
// then leaves the WAL as it is. done, when not nil, runs once the File no
// longer holds the lock. Package sqlite sets it before any file opens.
var ExclusiveGuard func(name string) (done func(), ok bool)

// LockGuard, when set, is asked once a main database File took its first
// lock, by its name as SQLite gives it and what its connection was given
// to pass with (OpenOptions.Allow): an error refuses the lock, which
// is let go and fails with SQLITE_CANTOPEN (Refused says why). The open of
// the File was asked of OpenGuard, but a while may pass between the open
// and the first lock, as when the lock waits: whatever came in between is
// told here, where the lock holds it off from then on. Package sqlite sets
// it before any file opens.
var LockGuard func(name string, allow any) error

// Lock raises the lock to level, as the xLock of os_unix and os_win, and
// asks ExclusiveGuard first for EXCLUSIVE in WAL mode. The first lock of a
// main database is let go and refused when the path no longer names the
// file opened (HasMoved), or LockGuard refuses it: a connection that opened
// a file then renamed or deleted would read and write a database no one
// else sees, beside the WAL at the path, which may be of another database.
func (f *File) Lock(level int) int {
	rc := f.lockGuarded(level)
	if rc != OK || f.guarded || f.noLock || f.lock == LockNone {
		return rc
	}
	err := error(nil)
	if f.HasMoved() {
		err = fmt.Errorf("%s is no longer the file this connection opened: it was moved or deleted since", f.path)
	} else if LockGuard != nil {
		err = LockGuard(f.path, f.allow)
	}
	if err != nil {
		f.Unlock(LockNone)
		f.refused = err
		return CantOpen
	}
	f.guarded = true
	return OK
}

// Refused is why the last lock of the File was refused (Lock), nil when
// none was, and forgets it.
func (f *File) Refused() error {
	err := f.refused
	f.refused = nil
	return err
}

// lockGuarded raises the lock to level, asking ExclusiveGuard first for
// EXCLUSIVE in WAL mode.
//
// SQLite asks for EXCLUSIVE in WAL mode as it closes the database, or before
// the first write with locking_mode=EXCLUSIVE set once the WAL was open: it
// then writes the WAL without WAL_WRITE_LOCK. So a write lock the File
// reserved for it (ReserveWriteLock) goes first. Held while the EXCLUSIVE
// lock waits for the read of another connection, it would keep the writes
// of that connection out, each waiting on the other until a busy timeout.
func (f *File) lockGuarded(level int) int {
	if level == LockExclusive && f.shm != nil && f.shm.reserved {
		f.DropReservedWriteLock()
	}
	if level != LockExclusive || f.lock >= level || f.noLock || f.shm == nil || ExclusiveGuard == nil {
		return f.lockTo(level)
	}
	done, ok := ExclusiveGuard(f.path)
	if !ok {
		return Busy
	}
	rc := f.lockTo(level)
	if rc != OK || f.lock < LockExclusive {
		if done != nil {
			done()
		}
		return rc
	}
	f.exclDone = done
	return rc
}

// Unlock lowers the lock to level, as the xUnlock of os_unix and os_win,
// and runs what ExclusiveGuard gave for the EXCLUSIVE lock.
func (f *File) Unlock(level int) int {
	rc := f.unlockTo(level)
	if f.lock < LockExclusive {
		if done := f.exclDone; done != nil {
			f.exclDone = nil
			done()
		}
	}
	return rc
}
