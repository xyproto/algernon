// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package vfs

// OpenOptions are what the VFS reads from the URI of a database, as
// os_unix and os_win do.
type OpenOptions struct {
	// ModeOf is modeof=: a main database opened through a URI is made with
	// the mode of this file (unix only).
	ModeOf string
	// ReadOnlyShm is readonly_shm=1: the -shm is opened for reading only,
	// and can be used only while another process has it set up.
	ReadOnlyShm bool
	// Allow is what the connection that opens the file was given to pass
	// OpenGuard and LockGuard with (no URI option: the host keeps it per
	// connection), nil for none.
	Allow any
}

// Open opens name with SQLITE_OPEN_* flags and no URI options.
func Open(name string, flags int) (f *File, outFlags int, rc int) {
	return OpenWith(name, flags, OpenOptions{})
}

// OpenGuard, when set, is asked before a main database file opens, by its
// name as SQLite gives it and what its connection was given to pass with
// (OpenOptions.Allow): an error refuses the open, which fails with
// SQLITE_CANTOPEN having touched no file. Package sqlite sets it before any
// file opens.
var OpenGuard func(name string, allow any) error

// CheckOpen is what OpenGuard says of opening name with SQLITE_OPEN_*
// flags for a connection given allow: nil for a file that is not a main
// database, or a temporary one.
func CheckOpen(name string, flags int, allow any) error {
	if OpenGuard == nil || name == "" || flags&openTypeMask != OpenMainDB {
		return nil
	}
	return OpenGuard(name, allow)
}
