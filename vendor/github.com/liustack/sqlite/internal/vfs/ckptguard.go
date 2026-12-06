// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

import "fmt"

// walCkptLock is WAL_CKPT_LOCK, the slot of the wal-index every checkpoint
// takes exclusive first, alone. The recovery of the wal-index takes it with
// the slot after it. walWriteLock is WAL_WRITE_LOCK, which a writer holds
// for its transaction, and a checkpoint other than PASSIVE after the first.
const (
	walWriteLock = 0
	walCkptLock  = 1
)

// SetOnWriteLock makes fn run each time this File takes WAL_WRITE_LOCK of
// the wal-index, once it holds it, until SetOnWriteLock(nil): no connection
// of any process commits to the WAL until it lets the lock go. When fn
// returns an error or panics, the lock goes at once and the call that took
// it fails with SQLITE_IOERR_SHMLOCK, so that SQLite never holds a lock it
// was told it did not get. Only the goroutine that runs the C of the File's
// connection may call it.
func (f *File) SetOnWriteLock(fn func() error) { f.onWriteLock = fn }

// writeLocked runs onWriteLock, with a panic as its error.
func (f *File) writeLocked() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("vfs: the function run as the write lock of the WAL was taken panicked: %v", p)
		}
	}()
	return f.onWriteLock()
}

// CheckpointGuard, when set, is asked before a connection takes the
// checkpoint lock of the WAL of the database name alone, as every
// checkpoint does before it copies a frame: with ok false the lock is
// refused, and the checkpoint fails with SQLITE_BUSY having copied
// nothing. done, when not nil, runs once the connection lets the lock go.
// It is the one place every checkpoint of the process passes: automatic,
// PRAGMA wal_checkpoint, the C API, through an attached database. Package
// sqlite sets it before any file opens.
var CheckpointGuard func(name string) (done func(), ok bool)

// ShmLock locks or unlocks n slots of the wal-index from offset, as the
// xShmLock of os_unix and os_win (shmLock), asks CheckpointGuard first for
// the checkpoint lock, and runs onWriteLock once it took the write lock.
func (f *File) ShmLock(offset, n, flags int) int {
	if f.shm == nil || offset > walCkptLock || n != 1 {
		return f.shmLock(offset, n, flags)
	}
	if offset == walWriteLock {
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
	done, ok := CheckpointGuard(f.path)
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

// Lock raises the lock to level, as the xLock of os_unix and os_win, and
// asks ExclusiveGuard first for EXCLUSIVE in WAL mode.
func (f *File) Lock(level int) int {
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
