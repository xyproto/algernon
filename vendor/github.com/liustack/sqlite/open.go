// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// poolSize is the most connections a pool set up by OptimizePool has, and the
// most it keeps idle. Each connection that reads keeps a page cache of up
// to 2 MiB, so a pool holds about 350 MB at most. Writes that come at the
// same time commit together only when each has a connection, so the limit
// is also the most writes of one commit, and reads run on as many cores as
// there are connections. A program that needs more sets it on its
// *sql.DB.
const poolSize = 128

// poolIdleTime is how long a connection of a file stays idle before the
// pool closes it, and gives its page cache back. A variable for the tests.
var poolIdleTime = 5 * time.Minute

// Open opens the database dsn names, as sql.Open("sqlite", dsn) does, sets
// up its pool as OptimizePool does, and connects once: a name that cannot be
// opened fails here and not at the first query.
//
//	db, err := sqlite.Open("app.db")
//
// opts are the options NewConnector takes.
func Open(dsn string, opts ...Option) (*sql.DB, error) {
	c, err := NewConnector(dsn, opts...)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	if err := OptimizePool(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// OptimizePool sets up the pool of db, a database of this driver that something
// else opened, as Open does:
//
//   - At most 128 connections, all of them kept when idle. database/sql
//     keeps 2 and has no limit: with more goroutines than that it closes
//     and opens connections all the time, and a burst of requests opens a
//     connection each, with a page cache each.
//   - A connection idle for 5 minutes is closed, so the memory of a burst
//     comes back.
//   - A database that lives in one connection (":memory:", a temporary
//     database) gets a pool of one connection that is never closed, so
//     that every call sees the same database. A call made while another
//     holds the connection (rows not yet closed, a transaction) waits for
//     it: use the rows or the transaction for it.
//   - No connection is closed for its age (SetConnMaxLifetime).
//
// It connects once to see which database db is, and waits for a connection
// when the program holds all of them. What the program sets on db
// afterwards holds. A db whose connections are wrapped by another package
// (one that traces calls, say) gives an error: OptimizePool cannot see the
// database behind them.
func OptimizePool(db *sql.DB) error {
	c, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	// The connection is held until the pool is set: given back before, it
	// would be closed by what the pool was told earlier, and a database in
	// memory would be gone with it.
	defer c.Close()
	var file, shared bool
	err = c.Raw(func(dc any) error {
		cn, ok := dc.(*conn)
		if !ok {
			return fmt.Errorf("sqlite: OptimizePool: not a connection of this driver, set the pool yourself: SetMaxOpenConns(%d), SetMaxIdleConns(%[1]d), SetConnMaxIdleTime(%v), and one connection that is never closed for a database in memory", poolSize, poolIdleTime)
		}
		file, shared = cn.wl != nil, cn.sharedMemory
		return nil
	})
	if err != nil {
		return err
	}
	size, idle := poolSize, poolIdleTime
	if !file {
		// A database in memory is gone with its last connection.
		idle = 0
		if !shared {
			size = 1
		}
	}
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	db.SetConnMaxIdleTime(idle)
	db.SetConnMaxLifetime(0)
	return nil
}

// sharedMemory says the connector opens a memory database that its
// connections share: one of SQLite's memdb VFS whose name is a slash and
// more (memdbOpen in sqlite3.c), and which mode=memory does not keep in the
// connection. Every other database without a file lives in one connection.
// It reads the name as SQLite does (sqlite3ParseUri): the last vfs and the
// last mode count, and %HH is read in the name, the keys and the values.
func (c *Connector) sharedMemory() bool {
	uri, ok := strings.CutPrefix(c.name, "file:")
	if !ok {
		return false
	}
	uri, _, _ = strings.Cut(uri, "#")
	name, query, _ := strings.Cut(uri, "?")
	if strings.HasPrefix(name, "//") {
		// An authority, which SQLite takes empty or as localhost.
		_, rest, found := strings.Cut(name[2:], "/")
		name = ""
		if found {
			name = "/" + rest
		}
	}
	name = uriUnescape(name)
	var vfs, mode string
	for _, p := range strings.Split(query, "&") {
		k, v, _ := strings.Cut(p, "=")
		switch uriUnescape(k) {
		case "vfs":
			vfs = uriUnescape(v)
		case "mode":
			mode = uriUnescape(v)
		}
	}
	return vfs == "memdb" && mode != "memory" && len(name) > 1 && (name[0] == '/' || name[0] == '\\')
}

// uriUnescape reads the %HH of a part of a file: URI as SQLite does: a %
// that two hex digits do not follow stays, and %00 ends the part.
func uriUnescape(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	hex := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			return c | 0x20 - 'a' + 10, true
		}
		return 0, false
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hex(s[i+1])
			lo, ok2 := hex(s[i+2])
			if ok1 && ok2 {
				if hi == 0 && lo == 0 {
					break
				}
				b = append(b, hi<<4|lo)
				i += 2
				continue
			}
		}
		b = append(b, s[i])
	}
	return string(b)
}
