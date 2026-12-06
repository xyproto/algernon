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
	return c.queues.Of(table, name, c.wl.path), nil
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
	if c.wl == nil {
		return nil, errors.New("sqlite: the database has no file")
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	return signalOfFile(c.wl.file), nil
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
	}
	return s
}
