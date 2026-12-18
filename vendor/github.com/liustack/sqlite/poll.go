// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
)

// pollEvery is how often a poller reads, while someone watches.
const pollEvery = 100 * time.Millisecond

// A poller finds the commits to a file that fire no signal as they end: of
// another process, and those that reach the file as a database attached to
// another (queuehook.Signal.Watch). While someone watches the signal of the
// file, it reads PRAGMA data_version each pollEvery on a connection of its
// own, and fires the signal when the number moved. SQLite moves it when
// another connection committed since the last read: it finds the WAL, or in
// a rollback journal mode the file, not as it last saw it. It fires also
// when the read fails, SQLITE_BUSY too: something may have changed. With no
// one watching it reads nothing and runs no timer. Started again, it
// compares with what it read last on the same connection, so a commit while
// it stood still fires the signal at its first read. A connection it opened
// anew has read nothing: its first read fires.
//
// Its connection is the driver's: in no pool, not in the connections Stats
// counts, with no init and no authorizer of the program. It is read-only,
// and leaves the WAL as it is when it closes, as a replicator's does: it
// never writes or checkpoints, and takes no write lock. Each read is an
// autocommit statement, reset at once, so that it holds no snapshot that
// would keep a checkpoint from starting the WAL over. It opens at a read
// while the file has a connection of the driver that is not closing, and
// closes as the last of those closes, before SQLite closes it: that one
// then checkpoints and deletes the WAL, as the last connection of a
// database does.
//
// The poller of a file is that of its write lock, and ends with it
// (closeWriteLock).
type poller struct {
	l *writeLock
	s *queuehook.Signal
	// look is what the signal runs as someone starts watching (start).
	look *func()

	// mu guards running, which says the timer is set or its func runs,
	// and ended, set also with writeLocks held, once the write lock went.
	// due is when the timer is due, read as it was set while dueFor was
	// the Ticks of the signal: for a test (queuehook.Signal.SetTicks).
	mu      sync.Mutex
	running bool
	ended   bool
	timer   *time.Timer
	due     time.Time
	dueFor  *queuehook.Ticks

	// connMu is held while conn is opened, read on or closed. version is
	// what the last read on conn gave, when known says there was one.
	connMu  sync.Mutex
	conn    *csqlite.Conn
	stmt    *csqlite.Stmt
	version int64
	known   bool
	// reads counts the reads, for the tests. watch, when a test sets it,
	// is told of each read as it ends: when it began and ended, the number
	// it read, its error and whether it fires the signal.
	reads atomic.Int64
	watch atomic.Pointer[func(from, to time.Time, v int64, err error, fire bool)]
}

// newPoller is the poller of l, whose signal is s. writeLocks is held.
func newPoller(l *writeLock, s *queuehook.Signal) *poller {
	p := &poller{l: l, s: s}
	f := p.start
	p.look = &f
	s.SetLook(nil, p.look)
	return p
}

// start sets the timer, unless it is set or the poller ended.
func (p *poller) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running || p.ended {
		return
	}
	p.running = true
	if p.timer == nil {
		p.timer = time.AfterFunc(pollEvery, p.tick)
	} else {
		p.timer.Reset(pollEvery)
	}
	if ticks := p.s.Ticks(); ticks != nil {
		p.setDue(ticks)
	}
}

// tick reads, and sets the timer again while someone watches. While a
// test watches the ticks (queuehook.Signal.SetTicks), it tells the test of
// itself: with none, what it does for the test is one atomic load.
func (p *poller) tick() {
	ticks := p.s.Ticks()
	var ran time.Time
	if ticks != nil {
		if ticks.Before != nil {
			ticks.Before()
		}
		ran = time.Now()
	}
	due, ok := p.goOn(false, ticks)
	if !ok {
		return
	}
	fired := p.read()
	p.goOn(true, ticks)
	if ticks != nil {
		ticks.Done(queuehook.Tick{Due: due, Ran: ran, Fired: fired})
	}
}

// goOn says whether the poller goes on: it did not end and someone
// watches. Otherwise it stops. again sets the timer. With ticks, the Ticks
// of the signal or nil, it also gives when the timer was due, if it was
// set while ticks was the Ticks, and else zero.
func (p *poller) goOn(again bool, ticks *queuehook.Ticks) (due time.Time, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended || !p.s.Watched() {
		p.running = false
		return time.Time{}, false
	}
	if ticks != nil && p.dueFor == ticks {
		due = p.due
	}
	if again {
		p.timer.Reset(pollEvery)
		if ticks != nil {
			p.setDue(ticks)
		}
	}
	return due, true
}

// setDue keeps when the timer just set is due, for ticks. The clock is
// read after the timer was set, so that the time kept is no earlier than
// the timer is due. mu is held.
func (p *poller) setDue(ticks *queuehook.Ticks) {
	p.due, p.dueFor = time.Now().Add(pollEvery), ticks
}

// read reads PRAGMA data_version, and fires the signal unless it read what
// it read last. It says whether it fired the signal.
func (p *poller) read() (fired bool) {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	if p.conn == nil {
		writeLocks.Lock()
		open := len(p.l.conns) > p.l.leaving
		writeLocks.Unlock()
		if !open {
			return false
		}
		if err := p.open(); err != nil {
			p.s.Fire()
			return true
		}
	}
	p.reads.Add(1)
	from := time.Now()
	v, err := p.version1()
	fire := true
	switch {
	case err == nil && p.known && v == p.version:
		fire = false
	case err == nil:
		p.version, p.known = v, true
	case errors.Is(err, errBusyRead):
	default:
		// A new connection, at the next read.
		p.closeConn()
	}
	if w := p.watch.Load(); w != nil {
		(*w)(from, time.Now(), v, err, fire)
	}
	if fire {
		p.s.Fire()
	}
	return fire
}

// errBusyRead is under the error of a read that met SQLITE_BUSY.
var errBusyRead = errors.New("busy")

// version1 is what PRAGMA data_version gives, on conn. The statement is
// reset before it returns, which ends its read transaction.
func (p *poller) version1() (int64, error) {
	row, err := p.stmt.Step()
	var v int64
	if row {
		v = p.stmt.ColumnInt64(0)
	}
	if rerr := p.stmt.Reset(); err == nil {
		err = rerr
	}
	var e *csqlite.Error
	switch {
	case errors.As(err, &e) && e.Code() == BUSY:
		return 0, errBusyRead
	case err != nil:
		return 0, err
	case !row:
		return 0, errors.New("sqlite: PRAGMA data_version gave no row")
	}
	return v, nil
}

// open opens conn. connMu is held.
func (p *poller) open() error {
	c, err := csqlite.Open(p.l.path, csqlite.OpenReadOnly|csqlite.OpenNoMutex, "")
	if err != nil {
		return err
	}
	// It cannot commit, and its close cannot checkpoint: said all the same,
	// as for a connection of a replicator, so that no change of mode makes
	// it do either.
	err = c.NoCheckpointOnClose()
	if err == nil {
		err = c.SetWALAutoCheckpoint(0)
	}
	var s *csqlite.Stmt
	if err == nil {
		s, _, err = c.Prepare("PRAGMA data_version")
	}
	if err != nil {
		c.Close()
		return err
	}
	p.conn, p.stmt, p.known = c, s, false
	return nil
}

// closeConn closes conn, if open. connMu is held.
func (p *poller) closeConn() {
	if p.conn == nil {
		return
	}
	p.stmt.Finalize()
	p.conn.Close()
	p.conn, p.stmt, p.known = nil, nil, false
}

// drop closes conn, as the last connection of the file that stays closes.
// A later read opens it again, if the file has a connection again.
func (p *poller) drop() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	p.closeConn()
}

// end stops the poller for good, as its write lock goes. writeLocks is
// held: conn is closed apart (drop), as a read holds connMu and takes
// writeLocks.
func (p *poller) end() {
	p.mu.Lock()
	p.ended = true
	if p.timer != nil {
		p.timer.Stop()
	}
	p.running = false
	p.mu.Unlock()
	p.s.SetLook(p.look, nil)
}
