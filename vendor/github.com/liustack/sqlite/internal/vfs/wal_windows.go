// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build windows && (amd64 || arm64)

package vfs

// WALStopped says a failed sync stopped the WAL of the database name. A
// failed sync stops no WAL on windows: see wal_unix.go.
func WALStopped(name string) bool { return false }

// A WALCut is a cut of a stopped WAL. Windows cuts none: see wal_unix.go.
type WALCut struct {
	Salt     [8]byte
	Frames   uint32
	Header   bool
	Before   uint32
	Index    bool
	MaxFrame uint32
	Partial  bool
	Failed   bool
	Seq      uint64
}

// TakeWALCuts gives the cuts of the WAL of the database name: none on
// windows.
func TakeWALCuts(name string) []WALCut { return nil }

// WALCutSeq is the number of the last cut of any WAL: 0 on windows.
func WALCutSeq() uint64 { return 0 }

// WALCutSeqOf is the number of the last cut of the WAL of the database
// name: 0 on windows.
func WALCutSeqOf(name string) uint64 { return 0 }
