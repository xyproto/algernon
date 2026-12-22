// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"runtime"
	"sync"
)

// WithInit makes fn run once on each new connection of the connector, as
// the connection opens: after the driver set it up (the PRAGMAs of the DSN,
// WAL mode) and before the rules of WithAuthorizer, WithLimit and
// WithDefensive hold. What fn runs is not asked about, and meets no limit:
// an ATTACH of another file that the rules then deny, a temporary table.
//
//	sqlite.WithInit(func(ctx context.Context, c sqlite.InitConn) error {
//		_, err := c.ExecContext(ctx, "ATTACH ? AS aux", "aux.db")
//		return err
//	})
//
// An error of fn, a panic of it, or a transaction it leaves open fails the
// open of the connection with an error, and the connection is closed. fn
// is not a transaction: what it wrote and committed before the error stays
// in the database, and only a transaction it left open is rolled back. A
// write of fn waits its turn for the write lock of the file as any write
// does. A connector has one init: a second one fails the connector.
// Register does not take it.
//
// A connection whose init changed it, with an ATTACH or a PRAGMA that sets
// something, no longer merges its writes with those of other connections,
// as for any connection that changed itself (docs/how-it-works/group-commit.md).
func WithInit(fn func(ctx context.Context, c InitConn) error) Option {
	return Option{func(o *options) error {
		switch {
		case fn == nil:
			return errors.New("sqlite: the init is nil")
		case o.init != nil:
			return errors.New("sqlite: a connector has one init, and was given two")
		}
		o.init = fn
		return nil
	}}
}

// InitConn is the connection a new connection's init gets (WithInit). It
// runs statements and keeps none of them. It works only until the init
// returns: after that, and from a goroutine the init started that is still
// running then, its calls fail.
type InitConn struct{ h *initHandle }

// initHandle is the connection of an init, nil once the init returned. mu
// is held through each call, and by the end of the init, so that no call
// runs past it.
type initHandle struct {
	mu sync.Mutex
	c  *conn
}

// errInitDone is the error of an InitConn used once its init returned.
var errInitDone = errors.New("sqlite: the connection of WithInit is used after its init returned")

// ExecContext runs every statement of query in turn, as sql.DB.ExecContext
// does, with args as the arguments of their parameters (sql.Named for a
// named one).
func (ic InitConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	h := ic.h
	if h == nil {
		return nil, errInitDone
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.c == nil {
		return nil, errInitDone
	}
	named := make([]driver.NamedValue, len(args))
	for i, a := range args {
		nv := driver.NamedValue{Ordinal: i + 1, Value: a}
		if n, ok := a.(sql.NamedArg); ok {
			nv.Name, nv.Value = n.Name, n.Value
		}
		v, err := convert(nv.Value)
		if err != nil {
			return nil, fmt.Errorf("sqlite: argument %d: %w", i+1, err)
		}
		nv.Value = v
		named[i] = nv
	}
	return h.c.ExecContext(ctx, query, named)
}

// end ends the handle: a call that runs finishes first.
func (h *initHandle) end() {
	h.mu.Lock()
	h.c = nil
	h.mu.Unlock()
}

// activate runs the init of the connector on conn, which setUp set up, and
// then gives conn the rules of the connector. conn is private meanwhile
// (Connect): no batch of other callers runs on it, and its writes run on
// it. An error leaves conn to the caller to close, also with a transaction
// open.
func (c *Connector) activate(ctx context.Context, conn *conn) error {
	o := &c.opts
	if o.init != nil {
		h := &initHandle{c: conn}
		err := func() (err error) {
			defer h.end() // also when fn panics
			// A panic is the error of the open, as one of a Go function is
			// the error of its statement. Let through, it would pass
			// database/sql, which counts the connection as open before
			// Connect and gives that back only on an error: the pool would
			// lose a place for good. Connect then ends conn.
			// fn returned only once returned is set: recover gives nil for
			// a panic(nil) with GODEBUG=panicnil=1.
			returned := false
			defer func() {
				if !returned {
					e := recover()
					if e == nil {
						e = new(runtime.PanicNilError)
					}
					err = fmt.Errorf("panic: %v", e)
				}
			}()
			err = o.init(ctx, InitConn{h})
			returned = true
			return err
		}()
		if err != nil {
			return fmt.Errorf("sqlite: init: %w", err)
		}
		if !conn.c.AutoCommit() {
			return errors.New("sqlite: init: it left a transaction open")
		}
		if err := conn.syncAttached(); err != nil {
			return err
		}
		conn.changed()
	}
	if !o.ruled() {
		return nil
	}
	// Kept statements were prepared before the rules: they go, and those
	// SQLite keeps itself (FTS5, R*Tree) are expired by setRules.
	conn.dropQueries()
	conn.dropWrites()
	conn.dropCached()
	return o.setRules(conn)
}
