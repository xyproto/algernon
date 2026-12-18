// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))) && sqlite_testhooks

package vfs

import "sync/atomic"

// shmHooks says ShmLock runs the function of SetShmLockHook. Only a build
// with the tag sqlite_testhooks has it: other builds have no such call.
const shmHooks = true

// shmLockHook is what SetShmLockHook set, nil when nothing is.
var shmLockHook atomic.Pointer[func(offset, n, flags int)]

// SetShmLockHook has f run before every lock of the wal-index a File asks
// for, shared or exclusive, with the arguments of ShmLock: not before an
// unlock. It is for tests that make a process as slow as a busy machine
// between the two reads of the header of the index that start a read of
// the WAL, or that commit in between. nil turns it off.
func SetShmLockHook(f func(offset, n, flags int)) {
	if f == nil {
		shmLockHook.Store(nil)
		return
	}
	shmLockHook.Store(&f)
}

// runShmLockHook runs the function of SetShmLockHook, if any.
func runShmLockHook(offset, n, flags int) {
	if p := shmLockHook.Load(); p != nil {
		(*p)(offset, n, flags)
	}
}
