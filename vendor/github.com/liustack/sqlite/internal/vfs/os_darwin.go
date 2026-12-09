// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build darwin && (amd64 || arm64)

package vfs

import "golang.org/x/sys/unix"

// Locks on open file descriptions. Darwin has them since macOS 10.15 but does
// not put them in its public headers. The values are from sys/fcntl.h in
// apple-oss-distributions/xnu.
const (
	fOFDSetlk = 90
	fOFDGetlk = 92
)

// fullFsync is os_unix's full_fsync on Darwin: F_FULLFSYNC for
// SQLITE_SYNC_FULL, and fsync when that is not asked for or fails (a file
// system that does not support it).
func fullFsync(fd int, full bool) error {
	if full {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0); err == nil {
			return nil
		}
	}
	return retry(func() error { return unix.Fsync(fd) })
}

// allocate makes the file at least size bytes long. Darwin has no
// posix_fallocate, so os_unix writes a byte into each block instead. The
// file is made long enough first, so that none of those writes goes into an
// empty file (see growFirst).
func allocate(fd int, from, size int64, blksize int64) error {
	if _, err := growFirst(fd, size); err != nil {
		return err
	}
	return allocateByWrites(fd, from, size, blksize)
}

// growFirst makes the file end bytes long when it is shorter, before a
// write that ends there, and says whether it did. On APFS a pwrite into an
// empty file that fails, as when the process is killed while the kernel
// pages in the memory it copies from, leaves the file longer all the same,
// and the new bytes can be those of a removed file: with half of the buffer
// unreadable, from none to all of the writes shorter than 4096 bytes, varying
// with the state of the free blocks (no whole 4096-byte write showed it). In a
// new rollback journal they were once the header of an earlier journal of
// the same database, and the next open took it for a hot journal and cut the
// database to that journal's size. A file made longer by ftruncate reads
// as zeros, and a write inside the file that fails leaves what was there.
//
// Only a write into an empty file showed old bytes: of 1000 failed writes
// that each added to a file holding data, or went past its end, none did,
// and there SQLite takes nothing past what it wrote and synced (the record
// count of a journal, the checksums of a WAL). So WriteAt calls this only
// at offset 0, where SQLite makes its files, and not on every write that
// adds to a file: an ftruncate on APFS costs more than the write.
//
// The size is read at each call, not kept, because another connection or
// process can make the file shorter (a WAL or a journal cut back to
// nothing). ftruncate cannot cut off another write's bytes: SQLite's locks
// let one connection at a time write a database, its journal or its WAL.
func growFirst(fd int, end int64) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Size >= end {
		return false, nil
	}
	return true, retry(func() error { return unix.Ftruncate(fd, end) })
}

// openTempFile is O_TMPFILE on Linux. Darwin does not have it.
func openTempFile(dir string) (int, error) {
	return -1, unix.EOPNOTSUPP
}

// corruptFS reports the read errors os_unix turns into SQLITE_IOERR_CORRUPTFS.
func corruptFS(err error) bool {
	switch err {
	case unix.ERANGE, unix.EIO, unix.ENXIO, unix.EDEVERR:
		return true
	}
	return false
}
