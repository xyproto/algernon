// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
)

// SQLite's automatic checkpoint runs after every commit that leaves the WAL
// at wal_autocheckpoint frames or more. With no reader that is once each so
// many frames: the checkpoint copies them all, and the next writer starts
// the WAL over. While reads overlap the WAL does not start over, so every
// commit runs a checkpoint, which syncs the WAL for the few frames the
// readers let it copy. Where a sync is slow the writer spends most of its
// time there.
//
// So the driver runs the automatic checkpoints of its connections itself:
// the connection that gives the write lock back runs one once the WAL has
// grown by its wal_autocheckpoint frames since the last one the driver ran
// (release in writer.go). It takes them from SQLite (takeCheckpoints), and
// PRAGMA wal_autocheckpoint reads and sets the number of frames as before.
//
// Not for a replicated file, whose replicator runs the checkpoints: its
// connections have wal_autocheckpoint at 0 and cannot set it. Nor while the
// staging folder of the file is there (writeLock.keepWAL), so that the next
// replica.Start finds the WAL as a process that did not call it, as a
// migration, left it. And not for a
// connection with an attached database: SQLite's own cover every database
// of a connection, the driver's only the main one, so that connection has
// SQLite's until it detaches.

// takeCheckpoints sets who runs the automatic checkpoints of c, and reads
// what wal_autocheckpoint the program gave it. It is called once c is set
// up, and after each statement that changes the connection: a PRAGMA, an
// ATTACH or a DETACH. It reads and sets fields of the connection, and
// cannot fail.
func (c *conn) takeCheckpoints() {
	if c.wl == nil {
		return
	}
	if c.c.Attached() {
		c.c.GiveAutoCheckpoint()
		c.walSQLite = true
		return
	}
	// SQLite has them at first, after a PRAGMA wal_autocheckpoint=N, which
	// sets its own, and after a DETACH.
	if n, ok := c.c.TakeAutoCheckpoint(); ok {
		c.walEvery = int64(n)
	}
	c.walSQLite = false
}

// walDue says an automatic checkpoint is due: the WAL, of frames frames
// now, has grown by the wal_autocheckpoint of c since the last one that
// ran. salt changes when the WAL starts over (csqlite.Conn.WALNow). c holds
// the write lock l and has just committed. l.mu is held.
func (c *conn) walDue(l *writeLock, frames int64, salt uint32) bool {
	if l.keepWAL || c.walEvery <= 0 || c.walSQLite || c.closed || c.bad {
		return false
	}
	if salt != l.walSalt || frames < l.walAt {
		// It started over: a checkpoint had copied all of it. The salt
		// tells, and so does a WAL shorter than it was, should a WAL made
		// anew have the salt of the one before.
		l.walSalt, l.walAt = salt, 0
	}
	return frames-l.walAt >= c.walEvery
}

// checkpoint runs the automatic checkpoint of c, which holds the write lock
// l and is out of any write transaction, on a WAL of frames frames. It is
// called without l.mu. As SQLite's own, it copies what the readers let it
// and waits for no one. One that could not run, as when c has a query open
// or another checkpoint runs, does not move walAt: the next commit tries
// again, as SQLite does at each commit past wal_autocheckpoint. Stats counts
// it and its time all the same.
func (c *conn) checkpoint(l *writeLock, frames int64) {
	if l.probe(l.path) {
		return
	}
	l.otherWrote.Store(false)
	start := time.Now()
	saw, _, err := c.c.Checkpoint(csqlite.CheckpointPassive)
	l.n.checkpoints.Add(1)
	l.n.checkpointTime.Add(int64(time.Since(start)))
	if err != nil {
		return
	}
	if now, salt, ok := c.c.WALNow(); ok && salt == l.walSalt && int64(now) > int64(saw) {
		// No writer of this process could commit while it ran.
		l.otherWrote.Store(true)
	}
	l.walAt = frames
	l.walAgain = false
	l.walCheckpoints.Add(1)
}

// The WAL starts over when a writer begins with every frame copied. While
// the driver's checkpoint runs, the write lock of SQLite is free, and a
// writer of another process can take it: one kept out gets in there more
// often than between two commits. What it commits comes after the frames
// the checkpoint copies, so the next writer cannot start the WAL over, and
// each commit adds its frames at the end of the file until the next
// checkpoint, a write that makes the file longer, whose sync takes longer
// on some disks: on ext4 with synchronous=FULL a writer committed at a
// third of its speed. So when another process wrote since the last
// checkpoint began, which then grew the WAL while it ran, or kept a writer
// of this one out, and the WAL has not started over, the driver checkpoints
// once more, which copies those few frames. It waits for a commit after the
// other process's: until then nothing of it is in the WAL, as when a writer
// of this process gave up while the other held the lock.

// walMissed says checkpointAgain is due. The last automatic checkpoint did
// not start the WAL over, another process wrote since it began, the WAL is
// not as the last writer of this process left it, frames and salt now
// against walLast, and checkpointAgain has not run since that checkpoint.
// c holds the write lock l and has given up SQLite's, and walDue has looked
// at the WAL. l.mu is held.
func (c *conn) walMissed(l *writeLock, frames int64, salt uint32) bool {
	if l.keepWAL || c.walEvery <= 0 || c.walSQLite || c.closed || c.bad {
		return false
	}
	moved := frames != l.walLast || salt != l.walLastSalt
	return moved && l.walAt > 0 && !l.walAgain && l.otherWrote.Load()
}

// checkpointAgain runs the checkpoint walMissed asks for, which does not
// move walAt as the automatic one does. Stats counts it and its time all
// the same. One that could not run is tried again at the next commit, as
// the automatic one. It is called without l.mu.
func (c *conn) checkpointAgain(l *writeLock) {
	if l.probe(l.path) {
		return
	}
	start := time.Now()
	_, _, err := c.c.Checkpoint(csqlite.CheckpointPassive)
	l.n.checkpoints.Add(1)
	l.n.checkpointTime.Add(int64(time.Since(start)))
	if err == nil {
		l.walAgain = true
	}
}
