// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import "time"

// pollOther is how long a connection that another process keeps out sleeps
// before it looks again (busyWait).
const pollOther = time.Millisecond

// busyWait is how the connection waits when SQLite finds a file locked
// (csqlite.BusyFunc), in the place of SQLite's own busy handler, which
// sleeps 1, 2, 5 and up to 100 ms and looks again. It sleeps no longer, and
// SQLite then tries its lock again, as before. Two things end the sleep
// early, and one makes it shorter.
//
// The first is the lock going, when another connection of this process
// holds it. Both cases come with a rollback journal:
//
//   - A writer keeps every other connection out for its whole commit, and the
//     next writer is in before the sleep ends. So a connection kept out is
//     woken when a writer gives the file's write lock back: SQLite then
//     tries its own lock in the gap before the next writer commits. The
//     connection takes no lock of the driver and no place among the
//     writers, and whether it or the next writer runs first is the
//     scheduler's choice. With every core busy the writers can win each
//     time: a connection that has waited half its busy timeout gets the
//     write lock held for it until it has run (gapWait).
//   - A writer cannot commit while a reader holds its lock, which a reader
//     holds for the time of one statement. So the connection that commits
//     is woken as the last reader of the process lets go.
//
// Which case it is, the connection reads from the locks its own files hold
// (noteLock), and what it reads may be wrong: the counts are per write
// lock, and a file attached to a connection is counted with that
// connection's main database. Then it is woken for nothing or not woken,
// and the sleep is the one SQLite would take.
//
// The second is another process. A connection that holds the write lock of
// its process (writing, or leading a batch), and does not wait for readers
// of the process, is kept out by another process, which gives no sign when
// it lets go. A sleep of up to 100 ms mostly ends while that process holds
// the lock again: beside one that commits a short transaction after the
// other, or one that writes from many goroutines, the wait could run out.
// So the connection looks again each millisecond (pollOther), and catches
// the gaps between the other's commits and its checkpoints. Its busy
// timeout counts the time on the clock, the tries between the sleeps too
// (host_busy): it gives up when the timeout has passed, not later and not
// sooner.
// In the step of a statement that writes main, the connection tries for
// WAL_WRITE_LOCK instead, at once and then each millisecond for as long as
// SQLite's handler would sleep, as sleepRead does, and SQLite tries again
// at once when it has it (csqlite.BusyFunc, pollReserve). A try of SQLite
// starts a read and then asks for the lock: when the read began before the
// other process committed, the lock comes free only as that commit makes
// the read old, and the try fails. On macOS a read of a file waits while
// another process writes it, so each try that read page 1 from the WAL
// while a commit of the other process was written ended with that commit
// and failed: a write of 2000 rows waited half a second beside a process
// that committed with no pause. The lock is mostly free just as such a try
// fails, so the try for it at once gets in.
// When the other process runs this driver, its writers that this process
// keeps out do the same. A writer that gets in while the other process
// checkpoints leaves frames the checkpoint did not copy, and that process
// checkpoints once more, so that its WAL still starts over (walMissed in
// checkpoint.go): a connection kept out by another process marks its write
// lock for that (otherWrote).
// What keeps such a connection out can also be in its own process and out
// of the driver's sight: the readers that PRAGMA wal_checkpoint(FULL),
// RESTART or TRUNCATE waits for, or a connection that attached the file.
// It looks again each millisecond then too, and marks otherWrote for
// nothing, which costs at most one more checkpoint after an automatic one.
//
// The third is the context of the call, when it is done: the connection
// gives up and gets SQLITE_BUSY, which ctxErr makes the error of the context.
func (c *conn) busyWait(sleep time.Duration, late bool, interrupted <-chan struct{}, reserve func() bool) (again, polled bool) {
	var done, freed <-chan struct{}
	if c.waitCtx != nil {
		done = c.waitCtx.Done()
	}
	if l := c.wl; l != nil {
		switch {
		case c.keepOut > 0:
			// It commits: it has SQLite's PENDING, and waits for readers.
			if l.shared.Load() <= c.shared {
				break // of another process
			}
			// A token comes each time a reader of the process lets go.
			// One left from an earlier wait goes first, and then the count
			// is read again, so that none is missed.
			l.wantFree.Store(true)
			defer l.wantFree.Store(false)
			select {
			case <-l.freed:
			default:
			}
			if l.shared.Load() <= c.shared {
				return true, false
			}
			freed = l.freed
		case l.keepOut.Load() > 0:
			// A writer of the process keeps it out.
			if c.toQueue {
				return false, false
			}
			if waited, ok := l.gapWait(sleep, late, interrupted, done); waited {
				return ok, false
			}
		}
	}
	if freed == nil && (c.writing || c.leading) {
		// Another process holds the lock.
		polled = true
		c.wl.otherWrote.Store(true)
		if reserve != nil {
			return pollReserve(sleep, reserve, interrupted, done), polled
		}
		sleep = min(sleep, pollOther)
	}
	t := time.NewTimer(sleep)
	defer t.Stop()
	for {
		select {
		case <-freed:
			if c.wl.shared.Load() > c.shared {
				continue // other readers still hold the file
			}
		case <-t.C:
		case <-interrupted:
			// SQLite says whether the interrupt is of this statement.
		case <-done:
			return false, polled
		}
		return true, polled
	}
}

// noteLock keeps the counts of the locks the files of the connection hold,
// for the connection and for the write lock of its file (csqlite.LockNote),
// and wakes the connection that waits for readers to let go.
func (c *conn) noteLock(held, keeps int) {
	l := c.wl
	c.shared += int32(held)
	c.keepOut += int32(keeps)
	if keeps != 0 {
		l.keepOut.Add(int32(keeps))
	}
	if held != 0 {
		l.shared.Add(int32(held))
		if held < 0 && l.wantFree.Load() {
			select {
			case l.freed <- struct{}{}:
			default:
			}
		}
	}
}

// forgetLocks takes what is left of the connection's counts out of the write
// lock's, once the connection is closed: a connection that broke may not
// have unlocked its files.
func (c *conn) forgetLocks() {
	if c.wl == nil {
		return
	}
	if c.keepOut != 0 {
		c.wl.keepOut.Add(-c.keepOut)
		c.keepOut = 0
	}
	if c.shared != 0 {
		c.wl.shared.Add(-c.shared)
		c.shared = 0
	}
}

// gapWait waits until a writer next gives the lock back, and no longer than
// sleep, or until a token comes on interrupted or done is closed. With
// late, the lock is then held for the connection until it runs, and it
// hands the lock on: here, whatever ended its wait. waited is false when no
// writer holds the lock, and then nothing was done. ok is false when done
// ended the wait.
func (l *writeLock) gapWait(sleep time.Duration, late bool, interrupted, done <-chan struct{}) (waited, ok bool) {
	l.mu.Lock()
	if l.keepOut.Load() == 0 {
		// The writer finished as the connection came here.
		l.mu.Unlock()
		return true, true
	}
	if !l.held {
		l.mu.Unlock()
		return false, true
	}
	if l.gap == nil {
		l.gap = make(chan struct{})
	}
	gap := l.gap
	if late {
		l.gapLate++
	}
	l.mu.Unlock()

	ok = true
	t := time.NewTimer(sleep)
	select {
	case <-gap:
	case <-t.C:
	case <-interrupted:
		// SQLite says whether the interrupt is of this statement.
	case <-done:
		ok = false
	}
	t.Stop()

	if late {
		l.mu.Lock()
		l.gapLate--
		if l.turn {
			l.turn = false
			l.handOn()
		}
		l.mu.Unlock()
	}
	return true, ok
}

// sleepRead is how the connection sleeps between two tries of SQLite to
// start a read of the WAL (csqlite.SleepFunc). SQLite reads the header of
// the WAL index, takes a read slot and reads the header again, and tries
// again when another process committed in between, sleeping longer each
// time after a few tries: 39 us times the square of the tries past 9, up to
// a third of a second, and the busy handler is not asked. Beside a process
// that commits more often than a try takes, as one that writes with no
// pause does, a try mostly fails, and the read starts only once a sleep
// happens to end in a pause of that process, such as its checkpoint: a
// writer waited a second while the other process checkpointed six times.
//
// A connection that holds the write lock of its process, in the step of a
// statement that writes the main database (reserve is not nil then), will
// write once the read has started, and the write waits for WAL_WRITE_LOCK,
// which no process commits without. So while SQLite sleeps it tries for
// that lock each millisecond (pollOther), as busyWait does, and stops
// sleeping once it has it: no process can commit then, the next try starts
// the read, and SQLite gets the lock as it asks for it
// (vfs.File.ReserveWriteLock). A lock SQLite did not take goes as the step
// returns (csqlite.SleepFunc). Any other sleep is as SQLite asks.
func (c *conn) sleepRead(d time.Duration, reserve func() bool) {
	if reserve == nil || !c.writing && !c.leading {
		time.Sleep(d)
		return
	}
	// Another process committed: see busyWait.
	c.wl.otherWrote.Store(true)
	end := time.Now().Add(d)
	for !reserve() {
		left := time.Until(end)
		if left <= 0 {
			return
		}
		time.Sleep(min(left, pollOther))
	}
}

// pollReserve tries reserve now and then each pollOther, for up to sleep,
// and returns once it took the lock or sleep has passed, true for SQLite to
// try again, or false once done is closed. A token on interrupted ends it
// too: SQLite says whether the interrupt is of this statement.
func pollReserve(sleep time.Duration, reserve func() bool, interrupted, done <-chan struct{}) bool {
	end := time.Now().Add(sleep)
	for !reserve() {
		left := time.Until(end)
		if left <= 0 {
			return true
		}
		t := time.NewTimer(min(left, pollOther))
		select {
		case <-t.C:
		case <-interrupted:
			t.Stop()
			return true
		case <-done:
			t.Stop()
			return false
		}
	}
	return true
}
