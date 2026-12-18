// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/replhook"
)

// stopped holds the files whose writes stopped in this process
// (replhook.Stop), until it ends: the write lock of a file goes with its
// last connection, and a new one reads the stop back from here. Entries are
// never dropped. A process stops the few files it replicates at most, so
// the list stays short. Its lock is taken after writeLocks, never before.
var stopped struct {
	sync.Mutex
	files []stoppedFile
}

type stoppedFile struct {
	id  fileID
	err error
	// gate is the gate the file had (writeLock.gate), which says what
	// became of a call refused, nil for none.
	gate *replhook.Gate
}

// stopFile is replhook.Stop.
func stopFile(path string, err error) error {
	file, ferr := fileOf(path)
	if ferr != nil {
		return ferr
	}
	id := identify(path, file)
	writeLocks.Lock()
	defer writeLocks.Unlock()
	l := findWriteLock(file)
	var gate *replhook.Gate
	if l != nil {
		l.mu.Lock()
		gate = l.gate
		l.mu.Unlock()
	}
	stopped.Lock()
	if i := slices.IndexFunc(stopped.files, func(s stoppedFile) bool { return s.id.same(id) }); i >= 0 {
		err = stopped.files[i].err
	} else {
		stopped.files = append(stopped.files, stoppedFile{id, err, gate})
	}
	stopped.Unlock()
	if l != nil {
		l.stop(err)
	}
	return nil
}

// stoppedErr is replhook.Stopped.
func stoppedErr(path string) error {
	file, err := fileOf(path)
	if err != nil {
		return nil
	}
	return stoppedOf(path, file)
}

// stoppedOf is the error of the stop of file, named path, nil when its
// writes did not stop. It reads the file system only when a stopped file
// is the same file by its identity, for its birth time.
func stoppedOf(path string, file os.FileInfo) error {
	_, err := stoppedWith(path, file)
	return err
}

// stoppedWith is stoppedOf, and the gate the file had as it stopped.
func stoppedWith(path string, file os.FileInfo) (*replhook.Gate, error) {
	stopped.Lock()
	var match []stoppedFile
	for _, s := range stopped.files {
		if os.SameFile(s.id.file, file) {
			match = append(match, s)
		}
	}
	stopped.Unlock()
	if len(match) == 0 {
		return nil, nil
	}
	id := identify(path, file)
	for _, s := range match {
		if s.id.same(id) {
			return s.gate, s.err
		}
	}
	return nil, nil
}

// stop stops the writes to l with err: it sets the flag every take of the
// lock for a statement checks (stoppedErr), and answers the writers that
// wait and the requests of the queue with err, none of which ran.
// writeLocks is held, or l is new.
func (l *writeLock) stop(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped.Load() != nil {
		return
	}
	l.stopped.Store(&err)
	for _, w := range l.waiters {
		w.end.refused = err
		close(w.ch)
	}
	l.waiters = nil
	now := clock()
	for _, r := range l.queue {
		if r.state.CompareAndSwap(reqWaiting, reqTaken) {
			r.err, r.taken = err, now
		}
		close(r.done)
	}
	clear(l.queue)
	l.queue = l.queue[:0]
}

// stoppedErr is why the writes to l stopped, nil when they did not.
func (l *writeLock) stoppedErr() error {
	if p := l.stopped.Load(); p != nil {
		return *p
	}
	return nil
}

// acquireWrite takes the lock for a statement of c, as acquireFor does,
// and gives it back with the error of the stop when the writes to the file
// stopped: nothing runs. The replicator's own takes of the lock do not
// look (replhook.Lock).
func (l *writeLock) acquireWrite(ctx context.Context, timeout time.Duration, waited *time.Duration) error {
	if err := l.acquireFor(ctx, timeout, waited); err != nil {
		return err
	}
	if err := l.stoppedErr(); err != nil {
		l.release(nil)
		return err
	}
	return nil
}
