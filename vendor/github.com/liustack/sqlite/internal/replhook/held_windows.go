// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package replhook

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockOffset is the byte of a lock file whose lock is the lock of the file:
// 1<<30, far past the end of the file, as SQLite's pending byte. Windows
// refuses a read or write of a locked byte to every other handle, so a lock
// of a byte where data could be would make the file unreadable to other
// processes, such as a backup, while the lock is held. The files are empty:
// nothing is ever there.
const lockOffset = 1 << 30

// lockByte locks the lock byte of the open lock file f, shared or
// exclusive, without waiting: ERROR_LOCK_VIOLATION when another handle
// holds it so that it cannot be taken.
func lockByte(f *os.File, exclusive bool) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ol := windows.Overlapped{Offset: lockOffset}
	return windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol)
}

// unlockByte lets go of lockByte.
func unlockByte(f *os.File) {
	ol := windows.Overlapped{Offset: lockOffset}
	windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

// heldFile says a process holds the lock of the open lock file f: a shared
// lock of it is refused.
func heldFile(f *os.File) bool {
	err := lockByte(f, false)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return true
	}
	if err == nil {
		unlockByte(f)
	}
	return false
}

// LockExclusive takes the lock of the open lock file f, without waiting: ok
// is false when another holds it. The lock goes when f closes, or with the
// process.
func LockExclusive(f *os.File) (ok bool, err error) {
	err = lockByte(f, true)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

// lockShared takes the lock of the open lock file f shared, without
// waiting: false when another holds it.
func lockShared(f *os.File) bool { return lockByte(f, false) == nil }

// unlockShared lets go of lockShared: Windows drops the lock of a closed
// handle only when it gets to it.
func unlockShared(f *os.File) { unlockByte(f) }
