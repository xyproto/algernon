// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))) && sqlite_testhooks

package csqlite

import "sync/atomic"

// memHooks says allocLarge runs the function of setMappedHook. Only a build
// with the tag sqlite_testhooks has it: other builds have no such call.
const memHooks = true

// mappedHook is what setMappedHook set, nil when nothing is.
var mappedHook atomic.Pointer[func()]

// setMappedHook has f run in allocLarge after the new block is counted and
// before the most SQLite held is raised to it, as a thread that is
// preempted there would let others map and unmap meanwhile. nil turns it
// off.
func setMappedHook(f func()) {
	if f == nil {
		mappedHook.Store(nil)
		return
	}
	mappedHook.Store(&f)
}

func runMappedHook() {
	if p := mappedHook.Load(); p != nil {
		(*p)()
	}
}
