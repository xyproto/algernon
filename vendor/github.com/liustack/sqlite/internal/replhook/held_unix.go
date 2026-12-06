// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build !windows

package replhook

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// The locks of lock files are flocks, of the whole file: an flock refuses
// no read or write, so a lock file stays readable while it is held, as on
// windows, where the lock lies past the end of the file (held_windows.go).
// An flock belongs to the open file, as a LockFileEx lock to its handle:
// two opens of one file in one process exclude each other, and closing one
// lets go of its own lock only. fcntl locks would do neither.

// heldFile says a process holds the lock of the open lock file f: a shared
// lock of it is refused.
func heldFile(f *os.File) bool {
	err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true
	}
	if err == nil {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
	}
	return false
}

// LockExclusive takes the lock of the open lock file f, without waiting: ok
// is false when another holds it. The lock goes when f closes, or with the
// process.
func LockExclusive(f *os.File) (ok bool, err error) {
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// lockShared takes the lock of the open lock file f shared, without
// waiting: false when another holds it.
func lockShared(f *os.File) bool {
	return unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) == nil
}

// unlockShared lets go of lockShared.
func unlockShared(f *os.File) { unix.Flock(int(f.Fd()), unix.LOCK_UN) }
