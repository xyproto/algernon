// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"weak"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

func init() {
	queuehook.Of = signalOfConn
	queuehook.Register = registerQueue
}

// registerQueue is queuehook.Register.
func registerQueue(driverConn any, table, name string) (*queuehook.Queue, error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return nil, errors.New("sqlite: not a connection of github.com/liustack/sqlite")
	}
	if c.wl == nil {
		return nil, errors.New("sqlite: the database has no file")
	}
	writeLocks.Lock()
	s := signalOfFile(c.wl.file)
	writeLocks.Unlock()
	if s.AddTable(table) {
		// Statements sorted before are sorted again, now that an insert
		// into table wakes the queues.
		csqlite.WakeTablesChanged()
	}
	return c.queues.Of(table, name, c.wl.path), nil
}

// queueTables are the tables of the queues of the file of a write lock, as
// the signal of the file lists them (csqlite.WakeTables).
type queueTables struct{ l *writeLock }

func (q queueTables) Any() bool {
	s := q.l.signal.Load()
	return s != nil && s.HasTables()
}

func (q queueTables) Has(table string) bool {
	s := q.l.signal.Load()
	return s != nil && s.HasTable(table)
}

// signalOfConn is queuehook.Of.
func signalOfConn(driverConn any) (*queuehook.Signal, error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return nil, errors.New("sqlite: not a connection of github.com/liustack/sqlite")
	}
	if c.connector.opts.auth != nil {
		// The SQL of the queue would meet the program's rules.
		return nil, fmt.Errorf("sqlite: %w", queuehook.ErrRuled)
	}
	if c.connector.opts.triggerDepth() < 2 {
		// A result of a handler deletes a delivery, whose trigger deletes
		// the message, whose trigger runs too.
		return nil, fmt.Errorf("sqlite: %w", queuehook.ErrTriggerDepth)
	}
	if c.wl == nil {
		return nil, errors.New("sqlite: the database has no file")
	}
	writeLocks.Lock()
	s := signalOfFile(c.wl.file)
	writeLocks.Unlock()
	c.connector.closeMu.Lock()
	c.connector.signal = weak.Make(s)
	c.connector.closeMu.Unlock()
	return s, nil
}

// signalOfFile is the signal of file, made when first asked for and given to
// the write lock the file has now. writeLocks is held.
func signalOfFile(file os.FileInfo) *queuehook.Signal {
	if s := findSignal(file); s != nil {
		return s
	}
	s := &queuehook.Signal{}
	addSignal(file, s)
	if l := findWriteLock(file); l != nil {
		l.signal.Store(s)
		l.poll = newPoller(l, s)
	}
	return s
}
