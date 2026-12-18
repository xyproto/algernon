// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

import (
	"sync/atomic"
	"time"
)

// Op is a file operation a test can make fail (SetFault) or watch
// (SetIOWatch).
type Op int

const (
	OpWrite Op = iota
	OpSync
	OpTruncate
	// OpRead is told to SetIOWatch only: SetFault is not asked of reads.
	OpRead
	// OpClose, OpDelete and OpShmUnmap are told to SetIOWatch only: the
	// close of a File, the delete of a file, and the detach of a File from
	// its wal-index, which the last one of the process unmaps, closes and
	// may delete.
	OpClose
	OpDelete
	OpShmUnmap
)

// fault is the function SetFault set, nil when none is.
var fault atomic.Pointer[func(path string, op Op) int]

// SetFault has every write, sync and truncate of a file ask f first, with
// the name the file was opened by: a result other than OK is what the
// operation gives, and it is not done. It is for tests that check what
// SQLite and the driver do when the disk fails. nil turns it off.
func SetFault(f func(path string, op Op) int) {
	if f == nil {
		fault.Store(nil)
		return
	}
	fault.Store(&f)
}

// faultOf is the result SetFault's function gives for op on f, OK when none
// is set.
func (f *File) faultOf(op Op) int {
	return faultOn(f.path, op)
}

// faultOn is the result SetFault's function gives for op on the file opened
// by the name path, OK when none is set.
func faultOn(path string, op Op) int {
	if p := fault.Load(); p != nil {
		return (*p)(path, op)
	}
	return OK
}

// ioWatch is what SetIOWatch set, nil when nothing is.
var ioWatch atomic.Pointer[watchers]

type watchers struct {
	ended func(path string, op Op, start time.Time, took time.Duration)
	began func(path string, op Op, start time.Time)
}

// SetIOWatch has every read, write, sync and truncate of a file, and each
// close, delete and detach from a wal-index, told to ended once it returns:
// the name the file was opened with, the operation, when it began and how
// long it took, the function SetFault set included, and for a write or
// truncate of a WAL the wait for a sync of it. began, when not nil, is told
// of each as it begins, with the start ended gets: a call the disk holds is
// known before it returns. It is for tests that must tell a commit the disk
// held from one the code held. A nil ended turns both off.
func SetIOWatch(ended func(path string, op Op, start time.Time, took time.Duration), began func(path string, op Op, start time.Time)) {
	if ended == nil {
		ioWatch.Store(nil)
		return
	}
	ioWatch.Store(&watchers{ended, began})
}

// beginIO tells SetIOWatch's began of op on path, and gives the start
// watchIO takes. Called as the argument of the deferred watchIO.
func beginIO(path string, op Op) time.Time {
	start := time.Now()
	if p := ioWatch.Load(); p != nil && p.began != nil {
		p.began(path, op, start)
	}
	return start
}

// watchIO tells SetIOWatch's ended of op on path, begun at start.
// Called with defer as the operation begins.
func watchIO(path string, op Op, start time.Time) {
	if p := ioWatch.Load(); p != nil {
		p.ended(path, op, start, time.Since(start))
	}
}
