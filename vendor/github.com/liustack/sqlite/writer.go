// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"cmp"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
	"github.com/liustack/sqlite/internal/replhook"
)

// One database file has one writer inside the driver. A connection takes the
// file's write lock before a statement that may write, and gives it back once
// the connection is out of its transaction. Writers of one process wait for
// each other here, in order, and not in SQLite's busy handler, whose sleeps
// grow while the writer that holds the lock waits for a thread to run on.
// Readers never take it. Other processes still meet SQLite's own locks.
//
// Group commit: an autocommit statement that only changes the main database
// and depends on nothing of its connection (csqlite.Stmt.Mergeable) does not wait
// for the lock when another writer holds it. It joins the file's queue. The
// writer that gives the lock back runs the requests of the queue that its
// connection can run exactly as their own would (same key, neither
// connection changed since it opened: conn.canMerge) as one transaction,
// each statement in a SAVEPOINT of its own, and commits once. Each caller
// gets its own result after the commit. A request no writer can run that
// way gets the lock itself, in turn, and runs on its own connection. With no
// other writer a statement runs directly.
type writeLock struct {
	mu      sync.Mutex
	held    bool
	waiters []waiter   // writers that wait for the lock, in order
	queue   []*request // statements to merge, in order
	// gap is closed when a writer next gives the lock back, for the
	// connections it keeps out of the file (gapWait): nil while none
	// waits. gapLate counts those of them that have waited half their busy
	// timeout, from when they come to wait until they have run again. For
	// them the lock stays held when it is given back: turn says so, until
	// the first of them to run hands it on.
	gap     chan struct{}
	gapLate int
	turn    bool
	// What the files of the lock's connections hold of SQLite's locks
	// (busy.go): shared counts those with SHARED or more, and keepOut
	// those with PENDING or more, which keep every other connection out.
	// The holder of the lock sets wantFree while it waits for shared to go
	// down, and gets a token on freed each time it does.
	shared, keepOut atomic.Int32
	wantFree        atomic.Bool
	freed           chan struct{}
	// seq counts the writers and statements that came to wait, so that the
	// lock goes to whichever of them came first.
	seq  uint64
	refs int         // connections of the file, and 1 while attached
	file os.FileInfo // the file, whatever name it is opened by
	path string      // the name it was first opened by, for Stats
	// attached says the file is replicated (replhook.AttachOpen). Guarded by
	// writeLocks.
	attached bool
	// follow says another process replicates the file and this one called
	// replica.Start (replhook.Follow), and probed that another process
	// holds the lock of its staging, as the driver last looked
	// (replhook.Held), which it does as a connection opens and before a
	// checkpoint. started is attached or follow, read without a lock. All
	// three change with writeLocks and l.mu held.
	follow, probed bool
	started        atomic.Bool
	// probeAt and probeSalt are the WAL as it was when the driver last
	// looked while probed. Only the holder of the lock reads and writes
	// them.
	probeAt   int64
	probeSalt uint32
	// replOn says the connections of the file are set up for replication:
	// attached, follow or probed, guarded by l.mu, for release. replGen
	// counts the times it changed: a connection that last set itself up
	// for another one does it again before its next statement
	// (conn.checkReplication). Both change with writeLocks and l.mu held.
	replOn  bool
	replGen atomic.Uint32
	// staging says the staging folder of the file is there (its lock file,
	// replhook.Staging), as the driver last looked: as a connection opens,
	// before a checkpoint, and as replication ends in this process.
	// keepWAL is replOn or staging: the connections of the file run no
	// checkpoint, automatic or as they close, and refuse the PRAGMAs that
	// would, so that the next replica.Start finds what a process that did
	// not call it wrote in the WAL. Past the _wal_limit of a connection the
	// WAL starts over all the same, unless replOn (restartWAL). Both change
	// with writeLocks and l.mu held, with replGen.
	staging, keepWAL bool
	// attachRefs counts the references of attachments (ATTACH) among refs.
	// Guarded by writeLocks.
	attachRefs int
	// wrote says a statement of the program changed the file while it was
	// not replicated, as far as this process saw, also through an earlier
	// write lock of the file (written): replication may not start then
	// (replhook.AttachOpen). Guarded by l.mu, and wroteSet is the same,
	// read without it. walKnown says walLast and walLastSalt are what a
	// writer saw.
	wrote    bool
	wroteSet atomic.Bool
	walKnown bool
	// committed is the replicator's, called as a writer gives the lock
	// back (replhook.AttachOpen).
	committed atomic.Pointer[func(frames, salt uint32, limit int64)]
	stats     batchStats
	// walSkip is the length of the WAL in frames below which no connection
	// tries again to start it over, after a try that readers held off
	// (wallimit.go), and walPage the page size of the database read at the
	// last try, 0 before the first. Only the holder of the lock reads and
	// writes them.
	walSkip, walPage int64
	// pageRead says a writer read the page size for Stats (statsPageSize),
	// which it does once for the file. It is apart from walPage, so that
	// the WAL limit looks as it would with no Stats. Only the holder of the
	// lock reads and writes it.
	pageRead bool
	// walTries counts the tries to start the WAL over, and walRestarts
	// those that did.
	walTries, walRestarts atomic.Int64
	// walAt is the length of the WAL in frames at the last automatic
	// checkpoint the driver ran (checkpoint.go), and walSalt the salt of
	// the WAL then, which changes when the WAL starts over. Only the
	// holder of the lock reads and writes them. walCheckpoints counts
	// those checkpoints.
	walAt          int64
	walSalt        uint32
	walCheckpoints atomic.Int64
	// otherWrote says another process wrote since the last of those
	// checkpoints began, as far as this one saw: the WAL grew while it
	// ran, or a writer of this process was kept out by another
	// (busyWait). walAgain says checkpointAgain ran since. walLast and
	// walLastSalt are the length and the salt of the WAL as the last
	// writer that gave the lock back saw it. Only the holder of the lock
	// reads and writes them.
	otherWrote  atomic.Bool
	walAgain    bool
	walLast     int64
	walLastSalt uint32
	// signal is what the queue waits on (queuehook.Of), nil while no queue
	// asked for the file's. Set while writeLocks is held. poll is the
	// poller of the file, set with it, and leaving counts the connections
	// of conns that are closing (conn.leave). Both are guarded by
	// writeLocks.
	signal  atomic.Pointer[queuehook.Signal]
	poll    *poller
	leaving int
	// n is what Stats reports of the file, and conns the connections of
	// the file, whose counts Stats adds (conn.hits). conns is guarded by
	// writeLocks.
	n     counters
	conns []*conn
	// stopped is why the writes of the program to the file stopped in this
	// process (replhook.Stop), nil while they go on. It is set with l.mu
	// held, and read without it.
	stopped atomic.Pointer[error]
	// gate is the gate of the file (replhook.AttachGated), nil for none. It
	// changes only while the write lock is held, with l.mu held too: read
	// under l.mu, or by the holder of the lock.
	gate *replhook.Gate
}

// batchStats counts what group commit does on one file, for the benchmarks
// that decide whether waiting a little before a batch would pay.
type batchStats struct {
	batches atomic.Int64 // batches taken from the queue
	full    atomic.Int64 // batches that took maxBatch statements
	commits atomic.Int64 // batches committed
	merged  atomic.Int64 // statements committed by those
	// commitTime is the time spent in the COMMIT of those, in nanoseconds.
	commitTime atomic.Int64
}

// A waiter is a writer that waits for the lock: ch is closed as its wait
// ends, by the lock going to it or by the stop of the writes to the file.
// seq is its place in line (writeLock.seq).
type waiter struct {
	ch  chan struct{}
	seq uint64
	// end says how the wait ended, set under writeLock.mu before ch is
	// closed and the waiter leaves the line.
	end *waitEnd
}

// waitEnd is how the wait of a waiter ended: the lock went to it (handed),
// or the writes to the file stopped (refused, writeLock.stop) and the lock
// did not. A waiter whose own wait ended first, by its timeout or its
// context, looks here under writeLock.mu: only one the lock went to may
// give it back.
type waitEnd struct {
	handed  bool
	refused error
}

// A request is one statement of the queue.
type request struct {
	seq  uint64 // its place in line (writeLock.seq)
	ctx  context.Context
	key  string // the key of the caller's connection
	sql  string
	args []driver.NamedValue
	done chan struct{}
	// taken is when the last batch that had the request took it (clock),
	// for Stats: the caller's wait for the lock ended then.
	taken time.Duration
	res   result
	// lastID is the caller's last_insert_rowid: what it was when the request
	// was made, then what the statement left once it ran, as it would on
	// the caller's connection. The connection running the batch starts the
	// statement from it, so no value has to stand for "nothing inserted".
	lastID int64
	err    error
	// handed says the lock was handed to the caller, which runs the
	// statement itself.
	handed bool
	// wake says the statement carried queuehook.Wake: the connection that
	// runs it fires the signal of the file as it gives the lock back.
	wake bool
	// track says its caller counts it for TrackSQL: the connection that runs
	// it counts what SQLite did for it.
	track bool
	// flags holds reqEffects, and what a batch on a gated file did with
	// the statement (reqGated and after). One byte, so that a request keeps
	// its size.
	flags reqFlags
	// state says which came first once the request left the queue: the
	// driver, which starts the statement or hands the lock to the caller
	// (reqTaken), or the caller, which leaves as its context ends (reqLeft).
	// A caller that left gets nothing more, and its statement never runs. A
	// caller that came second waits for its answer.
	state atomic.Int32
}

// The flags of a request.
type reqFlags uint8

const (
	// reqEffects says the statement called a Go function that may have
	// side effects (one not marked Innocuous): its batch commits after it.
	reqEffects reqFlags = 1 << iota
	// reqGated says the file had a gate as the batch that ran the
	// statement began (gate.go). Then reqCommitted says the COMMIT of that
	// batch succeeded, reqChanged that the statement changed rows its
	// SAVEPOINT kept, and reqUnknown that the COMMIT failed of an I/O error
	// or a full disk (replhook.Call).
	reqGated
	reqCommitted
	reqChanged
	reqUnknown
)

// The states of a request.
const (
	reqWaiting int32 = iota // in the queue, or in a batch before its turn
	reqTaken                // its statement started, or the lock was handed to its caller
	reqLeft                 // its caller left
)

// maxBatch is the most statements one transaction of the queue takes.
const maxBatch = 256

// writeLocks holds the write lock of each file open. A file is found by
// what it is, not by its name: one file has more than one name (case on a
// file system that ignores it, a short 8.3 name on windows).
var writeLocks struct {
	sync.Mutex
	all []*writeLock
	// signals holds the signal of each file a queue asked for, while a
	// queue or the write lock of the file holds it: the write lock of a
	// file goes with its last connection, and the next one finds the
	// signal here.
	signals []fileSignal
}

// fileSignal is the signal of a file. The queues that wait on it and the
// write lock of the file hold it, not the list of signals: once none does,
// the GC frees it and dropSignal takes it off the list.
type fileSignal struct {
	file os.FileInfo
	s    weak.Pointer[queuehook.Signal]
}

// findSignal is the signal of file, nil if none. writeLocks is held.
func findSignal(file os.FileInfo) *queuehook.Signal {
	for _, fs := range writeLocks.signals {
		// Only the signal of file is read: reading a weak pointer while the
		// GC marks keeps what it points to for that cycle, so reading every
		// one would keep the signals nothing holds.
		if os.SameFile(fs.file, file) {
			if s := fs.s.Value(); s != nil {
				return s
			}
		}
	}
	return nil
}

// addSignal puts the new signal s of file on the list, until the GC frees
// it. writeLocks is held.
func addSignal(file os.FileInfo, s *queuehook.Signal) {
	ws := weak.Make(s)
	writeLocks.signals = append(writeLocks.signals, fileSignal{file, ws})
	runtime.AddCleanup(s, dropSignal, ws)
}

// dropSignal takes the signal that ws pointed to off the list, once the GC
// freed it.
func dropSignal(ws weak.Pointer[queuehook.Signal]) {
	writeLocks.Lock()
	defer writeLocks.Unlock()
	writeLocks.signals = slices.DeleteFunc(writeLocks.signals, func(fs fileSignal) bool { return fs.s == ws })
}

// newWriteLock is a write lock for file, named path, with the signal a queue
// asked for. writeLocks is held.
func newWriteLock(file os.FileInfo, path string) *writeLock {
	l := &writeLock{file: file, path: path, freed: make(chan struct{}, 1)}
	if gate, err := stoppedWith(path, file); err != nil {
		l.stop(err)
		l.gate = gate
	}
	if s := findSignal(file); s != nil {
		l.signal.Store(s)
		l.poll = newPoller(l, s)
	}
	writeLocks.all = append(writeLocks.all, l)
	return l
}

// fileOf is the file named path, for writeLocks.
func fileOf(path string) (os.FileInfo, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	// On windows the identity of the file is read when first compared:
	// read it now, while path names it. A FileInfo whose identity could not
	// be read is the same as no file.
	if !os.SameFile(fi, fi) {
		return nil, fmt.Errorf("sqlite: %s: cannot read what file it is", path)
	}
	return fi, nil
}

// findWriteLock is the write lock of file, nil if none. writeLocks is held.
func findWriteLock(file os.FileInfo) *writeLock {
	for _, l := range writeLocks.all {
		if os.SameFile(l.file, file) {
			return l
		}
	}
	return nil
}

// openWriteLock is the write lock of path for c, a new connection.
func openWriteLock(path string, c *conn) (l *writeLock, err error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	if l = findWriteLock(file); l == nil {
		l = newWriteLock(file, path)
	}
	l.refs++
	l.conns = append(l.conns, c)
	c.replGen = l.replGen.Load()
	return l, nil
}

// closeWriteLock gives back a reference to l: of c, a connection of the
// file that closes, or of an attachment when c is nil. The counts of c go
// to the file, in the same hold of writeLocks as c leaves conns, so that
// Stats finds them in one place or the other.
func closeWriteLock(l *writeLock, c *conn) {
	writeLocks.Lock()
	if c != nil {
		l.n.hits.Add(c.hits.Load())
		l.n.misses.Add(c.misses.Load())
		l.conns = slices.DeleteFunc(l.conns, func(x *conn) bool { return x == c })
		l.leaving--
	}
	l.refs--
	var p *poller
	if l.refs == 0 {
		writeLocks.all = slices.DeleteFunc(writeLocks.all, func(x *writeLock) bool { return x == l })
		if p = l.poll; p != nil {
			p.end()
		}
	}
	writeLocks.Unlock()
	if p != nil {
		p.drop()
	}
}

// leave counts c, a connection of l, among those that close, before SQLite
// closes it. As the last connection of l that stays leaves, the poller of l
// closes its own: the one SQLite closes last then checkpoints the WAL and
// deletes it, as the last connection of a database does.
func (l *writeLock) leave() {
	writeLocks.Lock()
	l.leaving++
	p := l.poll
	last := len(l.conns) == l.leaving
	writeLocks.Unlock()
	if last && p != nil {
		p.drop()
	}
}

// errBusy is what a writer gets when the lock stays taken past the busy
// timeout, as SQLite would answer.
var errBusy = csqlite.NewError(5, "database is locked", nil)

// errForeignKey is what a merged statement that leaves a deferred foreign
// key unresolved gets: the error its own COMMIT would have given.
var errForeignKey = csqlite.NewError(787, "FOREIGN KEY constraint failed", nil)

// errCorrupt is what SQLite gives the COMMIT of a transaction in which a
// statement found the database corrupt.
var errCorrupt = csqlite.NewError(CORRUPT, "database disk image is malformed", nil)

// acquire takes the lock, waiting up to timeout.
func (l *writeLock) acquire(ctx context.Context, timeout time.Duration) error {
	return l.acquireFor(ctx, timeout, nil)
}

// acquireFor is acquire that adds the time it waited to *waited, when not
// nil (TrackSQL).
func (l *writeLock) acquireFor(ctx context.Context, timeout time.Duration, waited *time.Duration) error {
	l.mu.Lock()
	if !l.held {
		l.held = true
		l.mu.Unlock()
		return nil
	}
	if timeout <= 0 {
		l.mu.Unlock()
		return errBusy
	}
	ch := make(chan struct{})
	end := new(waitEnd)
	l.seq++
	l.waiters = append(l.waiters, waiter{ch, l.seq, end})
	l.mu.Unlock()
	l.n.lockWaits.Add(1)
	start := time.Now()
	defer func() {
		d := time.Since(start)
		l.n.lockWaitTime.Add(int64(d))
		if waited != nil {
			*waited += d
		}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	var err error
	select {
	case <-ch:
		return end.refused // written before ch was closed
	case <-t.C:
		err = errBusy
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, w := range l.waiters {
		if w.ch == ch {
			l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
			return err
		}
	}
	// Out of line already: the lock went to it as the wait ended, or the
	// writes stopped and the lock stayed where it was.
	if end.handed {
		return nil
	}
	return end.refused
}

// release gives the lock back from c, nil for the replicator. c first runs
// one batch of the requests it can run. Then the lock goes to whichever came
// first of the first writer that waits for it and the first request of the
// queue. A request no batch takes, because no connection that runs one can
// run it, still gets the lock in its turn, however many writers keep coming.
// A request whose caller left is dropped there: no one would take the lock.
func (l *writeLock) release(c *conn) {
	if c != nil {
		c.countCommit(l)
	}
	l.mu.Lock()
	// An empty queue first: canMerge asks SQLite about every statement of
	// c, which one writer alone need not pay for. It runs without l.mu,
	// which every writer that comes waits for: it reads only c, which no
	// one else uses while c holds the lock. The queue may change meanwhile,
	// and take finds what is there then.
	merge := c != nil && len(l.queue) > 0
	if merge {
		l.mu.Unlock()
		merge = c.canMerge()
		l.mu.Lock()
	}
	if merge {
		if batch := l.take(c, nil); len(batch) > 0 {
			l.mu.Unlock()
			back := c.runBatch(batch)
			l.mu.Lock()
			l.requeue(back)
			if !c.c.AutoCommit() {
				// The transaction of the batch would not roll back
				// (conn.abandon): c keeps the lock, and Close gives it back.
				c.writing = true
				l.mu.Unlock()
				return
			}
		}
	}
	// What c and the batch committed can be read now: a queue that waits
	// for what one of those statements wrote looks again.
	if c != nil && c.wake {
		c.wake = false
		if s := l.signal.Load(); s != nil {
			s.Fire()
		}
	}
	// The WAL as it is now, which c knows once it has read it. A
	// connection that never did wrote nothing there.
	if frames, salt, ok := walNow(c); ok {
		if !l.pageRead {
			// Once for the file, as its WAL is first found.
			l.mu.Unlock()
			c.statsPageSize(l)
			l.mu.Lock()
		}
		l.n.walFrames.Store(int64(frames))
		if !l.started.Load() && !l.wrote && !c.settingUp && c.walMoved(l, frames, salt) {
			l.wrote = true
			l.wroteSet.Store(true)
			markWritten(l.path, l.file)
		}
		if c.probeDue(l, int64(frames), salt) {
			l.mu.Unlock()
			l.probe(l.path)
			l.mu.Lock()
		}
		if f := l.committed.Load(); f != nil {
			l.mu.Unlock()
			(*f)(frames, salt, c.walLimit)
			l.mu.Lock()
		}
		if c.walOver(l, int64(frames)) {
			l.mu.Unlock()
			c.restartWAL(l)
			l.mu.Lock()
		}
		// Also after the WAL limit looked: it may have found the WAL under
		// the limit, and past it a checkpoint that waited for readers in
		// vain leaves this one little or nothing to copy.
		if c.walDue(l, int64(frames), salt) {
			l.mu.Unlock()
			c.checkpoint(l, int64(frames))
			l.mu.Lock()
		}
		if c.walMissed(l, int64(frames), salt) {
			l.mu.Unlock()
			c.checkpointAgain(l)
			l.mu.Lock()
		}
		l.walLast, l.walLastSalt, l.walKnown = int64(frames), salt, true
	}
	// The connections the writer kept out of the file try again now,
	// beside the next writer: which of them runs first is the
	// scheduler's choice (docs/performance/busy-cores.md).
	if l.gap != nil {
		close(l.gap)
		l.gap = nil
	}
	if l.gapLate > 0 {
		// But one that has waited half its busy timeout lost that race
		// each time, as it does when the writers have the only core, and
		// would end with "database is locked" beside a file that was free
		// at every commit. So it goes first: the lock stays held until it
		// runs, and it hands the lock on (gapWait).
		l.turn = true
		l.mu.Unlock()
		return
	}
	l.handOn()
	l.mu.Unlock()
}

// handOn gives the lock, which is held, to whichever came first of the
// first writer that waits for it and the first request of the queue, or to
// no one. l.mu is held.
func (l *writeLock) handOn() {
	for {
		switch {
		case len(l.waiters) > 0 && (len(l.queue) == 0 || l.waiters[0].seq < l.queue[0].seq):
			w := l.waiters[0]
			l.waiters = l.waiters[1:]
			w.end.handed = true
			close(w.ch) // the lock goes to it, still held
		case len(l.queue) > 0:
			r := l.queue[0]
			l.queue = l.queue[1:]
			if !r.state.CompareAndSwap(reqWaiting, reqTaken) {
				close(r.done) // its caller left: it ends here
				continue
			}
			r.handed = true
			close(r.done)
		default:
			l.held = false
		}
		break
	}
}

// requeue puts back requests a batch could not run, in their place in line:
// the queue stays in the order the requests came. l.mu is held.
func (l *writeLock) requeue(back []*request) {
	if len(back) == 0 {
		return
	}
	l.queue = append(back, l.queue...)
	slices.SortStableFunc(l.queue, func(a, b *request) int { return cmp.Compare(a.seq, b.seq) })
}

// take moves the requests of the queue that c can run, after batch, into
// batch, up to maxBatch. l.mu is held.
func (l *writeLock) take(c *conn, batch []*request) []*request {
	n := 0
	for _, r := range l.queue {
		if r.key == c.key {
			n++
		}
	}
	if n = min(n, maxBatch-len(batch)); n > 0 {
		out := make([]*request, len(batch), len(batch)+n)
		copy(out, batch)
		rest := l.queue[:0] // in place: it writes behind where it reads
		for _, r := range l.queue {
			if r.key == c.key && len(out) < cap(out) {
				out = append(out, r)
			} else {
				rest = append(rest, r)
			}
		}
		clear(l.queue[len(rest):])
		l.queue = rest
		batch = out
	}
	if len(batch) > 0 {
		l.stats.batches.Add(1)
		if len(batch) == maxBatch {
			l.stats.full.Add(1)
		}
	}
	return batch
}

// lead runs req, whose connection c has just been handed the lock, as the
// first of a batch with the requests of the queue c can run: a request
// handed the lock does not take a commit of its own. It reports false when
// c cannot run req that way, which then runs alone.
func (l *writeLock) lead(c *conn, req *request) bool {
	c.noteWAL()
	req.handed = false
	req.done = make(chan struct{}) // runBatch closes it again
	req.state.Store(reqWaiting)    // and starts it
	l.mu.Lock()
	batch := l.take(c, []*request{req})
	l.mu.Unlock()
	back := c.runBatch(batch)
	ran := true
	for i, r := range back {
		if r == req {
			back = append(back[:i:i], back[i+1:]...)
			ran = false
			break
		}
	}
	if len(back) > 0 {
		l.mu.Lock()
		l.requeue(back)
		l.mu.Unlock()
	}
	return ran
}

// submit runs a mergeable statement: directly when the lock is free, in the
// queue when not.
func (l *writeLock) submit(ctx context.Context, c *conn, s *stmt, args []driver.NamedValue) (*result, error) {
	l.mu.Lock()
	if err := l.stoppedErr(); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	if !l.held {
		l.held = true
		l.mu.Unlock()
		c.gateHeld()
		return c.runHeld(ctx, s, args)
	}
	if c.busyTimeout <= 0 {
		l.mu.Unlock()
		return nil, errBusy
	}
	l.seq++
	req := &request{ctx: ctx, key: c.key, sql: s.sql, args: args, done: make(chan struct{}), lastID: c.c.LastInsertRowID(), seq: l.seq, wake: c.wake, track: c.tracking}
	c.wake = false // it goes with the request, to the connection that runs it
	// The wait starts before a batch can take the request.
	start := clock()
	l.queue = append(l.queue, req)
	l.mu.Unlock()
	l.n.lockWaits.Add(1)
	t := time.NewTimer(c.busyTimeout)
	defer t.Stop()
	var err error
	ended := false // the context
	select {
	case <-req.done:
		c.waited += l.waited(start, req)
		return c.answered(ctx, s, req)
	case <-t.C:
		err = errBusy
	case <-ctx.Done():
		err, ended = ctx.Err(), true
	}
	l.mu.Lock()
	for i, q := range l.queue {
		if q == req {
			l.queue = append(l.queue[:i], l.queue[i+1:]...)
			l.mu.Unlock()
			c.waited += l.waited(start, nil)
			return nil, err
		}
	}
	l.mu.Unlock()
	// Taken already: a batch has it, or it has the lock. The busy timeout
	// no longer counts, as the wait for the lock is over. The context does
	// until the statement starts: the caller then leaves, and the statement
	// never runs. Once it started, the caller waits for what became of it.
	if !ended {
		select {
		case <-req.done:
			c.waited += l.waited(start, req)
			return c.answered(ctx, s, req)
		case <-ctx.Done():
		}
	}
	if req.state.CompareAndSwap(reqWaiting, reqLeft) {
		// A batch may still set req.taken: the wait ends now.
		c.waited += l.waited(start, nil)
		return nil, ctx.Err()
	}
	<-req.done
	c.waited += l.waited(start, req)
	return c.answered(ctx, s, req)
}

// waited adds the wait of a request that came to the queue at start: until
// a batch took it, when one did, and else until now. req is nil when the
// caller left, or it is done (req.done is closed).
// It gives the wait, for TrackSQL.
func (l *writeLock) waited(start time.Duration, req *request) time.Duration {
	end := clock()
	if req != nil && !req.handed {
		// A request answered without the lock was taken by a batch, which
		// set taken.
		end = req.taken
	}
	l.n.lockWaitTime.Add(int64(end - start))
	return end - start
}

// runHeld runs s on c, which has just been given the write lock, and gives
// the lock back.
func (c *conn) runHeld(ctx context.Context, s *stmt, args []driver.NamedValue) (*result, error) {
	c.hold()
	if err := c.heldSyncFull(); err != nil {
		c.endWrite()
		return nil, err
	}
	var changes int64
	if c.call.on {
		changes = c.c.TotalChanges()
	}
	start := time.Now()
	r, stepped, err := s.run(ctx, args)
	c.runTime = time.Since(start)
	c.endWrite()
	if c.call.on {
		c.noteRun(s, true, stepped, changes, true, err)
	}
	return r, err
}

// answered is the result of a request of c once it is done.
func (c *conn) answered(ctx context.Context, s *stmt, req *request) (*result, error) {
	if req.handed {
		c.gateHeld()
		if err := c.heldSyncFull(); err != nil {
			c.hold()
			c.endWrite()
			return nil, err
		}
		if req.wake {
			c.wake = true // c has the lock and runs the statement, or gives the lock back
		}
		if err := ctx.Err(); err != nil {
			c.hold()
			c.endWrite()
			return nil, err
		}
		if err := c.wl.stoppedErr(); err != nil {
			// The writes stopped as it waited: nothing runs.
			c.hold()
			c.endWrite()
			return nil, err
		}
		if !c.canMerge() || !c.wl.lead(c, req) {
			if !c.c.AutoCommit() {
				// The batch c led would not roll back (conn.abandon). req
				// never ran and must not run in that transaction: c keeps
				// the lock until it is closed, and database/sql runs req on
				// another connection (refusal).
				c.writing = true
				return nil, c.refusal()
			}
			if c.retired() {
				// The batch c led left c spent, and req never ran: it
				// gives the lock back, and database/sql runs req on
				// another connection (refusal).
				c.writing = true
				c.endWrite()
				return nil, c.refusal()
			}
			return c.runHeld(ctx, s, req.args)
		}
		c.writing = true
		c.endWrite()
	} else {
		c.taken = req.taken // a batch of another connection ran it, for TrackSQL
	}
	if req.flags&reqGated != 0 {
		c.noteRequest(req)
	}
	c.c.SetLastInsertRowID(req.lastID)
	if req.err != nil {
		return nil, req.err
	}
	r := &req.res // req is done with: its result is the caller's
	r.id = req.lastID
	return r, nil
}

// mergeCheck is nil but in tests (canmerge_test.go), which set it to see
// where canMerge runs.
var mergeCheck func(c *conn)

// canMerge says c may run statements of other connections of its key: it
// runs them exactly as theirs would, since no connection of the key that
// changed itself (conn.private) ever joins the queue.
//
// Nor while a statement of c is not done (rows not read to their end), also
// one that holds no transaction, such as SELECT 1. The context of its rows
// interrupts c when it ends, and SQLite keeps an interrupt of a connection
// until no statement of it runs: the interrupt would reach every statement
// of the batch, of callers whose own context did not end. The interrupt of a
// merged statement that comes as the statement ends is let go by the next
// statement the batch starts, once no other statement of c runs.
func (c *conn) canMerge() bool {
	if mergeCheck != nil {
		mergeCheck(c)
	}
	return !c.private() && !c.closed && !c.bad && !c.readOnlyTx && !c.c.Broken() && !c.c.Spent() && c.c.AutoCommit() && !c.c.InTx() && !c.c.Active()
}

// beginWrite takes the write lock before a statement that may write. A
// connection in a read transaction does not wait for it, as SQLite does not
// call the busy handler then: in rollback journal mode the writer that
// holds the lock waits for this connection's read lock to go before it
// commits, so both would wait until the timeout. In WAL mode the writer's
// commit leaves this connection's snapshot old, so the write would fail
// once the wait ended.
//
// A read-only transaction set query_only, and SQLite then refuses a write
// before it starts, so it does not wait for the lock. SQLite lets the
// transaction turn query_only off again, also with a PRAGMA prepared
// before it: the flag is read from SQLite here, as the statement is about
// to run, and a write with it off waits for the lock as any other.
func (c *conn) beginWrite(ctx context.Context, readOnly bool) error {
	if c.wl == nil || c.writing || readOnly {
		return nil
	}
	if c.readOnlyTx {
		on, err := c.c.QueryOnly()
		if err != nil {
			return err
		}
		if on {
			return nil
		}
	}
	if c.call.on {
		if err := c.refuseWrite(); err != nil {
			return err
		}
	}
	timeout := c.busyTimeout
	if c.c.InTx() {
		timeout = 0
	}
	if err := c.wl.acquireWrite(ctx, timeout, &c.waited); err != nil {
		if c.call.on && c.refusedStop(err) {
			c.call.refused = true
		}
		return err
	}
	c.hold()
	c.gateHeld()
	if err := c.heldSyncFull(); err != nil {
		c.endWrite()
		return err
	}
	return nil
}

// endWrite gives the lock back once the connection holds nothing of the
// file that another writer would wait for: SQLite has no write transaction
// open on it, and none of its files a lock that keeps others out. The lock
// is held for as long as SQLite's own, and no longer. It is called after
// every statement, one at a time also when a call brings several.
//
// Autocommit does not say so, either way. With the rows of a write still
// open (INSERT ... RETURNING), SQLite commits what the connection wrote
// since only when those rows are done: the lock is kept until then, and the
// rows give it back when they are closed. A writer let in before would find
// SQLite's own lock held, and wait there for the whole busy_timeout. And a
// connection in a transaction whose write SQLite refused before it started
// to write (a connection that only reads, SQLITE_BUSY_SNAPSHOT) holds
// nothing of the file: with the lock kept until the transaction ended,
// every other writer waited for a transaction that could not write.
//
// With a rollback journal, a try for the whole file that fails against a
// reader (BEGIN EXCLUSIVE) leaves the connection SQLite's PENDING lock and
// no write transaction: keepOut counts it, and the lock is kept.
func (c *conn) endWrite() {
	if !c.writing || c.c.InWrite() || c.keepOut > 0 {
		// The time of the call that just ran is a commit's only when the
		// lock goes back after it (countCommit): a commit that comes
		// later, as rows close, has no time.
		c.runTime = 0
		return
	}
	c.writing = false
	if c.c.AutoCommit() {
		c.wl.release(c)
		return
	}
	// Still in its transaction: it committed nothing since it took the
	// lock, as a commit would have ended the transaction. So there is no
	// commit to report (replhook.AttachOpen), no batch to run on it and no
	// WAL of its own to look at: its snapshot would stop a checkpoint.
	c.runTime = 0
	c.wl.release(nil)
}

// runBatch runs requests of the queue as one transaction on c, which holds
// the lock and is out of any transaction, and answers each after the
// commit. It returns the requests c turned out not to be able to run, and
// those it did not get to, for the queue.
//
// No statement runs twice: what a statement did beside the database (a Go
// function, a virtual table) cannot be undone. A statement that fails keeps
// what SQLite kept of it, as its own autocommit transaction would (nothing,
// or the rows before the failure for ON CONFLICT FAIL), and its caller gets
// the error after the commit. One that leaves a deferred foreign key
// unresolved is undone by its SAVEPOINT, as its own COMMIT would fail. When
// a failure ends the whole transaction (an IO error, an interrupt, ON
// CONFLICT ROLLBACK), the statements that had run are gone with it.
func (c *conn) runBatch(batch []*request) (back []*request) {
	c.leading = true
	defer func() { c.leading = false }()
	// The statements set c's last_insert_rowid, which is c's own.
	own := c.c.LastInsertRowID()
	defer c.c.SetLastInsertRowID(own)
	// What the batch changes is counted here, not as c gives the lock back.
	defer c.noteHeld()
	took := clock()
	for _, r := range batch {
		r.taken = took
	}
	live := batch[:0] // in place: batch is runBatch's own
	for _, r := range batch {
		if err := r.ctx.Err(); err != nil {
			r.err = err
			close(r.done)
			continue
		}
		live = append(live, r)
	}
	batch = live
	if len(batch) == 0 {
		return nil
	}
	// The gate of the file, which c holds the lock of (gate.go).
	if c.wl.gate != nil {
		for _, r := range batch {
			r.flags |= reqGated
		}
	}
	changes := c.c.TotalChanges()
	if err := c.execCached("BEGIN IMMEDIATE"); err != nil {
		answer(batch, err)
		return nil
	}
	// ran holds the statements that ran, those that failed too: one that
	// failed may have kept rows (OR FAIL), which commit with the others, so
	// it is answered after the commit.
	ran := make([]*request, 0, len(batch))
	for i, r := range batch {
		out, cause := c.runOne(r)
		switch out {
		case skipped:
			close(r.done)
			continue
		case notHere:
			back = append(back, r)
			continue
		case ended:
			// r gets what ended the transaction, and those that ran before
			// it get SQLITE_ABORT_ROLLBACK, as SQLite gives the statements
			// of a transaction it rolled back. The statements after r never
			// reached c: they wait for the next batch.
			close(r.done)
			answer(ran, rolledBack(cause))
			return append(back, batch[i+1:]...)
		}
		ran = append(ran, r)
		if r.flags&reqEffects != 0 {
			// Its Go functions did something outside the database: commit
			// now, so that no later statement can roll it back. The rest
			// wait for the next batch.
			back = append(back, batch[i+1:]...)
			break
		}
	}
	start := time.Now()
	if err := c.execCached("COMMIT"); err != nil {
		if ioClass(err) {
			// It may have reached the WAL (replhook.Call.Unknown).
			for _, r := range ran {
				r.flags |= reqUnknown
			}
		}
		answer(ran, c.abandon(err))
		return back
	}
	for _, r := range ran {
		r.flags |= reqCommitted
	}
	commit := time.Since(start)
	c.wl.stats.commits.Add(1)
	c.wl.stats.commitTime.Add(int64(commit))
	var merged int64
	for _, r := range ran {
		if r.err == nil {
			merged++
		}
	}
	c.wl.stats.merged.Add(merged)
	if c.c.TotalChanges() != changes {
		c.wl.n.commits.Add(1)
		c.wl.n.commitTime.Add(int64(commit))
		c.wl.n.merged.Add(merged)
	}
	answer(ran, nil)
	return back
}

// rolledBack is the error of a statement of a batch whose transaction cause
// ended after the statement ran.
func rolledBack(cause error) error {
	return csqlite.NewError(ABORT_ROLLBACK, "abort due to ROLLBACK: "+cause.Error(), cause)
}

// errNotHere is what cached gives for SQL that is not exactly one statement,
// which a request never is: it then runs on its caller's connection.
var errNotHere = errors.New("sqlite: not mergeable here")

// An outcome is what runOne did with a request.
type outcome int

const (
	// skipped: the statement never stepped, and the transaction is still
	// open. Its context ended, its bind failed, or its prepare ran out of
	// memory or failed an I/O: r.err says which. It is answered alone.
	skipped outcome = iota
	// notHere: c does not run it as the caller's connection would. It did
	// nothing, and goes back to the queue.
	notHere
	// ran: it ran, and the transaction is still open. r.err is its own
	// error, or nil.
	ran
	// ended: the transaction is over. The statement, or a statement of the
	// batch around it, ended it with r.err.
	ended
)

// runOne runs one statement of a batch in a SAVEPOINT. When the transaction
// ended it also gives what ended it, as SQLite said it: an interrupt is not
// the error of the context of the others.
func (c *conn) runOne(r *request) (outcome, error) {
	r.flags &^= reqEffects
	if r.err = r.ctx.Err(); r.err != nil {
		return skipped, nil
	}
	s, err := c.cached(r.sql)
	if errors.Is(err, errNotHere) {
		return notHere, nil
	}
	if err != nil {
		r.err = err
		if c.c.AutoCommit() {
			// The prepare ended the transaction. SQLite runs statements of
			// its own while it prepares one (it reads the schema, and a
			// virtual table reads its tables as it is connected), and one
			// of those that runs out of memory rolls the transaction back.
			// Going on would run the rest of the batch with no transaction
			// around it, each statement committed by its RELEASE.
			return ended, err
		}
		if c.c.CorruptTx() {
			// One of those found the database corrupt: SQLite refuses the
			// other writes of the transaction and its COMMIT, as after a
			// step that did (CorruptTx below).
			r.err = c.abandon(err)
			return ended, r.err
		}
		if c.c.Spent() {
			// SQLite ran out of memory or failed an I/O on c as it
			// prepared it: that is the error of the request.
			return skipped, nil
		}
		// Its caller prepared it, so c does not prepare it as the caller's
		// connection does. A connection keeps the schema it last read
		// until it steps a statement, and c may have stepped none since
		// another connection changed the schema: SQLite then fails some
		// statements as it prepares them against the old schema (an
		// INSERT with a count of values that fits the old table and not
		// the new), without reading it again. Run on its caller's
		// connection, it gets what it would get alone.
		r.err = nil
		return notHere, nil
	}
	sort := func() (outcome, error) {
		err := s.s.Sort()
		if err == nil {
			return ran, nil
		}
		if c.c.AutoCommit() {
			// Sorting the statement again prepared its SQL once more, and
			// that prepare ended the transaction, as the one above can.
			r.err = err
			return ended, err
		}
		if c.c.CorruptTx() {
			r.err = c.abandon(err) // as for the prepare above
			return ended, r.err
		}
		// It runs on its caller's connection. Mergeable would sort it
		// again, and that prepare too could end the transaction.
		return notHere, nil
	}
	if out, err := sort(); out != ran {
		return out, err
	}
	// Sorted: Mergeable prepares nothing.
	if !s.s.Mergeable() {
		// Its caller found it mergeable. c sorted it when it last prepared
		// it, or when SQLite last did, which is only as it steps, and a
		// statement c sends back never steps here: the schema it was
		// sorted for may be gone (a trigger dropped since). So it is sorted
		// once more from its SQL. A statement c cannot run costs that
		// prepare only when its caller and c disagree.
		s.s.Reclassify()
		if out, err := sort(); out != ran {
			return out, err
		}
		if !s.s.Mergeable() {
			return notHere, nil
		}
	}
	// From here the statement has started: its caller no longer leaves. The
	// arguments of a caller that left are not the request's any more.
	if !r.state.CompareAndSwap(reqWaiting, reqTaken) {
		r.err = context.Canceled // its caller left as its context ended
		return skipped, nil
	}
	if r.wake {
		c.wake = true
	}
	if r.err = s.bind(r.args); r.err != nil {
		return skipped, nil
	}
	if err := c.execCached("SAVEPOINT merge"); err != nil {
		r.err = c.abandon(err)
		return ended, r.err
	}
	c.c.SetLastInsertRowID(r.lastID)
	var t *tracker
	if r.track {
		t = s.arm() // SQLite counts for its caller from here
	}
	var changes int64
	gated := r.flags&reqGated != 0
	if gated {
		changes = c.c.TotalChanges()
	}
	c.c.SetMerging(true)
	res, stepped, err := s.step(r.ctx)
	if gated {
		changes = c.c.TotalChanges() - changes
	}
	if t != nil {
		s.countWork(t) // under the text of its caller, on this connection
	}
	if c.c.RanEffects() {
		r.flags |= reqEffects
	}
	if c.c.SetMerging(false) {
		// SQLite prepared the statement again and it is no longer
		// mergeable: its prepare failed, so it did nothing, also when the
		// refusal fell on a statement a virtual table prepared meanwhile
		// (goClassify). It runs on its caller's connection.
		s.s.Reclassify()
		if e := c.execCached("ROLLBACK TO merge"); e != nil {
			r.err = c.abandon(e)
			return ended, r.err
		}
		if e := c.execCached("RELEASE merge"); e != nil {
			r.err = c.abandon(e)
			return ended, r.err
		}
		// It waits again: it did nothing, and its caller still waits.
		r.state.Store(reqWaiting)
		return notHere, nil
	}
	if !stepped {
		// Its context ended after its turn came.
		if e := c.execCached("RELEASE merge"); e != nil {
			r.err = c.abandon(e)
			return ended, r.err
		}
		r.err = err
		return skipped, nil
	}
	// SQLite keeps last_insert_rowid when it undoes a statement, so this is
	// the caller's whatever becomes of the statement.
	r.lastID = c.c.LastInsertRowID()
	if c.c.AutoCommit() {
		if err == nil {
			err = errBusy // cannot happen: a statement that succeeds keeps the transaction
		}
		r.err = ctxErr(r.ctx, err)
		return ended, err
	}
	// Alone, a statement that failed goes with its autocommit transaction,
	// unless SQLite keeps what it wrote (ON CONFLICT FAIL, Kept): then it
	// commits it. In a transaction SQLite undoes a failed statement only
	// with a statement journal, which it does not open for every write
	// that can fail after it wrote: a type error in a STRICT table comes
	// after the rows before it, and a virtual table fails after it wrote
	// its shadow tables (FTS5, as its tokenizer fails, or a trigger stops
	// it). So here the statement goes back to its SAVEPOINT unless SQLite
	// keeps it.
	undo := err != nil && !s.s.Kept()
	// SQLite rolls a statement it undoes back to its count of deferred
	// foreign keys, so a count left here is this statement's: alone, its
	// COMMIT would fail.
	if !undo && c.c.DeferredFKs() {
		err, undo = errForeignKey, true
	}
	if err != nil && c.c.CorruptTx() {
		// It found the database corrupt: SQLite refuses the other writes of
		// this transaction, and its COMMIT. Alone, its transaction rolls
		// back, and one it kept gets SQLITE_CORRUPT from its COMMIT.
		if !undo {
			err = errCorrupt
		}
		r.err = c.abandon(err)
		return ended, r.err
	}
	if !undo && c.c.VirtualTablesInTx() {
		// FTS5 writes the terms of an INSERT to its index only at the next
		// SAVEPOINT or at COMMIT, so a failure to write them (a broken
		// index, a full disk) would fall on the next statement of the batch
		// or on all of them. A SAVEPOINT of its own writes them now, inside
		// the statement's SAVEPOINT, also the terms of the rows SQLite kept
		// of a statement that failed. When it fails, the statement is undone
		// with the error: alone, its COMMIT would have failed with it.
		if ferr := c.flushVirtualTables(); ferr != nil {
			if c.c.AutoCommit() {
				r.err = ferr // the failure ended the transaction
				return ended, ferr
			}
			if c.c.CorruptTx() {
				r.err = c.abandon(ferr)
				return ended, r.err
			}
			err, undo = ferr, true
		}
	}
	if undo {
		if e := c.execCached("ROLLBACK TO merge"); e != nil {
			r.err = c.abandon(e)
			return ended, r.err
		}
	}
	if e := c.execCached("RELEASE merge"); e != nil {
		r.err = c.abandon(e)
		return ended, r.err
	}
	if !undo && changes > 0 {
		r.flags |= reqChanged
	}
	r.err = ctxErr(r.ctx, err)
	if err == nil {
		r.res = *res
	}
	return ran, nil
}

// flushVirtualTables makes the virtual tables of the transaction write what
// they hold back: SQLite calls their xSavepoint as a SAVEPOINT begins.
func (c *conn) flushVirtualTables() error {
	if err := c.execCached("SAVEPOINT flush"); err != nil {
		return err
	}
	return c.execCached("RELEASE flush")
}

// abandon rolls the transaction of a batch back when a statement the batch
// runs itself (SAVEPOINT, ROLLBACK TO, RELEASE, COMMIT) fails. A transaction
// that will not roll back makes c bad: c keeps the lock until it is closed,
// which rolls it back (writeLock.release).
func (c *conn) abandon(err error) error {
	if !c.c.AutoCommit() {
		c.execCached("ROLLBACK")
	}
	if !c.c.AutoCommit() {
		c.bad = true
	}
	return err
}

// answer gives each request its result, with err for all when it is not nil.
func answer(reqs []*request, err error) {
	for _, r := range reqs {
		if err != nil {
			r.err = err
		}
		close(r.done)
	}
}

// cached is a statement of the connection's cache for the queue's SQL.
func (c *conn) cached(sql string) (*stmt, error) {
	if s := c.cache[sql]; s != nil {
		return s, nil
	}
	p, tail, err := c.c.Prepare(sql)
	if err != nil {
		return nil, err
	}
	if p == nil || tail != "" {
		if p != nil {
			p.Finalize()
		}
		return nil, errNotHere // a request holds exactly one statement
	}
	if c.cache == nil {
		c.cache = map[string]*stmt{}
	}
	if len(c.cache) >= maxCached {
		for k, s := range c.cache {
			s.Close()
			delete(c.cache, k)
			break
		}
	}
	s := newStmt(c, p, sql, false)
	c.cache[sql] = s
	return s, nil
}

// dropCached lets go of the statements c keeps for the queue (cached).
// None of them runs: a batch is over.
func (c *conn) dropCached() {
	for k, s := range c.cache {
		s.Close()
		delete(c.cache, k)
	}
}

// controlFault is nil but in tests (fault_test.go), which set it to make a
// statement of execCached fail as one could: a ROLLBACK the connection could
// not prepare for want of memory leaves the transaction open.
var controlFault func(c *conn, sql string) error

// maxCached is the most statements a connection keeps for the queue.
const maxCached = 64

// execCached runs a statement of a batch with no parameters, such as
// SAVEPOINT merge. These few are kept apart from the statements of the
// requests and never closed while c is open: making room in c.cache for a
// request then never closes a statement in use, such as the request's own
// before its SAVEPOINT.
func (c *conn) execCached(sql string) error {
	if controlFault != nil {
		if err := controlFault(c, sql); err != nil {
			return err
		}
	}
	return c.execControl(sql)
}

// execControl runs sql, a statement with no parameters, with the statement c
// keeps for it in c.control, prepared the first time.
func (c *conn) execControl(sql string) error {
	s := c.control[sql]
	if s == nil {
		p, tail, err := c.c.Prepare(sql)
		if err != nil {
			return err
		}
		if p == nil || tail != "" {
			if p != nil {
				p.Finalize()
			}
			return fmt.Errorf("sqlite: %q is not one statement", sql)
		}
		if c.control == nil {
			c.control = map[string]*stmt{}
		}
		s = newStmt(c, p, sql, false)
		c.control[sql] = s
	}
	_, err := s.s.Step()
	if rerr := s.s.Reset(); err == nil {
		err = rerr
	}
	return err
}
