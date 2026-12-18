// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))) && !sqlite_testhooks

package vfs

// shmHooks is false: ShmLock runs no hook (shmhook.go).
const shmHooks = false

func runShmLockHook(offset, n, flags int) {}
