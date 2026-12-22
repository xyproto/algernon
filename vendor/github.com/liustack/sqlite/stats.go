// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/queuehook"
	"github.com/liustack/sqlite/internal/replhook"
)

// Report is what Stats gives: the numbers of the driver in this process, for
// a status page. It is plain data, for encoding/json as it is.
//
// A counter counts from the start of the process and never goes back, while
// its file stays open. A gauge, marked as such, is a value of now. Each field
// is read on its own as Stats runs, so the fields are not of one instant: a
// commit that ends while Stats runs may be in Commits and not yet in Merged.
// On windows the clock the times are read on moves in steps of the system's
// timer, up to 15.6ms: one commit, wait or checkpoint can be off by up to a
// step (a short one often reads 0), and only a sum over many is close.
type Report struct {
	// Memory is SQLite's memory, of the whole process.
	Memory MemoryStats
	// Files has a FileStats for each database file the driver has open now,
	// sorted by Path. A file drops out once its last connection closes and
	// no replicator runs on it, its numbers with it: opened again, it starts
	// from zero. Open's pool closes a connection idle for 5 minutes, so a
	// database no one used for that long is not listed.
	Files []FileStats
	// Consumes has how each Consume of package queue that runs in this
	// process stands, in the order they started. It is apart from Files:
	// a Consume is listed while it runs, also while its database fails and
	// its file has no connection open.
	Consumes []ConsumeStats
}

// MemoryStats is the memory SQLite takes from the system for its heap: the
// pages it caches, its statements and the rest of what it allocates. Blocks
// it freed are counted while the heap keeps them for reuse. The stacks of
// the connections are not counted.
type MemoryStats struct {
	// InUseBytes is what the heap holds now. A gauge.
	InUseBytes int64
	// HighWaterBytes is the most it held since the process started.
	HighWaterBytes int64
}

// FileStats is the numbers of one database file.
type FileStats struct {
	// Path is the file, as SQLite named it when the driver first opened it.
	Path string
	// Writes is how the writes of the process go.
	Writes WriteStats
	// WAL is the checkpoints the driver runs, and the length of the WAL.
	WAL WALStats
	// Errors counts the errors of SQLite that calls on the file returned.
	Errors ErrorStats
	// Statements counts how often a query or a write found its statement
	// kept by its connection.
	Statements StatementStats
	// Queues are the queues of package queue that this process opened on
	// the file with a database (sql.DB) that has a connection to it now,
	// sorted by Table and then Name. A queue that two of them opened is
	// listed once, with the later count.
	Queues []QueueStats
	// Replica is how replication of the file stands, nil when this process
	// did not call replica.Start for it. In a process that follows another,
	// it is what the process that uploads wrote in its state file.
	Replica *ReplicaStats
}

// WriteStats is how the writes of the process to a file go.
type WriteStats struct {
	// Commits counts the transactions that changed rows and committed:
	// each batch of group commit, and each write or transaction that ran on
	// its own. One that changed only the schema is not counted. Rows are
	// those SQLite counts for the connection (total_changes()), which tells
	// neither the database they are in nor whether a ROLLBACK TO undid
	// them: a transaction that wrote only temporary tables counts, and so
	// does one whose rows a ROLLBACK TO all undid.
	Commits int64
	// Merged counts the writes that ran without an error in the batches of
	// group commit that Commits counts.
	Merged int64
	// CommitTime is the time those commits took: the COMMIT of a batch, of
	// a sql.Tx or of a transaction run with Exec, and the whole of a write
	// that ran alone, as its commit is part of it. A write run with Query
	// commits inside Query or the reading of its rows (a COMMIT in Query
	// itself, an INSERT ... RETURNING as its rows are read to the end or
	// close), and counts once its rows close, without its time. Divided by
	// Commits it is about what a commit costs.
	CommitTime time.Duration
	// LockWaits counts the times a write, a transaction or the replicator
	// found the write lock of the file held, and waited.
	LockWaits int64
	// LockWaitTime is the time they waited: until the lock was theirs, or
	// a batch took their write, or they gave up.
	LockWaitTime time.Duration
	// Busy counts the calls that returned SQLITE_BUSY, "database is
	// locked": a lock stayed held past the busy timeout, or SQLite gave up
	// at once, as with a busy timeout of 0 (docs/guides/database-is-locked.md).
	// Errors counts them too, under Other.
	Busy int64
}

// WALStats is the WAL of a file.
type WALStats struct {
	// Checkpoints counts the checkpoints the driver ran on the file, those
	// that failed too: those it runs each wal_autocheckpoint pages, and
	// those that start the WAL over past _wal_limit. Not counted: those of
	// a replicated file, which its replicator runs, those SQLite runs for
	// a connection with an attached database, and a program's own PRAGMA
	// wal_checkpoint.
	Checkpoints int64
	// CheckpointTime is the time they took, the writers of the file
	// waiting meanwhile.
	CheckpointTime time.Duration
	// SizeBytes is the length of the WAL as the last write of the process
	// left it, 0 once the driver started it over, and 0 before the process
	// first wrote to the file in WAL mode. A gauge. A checkpoint of the
	// replicator shows at the next write, and a file that leaves WAL mode
	// keeps its last length. The -wal file on the disk can be longer:
	// SQLite writes it from the start again once it starts over.
	SizeBytes int64
}

// ErrorStats counts the errors of SQLite that calls on a file returned to
// the program, by their primary result code (Error.Code). The error of a
// context that ended is not counted, nor an error of the driver itself, as
// for a transaction that already ended or an argument it cannot bind.
type ErrorStats struct {
	// Full counts SQLITE_FULL, a full disk.
	Full int64
	// IO counts SQLITE_IOERR, a file that could not be read or written.
	IO int64
	// Corrupt counts SQLITE_CORRUPT, a database file that is damaged.
	Corrupt int64
	// Constraint counts SQLITE_CONSTRAINT: a UNIQUE, NOT NULL, CHECK or
	// FOREIGN KEY constraint that failed.
	Constraint int64
	// Other counts every other code. OtherCodes says which, by the name of
	// the code as in codes.go ("BUSY", "ERROR"), with only the codes seen.
	Other      int64
	OtherCodes map[string]int64
}

// StatementStats counts the queries (QueryContext) and writes (ExecContext)
// of the connections of a file, by whether their connection kept their
// statement (docs/how-it-works/query-cache.md). The statements a program prepares itself
// (Prepare) are not counted.
type StatementStats struct {
	// Hits counts those that found their statement kept by their
	// connection.
	Hits int64
	// Misses counts those that did not, and so prepared it.
	Misses int64
}

// QueueStats is a queue of package queue. Its numbers are those the last
// round of cleanup of the queue in this process counted, once a minute at
// most: q.Stats(ctx) counts them now.
type QueueStats struct {
	// Table is the table of its messages, as given to queue.Table.
	Table string
	// Name is the name of the queue.
	Name string
	// AsOf is when Subs was counted, the zero time until a round has.
	AsOf time.Time
	// Subs is how the messages of each subscription stood, by its name: of
	// the default subscription when the queue has no named one.
	Subs []QueueSubStats
}

// QueueSubStats is how the messages of a subscription stood at AsOf, as
// queue.SubStats says. Each count is a gauge.
type QueueSubStats struct {
	Sub                          string
	Waiting, Delayed, Held, Dead int64
	OldestWaitTime               time.Duration
}

// ConsumeStats is how a Consume of a queue of package queue stands now.
type ConsumeStats struct {
	// Path is the database file of the queue, as SQLite named it when the
	// driver first opened it. Table and Queue are the table of its
	// messages, as given to queue.Table, and the name of the queue.
	Path, Table, Queue string
	// Sub is the subscription it handles, "" for the default one, and Dead
	// says it hands out dead messages (queue.Dead).
	Sub  string
	Dead bool
	// Workers is how many workers it has. StuckWorkers is how many of them
	// are held by a handler that ran past MaxRun and has not returned 30
	// seconds after its context was cancelled. When the two are equal, it
	// takes no message. A gauge.
	Workers, StuckWorkers int64
	// LastError is the last error of the database it met since it started,
	// nil before the first, and kept once the database works again: in
	// JSON, its text, or null. LastErrorAt is when it came, and Errors
	// counts the statements of the database that failed for it, also those
	// whose error OnError did not get, and the give-backs of messages taken
	// and not run that failed (queue.MessageError.NotGivenBack). A Consume
	// whose Errors grows between two reports cannot reach its database, and
	// tries again by itself.
	LastError   error
	LastErrorAt time.Time
	Errors      int64
}

// textError is an error that encodes as its text in JSON, for
// ConsumeStats.LastError.
type textError struct{ err error }

func (e textError) Error() string                { return e.err.Error() }
func (e textError) Unwrap() error                { return e.err }
func (e textError) MarshalText() ([]byte, error) { return []byte(e.err.Error()), nil }

// ReplicaStats is how replication of a file stands, as Status of package
// replica says.
type ReplicaStats struct {
	// Phase is what replication does now: "starting", "replicating",
	// "following", "stopped" or "closed".
	Phase string
	// Replicator is the process of this machine that uploads the file, 0
	// when none does now.
	Replicator int
	// LatestTXID is the end of the last version of the head this machine
	// wrote and confirmed: the newest state in the replica.
	LatestTXID uint64
	// LatestTime is when it was staged, by the clock of the machine that
	// staged it.
	LatestTime time.Time
	// LagTime is how long the oldest staged commit not in the replica yet
	// has waited, 0 when there is none. A gauge.
	LagTime time.Duration
	// PendingBytes is what is staged and not uploaded yet. A gauge.
	PendingBytes int64
	// Error is what keeps the replica behind (Status.Err), "" when nothing
	// does.
	Error string
	// Replica is the ID of the replica, Epoch the epoch this process writes
	// it in, Lineage the ID of the staging folder of this machine, and
	// HeadVersion the version of the head confirmed last. Zero in a
	// process that follows.
	Replica     string
	Epoch       uint64
	Lineage     string
	HeadVersion uint64
	// Fork, once another machine took the replica over, is where the
	// history of this machine leaves it, such as "TXID 1200", "" before.
	Fork string
	// Restores counts the restores of the replica into the file since
	// replica.Start, the last at LastRestore. A counter.
	Restores    int64
	LastRestore time.Time
	// FullCopies counts the full copies of the file staged since
	// replica.Start, the last at LastFullCopy. A counter.
	FullCopies   int64
	LastFullCopy time.Time
}

// Stats gives the numbers of the driver in this process. It runs no SQL and
// waits for no write: what it reads is counted with atomics as the driver
// runs, and the list of files is held only while a connection opens or
// closes. The numbers of a queue come from its last round of cleanup, and
// those of a Consume from what it holds as it runs.
//
// A program puts it on its status page as it is, as JSON for example:
//
//	json.NewEncoder(w).Encode(sqlite.Stats())
func Stats() Report {
	inUse, high := csqlite.Memory()
	r := Report{Memory: MemoryStats{InUseBytes: inUse, HighWaterBytes: high}, Files: []FileStats{}, Consumes: []ConsumeStats{}}
	type open struct {
		l            *writeLock
		hits, misses int64
		queues       []*queuehook.Queues // those of the connectors of its connections
	}
	// The counts of the connections are read with the list held, as a
	// connection that closes adds its own to those of its file then: read
	// apart, they could be counted twice, or not at all.
	writeLocks.Lock()
	files := make([]open, 0, len(writeLocks.all))
	for _, l := range writeLocks.all {
		f := open{l: l, hits: l.n.hits.Load(), misses: l.n.misses.Load()}
		for _, c := range l.conns {
			f.hits += c.hits.Load()
			f.misses += c.misses.Load()
			if !slices.Contains(f.queues, c.queues) {
				f.queues = append(f.queues, c.queues)
			}
		}
		files = append(files, f)
	}
	writeLocks.Unlock()
	for _, f := range files {
		r.Files = append(r.Files, f.l.report(f.hits, f.misses, f.queues))
	}
	slices.SortStableFunc(r.Files, func(a, b FileStats) int { return strings.Compare(a.Path, b.Path) })
	for _, c := range queuehook.Consumes() {
		s := ConsumeStats{
			Path: c.Path, Table: c.Table, Queue: c.Queue, Sub: c.Sub, Dead: c.Dead,
			Workers: int64(c.Workers), StuckWorkers: int64(c.Stuck), LastErrorAt: c.LastErrorAt, Errors: c.Errors,
		}
		if c.LastError != nil {
			s.LastError = textError{c.LastError}
		}
		r.Consumes = append(r.Consumes, s)
	}
	return r
}

// counters are the numbers of a file that Stats reports, beside those
// writeLock keeps for its own work (batchStats, walCheckpoints, walTries).
// Each is written atomically where it moves.
type counters struct {
	// commits counts the transactions that changed rows and committed
	// (countCommit, runBatch), commitTime is their time in nanoseconds, and
	// merged counts the writes of the batches among them.
	commits, commitTime, merged atomic.Int64
	// lockWaits counts the waits for the write lock, and lockWaitTime is
	// their time in nanoseconds (acquire, submit).
	lockWaits, lockWaitTime atomic.Int64
	// checkpoints counts the checkpoints the driver ran, those that failed
	// too (checkpoint, restartWAL), and checkpointTime is their time in
	// nanoseconds.
	checkpoints, checkpointTime atomic.Int64
	// walFrames is the length of the WAL in frames as the last writer left
	// it, and pageSize the page size of the file, 0 until a connection read
	// it.
	walFrames, pageSize atomic.Int64
	// errs counts the errors calls returned, by primary result code.
	errs [256]atomic.Int64
	// hits and misses are those of the connections of the file that closed
	// (conn.hits).
	hits, misses atomic.Int64
	// replica gives how replication of the file stands, nil while it is
	// not attached (replhook.SetStats).
	replica atomic.Pointer[func() replhook.Stats]
}

// report is what Stats says of the file of l, whose connections had hits
// and misses and whose connectors have queues.
func (l *writeLock) report(hits, misses int64, queues []*queuehook.Queues) FileStats {
	n := &l.n
	f := FileStats{
		Path: l.path,
		Writes: WriteStats{
			Commits:      n.commits.Load(),
			Merged:       n.merged.Load(),
			CommitTime:   time.Duration(n.commitTime.Load()),
			LockWaits:    n.lockWaits.Load(),
			LockWaitTime: time.Duration(n.lockWaitTime.Load()),
			Busy:         n.errs[BUSY].Load(),
		},
		WAL: WALStats{
			Checkpoints:    n.checkpoints.Load(),
			CheckpointTime: time.Duration(n.checkpointTime.Load()),
		},
		Errors:     n.errors(),
		Statements: StatementStats{Hits: hits, Misses: misses},
		Queues:     []QueueStats{},
	}
	if page := n.pageSize.Load(); page > 0 {
		f.WAL.SizeBytes = n.walFrames.Load() * (page + walFrameHeader)
	}
	var all []*queuehook.Queue
	for _, r := range queues {
		all = append(all, r.All()...)
	}
	// Two sql.DB of the file may each have opened the queue: their last
	// counts are of the same rows, and the later one is given.
	slices.SortStableFunc(all, queuehook.CompareQueues)
	for i, q := range all {
		if i+1 < len(all) && queuehook.CompareQueues(q, all[i+1]) == 0 {
			if a, b := q.Counted(), all[i+1].Counted(); a != nil && (b == nil || a.At.After(b.At)) {
				all[i+1] = q
			}
			continue
		}
		f.Queues = append(f.Queues, queueStats(q))
	}
	if g := n.replica.Load(); g != nil {
		s := (*g)()
		f.Replica = &ReplicaStats{Phase: s.Phase, Replicator: s.Replicator, LatestTXID: s.LatestTXID, LatestTime: s.LatestTime,
			LagTime: s.Lag, PendingBytes: s.Pending, Error: s.Err, Replica: s.Replica, Epoch: s.Epoch,
			Lineage: s.Lineage, HeadVersion: s.HeadVersion, Fork: s.Fork, Restores: s.Restores, LastRestore: s.LastRestore, FullCopies: s.FullCopies, LastFullCopy: s.LastFullCopy}
	}
	return f
}

// statsPageSize reads the page size of the file of c, which holds the write
// lock l and has read the WAL of the file, for the length of the WAL that
// Stats gives. It does not change in WAL mode, and SQLite has it from the
// file already, so it is read as PRAGMA page_size reads it, with no
// statement. It is called without
// l.mu, and leaves walPage, which the WAL limit reads, to restartWAL.
func (c *conn) statsPageSize(l *writeLock) {
	size := int64(c.c.PageSize())
	if size <= 0 {
		return // the next writer reads it
	}
	l.n.pageSize.Store(size)
	l.pageRead = true
}

// queueStats is what Stats says of q.
func queueStats(q *queuehook.Queue) QueueStats {
	s := QueueStats{Table: q.Table, Name: q.Name, Subs: []QueueSubStats{}}
	if c := q.Counted(); c != nil {
		s.AsOf = c.At
		for _, b := range c.Subs {
			s.Subs = append(s.Subs, QueueSubStats{
				Sub: b.Sub, Waiting: int64(b.Waiting), Delayed: int64(b.Delayed), Held: int64(b.Held), Dead: int64(b.Dead),
				OldestWaitTime: b.OldestWait,
			})
		}
	}
	return s
}

// errors is what Stats says of the errors counted.
func (n *counters) errors() ErrorStats {
	e := ErrorStats{OtherCodes: map[string]int64{}}
	for code := range n.errs {
		v := n.errs[code].Load()
		if v == 0 {
			continue
		}
		switch code {
		case FULL:
			e.Full = v
		case IOERR:
			e.IO = v
		case CORRUPT:
			e.Corrupt = v
		case CONSTRAINT:
			e.Constraint = v
		default:
			e.Other += v
			e.OtherCodes[codeName(code)] = v
		}
	}
	return e
}

// codeNames are the names of the primary result codes, as in codes.go.
var codeNames = [...]string{
	ERROR: "ERROR", INTERNAL: "INTERNAL", PERM: "PERM", ABORT: "ABORT", BUSY: "BUSY",
	LOCKED: "LOCKED", NOMEM: "NOMEM", READONLY: "READONLY", INTERRUPT: "INTERRUPT",
	IOERR: "IOERR", CORRUPT: "CORRUPT", NOTFOUND: "NOTFOUND", FULL: "FULL",
	CANTOPEN: "CANTOPEN", PROTOCOL: "PROTOCOL", EMPTY: "EMPTY", SCHEMA: "SCHEMA",
	TOOBIG: "TOOBIG", CONSTRAINT: "CONSTRAINT", MISMATCH: "MISMATCH", MISUSE: "MISUSE",
	NOLFS: "NOLFS", AUTH: "AUTH", FORMAT: "FORMAT", RANGE: "RANGE", NOTADB: "NOTADB",
	NOTICE: "NOTICE", WARNING: "WARNING",
}

// codeName is the name of a primary result code, its number for one SQLite
// 3.54.1 does not have.
func codeName(code int) string {
	if code < len(codeNames) && codeNames[code] != "" {
		return codeNames[code]
	}
	return strconv.Itoa(code)
}

// noteErr counts err, which a call of the program on c returns, for Stats,
// and returns it. A database in memory has no file to count it for.
func (c *conn) noteErr(err error) error {
	if err != nil && c.wl != nil {
		c.countErr(err)
	}
	return err
}

// countErr counts err by its result code, when it is SQLite's.
func (c *conn) countErr(err error) {
	var e *Error
	if errors.As(err, &e) {
		c.wl.n.errs[e.Code()].Add(1)
	}
}

// started is the start of clock.
var started = time.Now()

// clock is the time since started, on the monotonic clock: a request keeps
// the time a batch took it in 8 bytes this way, where a time.Time takes 24
// and would make every request of group commit larger.
func clock() time.Duration { return time.Since(started) }

// hold marks c as holding the write lock, which it was just given.
func (c *conn) hold() {
	c.writing = true
	c.noteHeld()
	c.noteWAL()
}

// noteHeld notes the rows c changed and the transactions it rolled back so
// far, so that countCommit counts only what comes after. Rows change only
// while a connection holds the write lock, but a read transaction ends
// with a rollback, also without it.
func (c *conn) noteHeld() {
	c.runTime = 0
	if !c.c.Broken() {
		c.heldChanges, c.heldRollbacks = c.c.TotalChanges(), c.c.Rollbacks()
	}
}

// countCommit counts a commit of c, which gives the write lock l back out
// of any transaction, when c changed rows since it took the lock and rolled
// nothing back: it committed them.
func (c *conn) countCommit(l *writeLock) {
	if c.c.Broken() {
		return // it runs no C
	}
	changes, rollbacks := c.c.TotalChanges(), c.c.Rollbacks()
	if changes != c.heldChanges && rollbacks == c.heldRollbacks {
		l.n.commits.Add(1)
		l.n.commitTime.Add(int64(c.runTime))
	}
	c.heldChanges, c.heldRollbacks, c.runTime = changes, rollbacks, 0
}

// setReplicaStats is replhook.SetStats.
func setReplicaStats(path string, stats func() replhook.Stats) error {
	file, err := fileOf(path)
	if err != nil {
		return err
	}
	writeLocks.Lock()
	defer writeLocks.Unlock()
	l := findWriteLock(file)
	if l == nil || !l.attached && !l.follow {
		return errors.New("sqlite: " + path + " is not replicated")
	}
	l.n.replica.Store(&stats)
	return nil
}
