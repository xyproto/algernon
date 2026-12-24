// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package extapi gives the packages of ext/ what the driver does not offer
// its users. Package sqlite fills it in as it is initialized.
package extapi

import "database/sql/driver"

// BorrowedFunction is sqlite.WithFunction for a function that reads its
// BLOB arguments in place, without a copy: they are SQLite's memory and
// hold only until the function returns, so it must not keep them: after it,
// the memory may hold another connection's data, or be unmapped, and a read
// of it then kills the process. It returns a sqlite.Option. flags are
// sqlite.FuncFlag values.
var BorrowedFunction func(name string, nArg int, fn func(args []driver.Value) (driver.Value, error), flags ...int) any

// StoredTime makes dc, a connection of the driver as sql.Conn.Raw gives
// it, give a DATE, DATETIME or TIMESTAMP column as SQLite stores it (an
// int64, a float64 or a string) and not as a time.Time, for package shell,
// which shows what the file holds. It holds until the connection is
// closed: a program that sets it closes the connection after, and does not
// give it back to the pool. It fails for anything else.
var StoredTime func(dc any) error

// NoAttach makes SQLite refuse to attach a database to dc, a connection of
// the driver as sql.Conn.Raw gives it, for package shell: ATTACH, and
// VACUUM and VACUUM INTO, which attach one inside SQLite. What is attached
// stays. SQL cannot undo it. It holds until the connection is closed: a
// program that sets it closes the connection after, and does not give it
// back to the pool. It fails for anything else.
var NoAttach func(dc any) error

// ReadOnly says ds, a statement of the driver as its connection's
// PrepareContext gives it, writes nothing to the database, as
// sqlite3_stmt_readonly says. Package shell reads every row of a statement
// that may write before it shows one, so that an interrupt it takes is one
// whose outcome it knows. It is false for anything else.
var ReadOnly func(ds any) bool

// InTx says a transaction is open on dc, a connection of the driver as
// sql.Conn.Raw gives it. Package shell says so when a statement ended one
// or a session ends with one open. It fails for anything else.
var InTx func(dc any) (bool, error)

// Begin is the statement that dc, a connection of the driver as
// sql.Conn.Raw gives it, would begin a transaction of BeginTx with now:
// BEGIN IMMEDIATE when the driver chose it, BEGIN on a connection that
// cannot write, or what the DSN set with _txlock. Package shell runs it in
// place of a plain BEGIN. It fails for anything else.
var Begin func(dc any) (string, error)
