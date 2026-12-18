// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"

	"github.com/liustack/sqlite/internal/replhook"
)

// A file replicated with replica.SyncCommit has a gate
// (replhook.AttachGated): each call of the program that may have committed
// to it waits, before it returns, until what it committed is in the
// replica. The call notes what it did as it runs (gatedCall), and asks the
// gate at its end (endCall), once the write lock went back: other writes
// commit meanwhile. A file with no gate pays a test of a field for each
// call, and the calls into SQLite one each.

// gatedCall is what the call that runs on a connection of a gated file did
// so far.
type gatedCall struct {
	// on says the call is gated: the file had a gate as the call started,
	// or as it took the write lock. gate is that gate, which the call asks
	// at its end: the connection may take another meanwhile.
	on   bool
	gate *replhook.Gate
	// wait, changed, unknown and refused are replhook.Call's Wait,
	// Changed, Unknown and Refused.
	wait, changed, unknown, refused bool
	lo                              replhook.Mark
	loOK                            bool
}

// setGate makes g the gate of c, nil for none: SQLite notes each call of c
// that commits while there is one.
func (c *conn) setGate(g *replhook.Gate) {
	c.gate = g
	c.c.WatchCommits(g != nil)
	c.syncFull = false
}

// beginCall starts the call of c that runs now, on a gated file.
func (c *conn) beginCall() {
	c.call = gatedCall{on: true, gate: c.gate}
	c.c.TakeCommitted()
	if c.gate.Lo != nil {
		c.call.lo, c.call.loOK = c.gate.Lo()
	}
}

// gateHeld takes the gate of the file as c holds the write lock: one that
// came after the call started gates the call from here, so that no write
// that commits once the file is gated returns before it is in the replica.
// The gate of a file changes only while its write lock is held.
func (c *conn) gateHeld() {
	if g := c.wl.gate; g != c.gate {
		c.setGate(g)
		if g != nil && !c.call.on {
			c.beginCall()
		}
	}
}

// endCall is what the call of c that runs now gives its caller, err being
// what it would give on a file with no gate. A call that may have
// committed waits first. One that committed nothing and failed asks the
// gate too, which says so: its error may come before it could commit (its
// SQL, its context, the busy timeout), and must not read as the error of
// a statement after a wait.
func (c *conn) endCall(ctx context.Context, err error) error {
	call := c.call
	c.call = gatedCall{}
	if c.c.TakeCommitted() {
		call.wait = true
	}
	if !call.wait && !call.refused && (err == nil || passesGate(err)) {
		return err
	}
	if call.wait && ioClass(err) {
		call.unknown = true
	}
	return call.gate.Done(ctx, replhook.Call{Err: err, Refused: call.refused, Wait: call.wait, Changed: call.changed, Unknown: call.unknown, Lo: call.lo, LoOK: call.loOK})
}

// passesGate says err, of a call that committed nothing, is one
// database/sql acts on, which goes to it as it is: driver.ErrBadConn, on
// which it runs the call again on another connection, and io.EOF, the end
// of the rows.
func passesGate(err error) bool {
	return err == io.EOF || errors.Is(err, driver.ErrBadConn)
}

// ioClass says err is SQLite's of a failed I/O or a full disk: a commit
// that failed so may have reached the WAL.
func ioClass(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code() == IOERR || e.Code() == FULL
}

// refuseWrite is the refusal of a write about to start in the call of c,
// on a gated file, nil to let it run: the connection has synchronous below
// FULL, or, for a call that committed nothing yet, the gate refuses.
func (c *conn) refuseWrite() error {
	if err := c.checkSyncFull(); err != nil {
		c.call.refused = true
		return err
	}
	g := c.call.gate
	if c.call.wait || g.Refuse == nil {
		return nil
	}
	if err := g.Refuse(); err != nil {
		c.call.refused = true
		return err
	}
	return nil
}

// heldSyncFull is refuseWrite's check of synchronous, for a call the file
// was gated for as c waited for its write lock (gateHeld): c holds the
// lock, and gives it back when it fails.
func (c *conn) heldSyncFull() error {
	if !c.call.on || c.syncFull {
		return nil
	}
	if err := c.checkSyncFull(); err != nil {
		c.call.refused = true
		return err
	}
	return nil
}

// errNotFull is under the refusal of a write on a gated file by a
// connection whose synchronous is below FULL.
var errNotFull = errors.New("sqlite: replica.SyncCommit needs synchronous=FULL (the default of the driver)")

// checkSyncFull says whether c has synchronous FULL or EXTRA, which a
// gated file needs: below it, a failed sync of the WAL could take back
// commits whose calls returned. It reads it once, and again after each
// statement that changes c, as the driver's own read: the authorizer of
// the program is not asked.
func (c *conn) checkSyncFull() error {
	if c.syncFull {
		return nil
	}
	n, err := c.c.Synchronous()
	if err != nil {
		return fmt.Errorf("%w: reading it: %w", errNotFull, err)
	}
	if n < 2 {
		return fmt.Errorf("%w: this connection has %d (a PRAGMA of its DSN, or one it ran)", errNotFull, n)
	}
	c.syncFull = true
	return nil
}

// refusedStop says err is the stop of the writes to the file of c, which
// refused a statement before it ran.
func (c *conn) refusedStop(err error) bool {
	return err != nil && c.wl != nil && err == c.wl.stoppedErr()
}

// noteRun notes a statement s that c ran alone, gated: held says c held
// the write lock as s ran, stepped that s stepped, changes and auto the
// rows SQLite had counted and whether c was in autocommit before it.
func (c *conn) noteRun(s *stmt, held, stepped bool, changes int64, auto bool, err error) {
	if !stepped {
		return
	}
	if held && !c.writing && c.c.AutoCommit() {
		// The lock went back after it: it ended a write, as a COMMIT or a
		// write of its own (a write that changed nothing too, so that a
		// retry of a write that committed waits for the first).
		c.call.wait = true
	}
	if auto && !s.readOnly && c.c.AutoCommit() && !c.c.InWrite() && c.c.TotalChanges() > changes && (err == nil || s.s.Kept()) {
		c.call.changed = true
	}
}

// noteRequest notes req, a statement of c a batch ran or handed back.
// The batch found the file gated (reqGated).
func (c *conn) noteRequest(req *request) {
	if !c.call.on {
		// The file was gated after the call started: its gate changes only
		// while its write lock is held, and under its mu.
		c.wl.mu.Lock()
		g := c.wl.gate
		c.wl.mu.Unlock()
		if g == nil {
			// Replication without a gate started after the batch: the
			// replicator whose gate it was ended, and has no wait to
			// give.
			return
		}
		c.setGate(g)
		c.call = gatedCall{on: true, gate: g}
	}
	if req.flags&reqCommitted != 0 {
		c.call.wait = true
		if req.flags&reqChanged != 0 {
			c.call.changed = true
		}
	}
	if req.flags&reqUnknown != 0 {
		c.call.wait, c.call.unknown = true, true
	}
}

// endQuery is endCall for a query that gave r and err: rows of a query
// whose call then fails are closed.
func (c *conn) endQuery(ctx context.Context, r *rows, err error) (*rows, error) {
	gerr := c.endCall(ctx, err)
	if err == nil && gerr != nil {
		r.Close()
		return nil, gerr
	}
	return r, gerr
}
