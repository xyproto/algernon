// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))) && !sqlite_testhooks

package csqlite

// memHooks is false: allocLarge runs no hook (memhook.go).
const memHooks = false

func runMappedHook() {}
