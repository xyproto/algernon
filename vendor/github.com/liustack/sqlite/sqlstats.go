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
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// The counts per SQL text (TrackSQL, docs/reference/sql-stats.md).
//
// Each statement of the driver (stmt) that runs a counted call gets a
// tracker, which only its connection writes, one call at a time: its counts
// are atomics with one writer. The tracker is linked to the entry of its
// text and file, and SQLStats adds the trackers of an entry together. So a
// call shares nothing with the calls of other connections, and takes no
// lock.
//
// The entries are a sync.Map. A statement finds or makes the entry of its
// text once, and pushes its tracker on the entry's list with a CAS on the
// head. As the statement is finalized, its tracker is only marked done. The
// reader of the counts, under its own mutex, adds the done trackers to
// their entry and unlinks them (fold), and lets entries go when the bound
// is reached (evict). A statement never waits for that mutex: it evicts
// only when TryLock gets it, and never while its connection holds the
// write lock (a transaction, a write, a batch of group commit), since the
// writers that wait would wait for that too. Folding runs in a goroutine of
// its own. No lock of a write, and no lock a write or a batch holds, is
// ever taken here.

// sqlTrack is the switch of TrackSQL: the one load a statement pays while
// it is off.
var sqlTrack atomic.Bool

// sqlReg holds the counts of now, nil until TrackSQL is first turned on.
// TrackSQL after off and ResetSQLStats put a new one in its place.
var sqlReg atomic.Pointer[sqlRegistry]

// sqlSwitch orders TrackSQL and ResetSQLStats. No call of a statement takes
// it.
var sqlSwitch sync.Mutex

// sqlSeed hashes the texts longer than maxSQLText.
var sqlSeed = maphash.MakeSeed()

const (
	maxSQLEntries = 5000      // texts counted at most
	maxSQLBytes   = 4 << 20   // bytes of SQL text kept at most
	maxSQLText    = 4 << 10   // a longer text is kept by its start, its length and a hash
	otherSQL      = "(other)" // the text of the calls that found no room
	evictShare    = 10        // a full registry lets go of a tenth of its texts
)

// maxPending is how many finalized statements may wait to be added to
// their texts before a goroutine of its own adds them (foldLater).
const maxPending = 4096

// SQLReport is what SQLStats gives: the counts per SQL text.
type SQLReport struct {
	// On says TrackSQL counts now.
	On bool
	// Since is when these counts started: TrackSQL(true) after it was off,
	// or ResetSQLStats.
	Since time.Time
	// Evicted counts the texts let go to make room, with their counts.
	Evicted int64
	// Statements has the counts of each SQL text of each database file, the
	// most Time first.
	Statements []SQLStat
}

// SQLStat is what the calls of one SQL text on one database file did. See
// docs/reference/sql-stats.md for what each count means.
type SQLStat struct {
	// Path is the database file, "" for a database in memory.
	Path string
	// SQL is the text of one statement, exactly as the program gave it. A
	// text longer than 4 KiB is its first 4 KiB and a comment with its
	// length and a hash of it all. "(other)" counts the calls whose text
	// found no room.
	SQL string

	// Calls counts the calls that ran it, alone or merged by group commit,
	// and Errors those of them that returned an error.
	Calls, Errors int64
	// RowsReturned counts the rows the program read from its queries, and
	// RowsChanged the RowsAffected of its writes.
	RowsReturned, RowsChanged int64

	// Time is the time of its calls, from when the driver got the call
	// until it returned (for a query, until its rows were read to the end or
	// closed), and MaxTime the longest one.
	Time, MaxTime time.Duration
	// LockWaitTime is the part of Time spent waiting for the write lock of
	// the file, or in the queue of group commit until a batch took the
	// statement.
	LockWaitTime time.Duration
	// BatchTime is the part of Time of a write merged into a batch another
	// connection ran, from when the batch took it until the batch committed.
	BatchTime time.Duration

	// What SQLite counted (sqlite3_stmt_status): steps forward through a
	// table in a full scan, sorts, rows put in automatic indexes, steps of
	// the virtual machine, and times SQLite prepared the statement again.
	FullScanSteps, Sorts, AutoIndexRows, VMSteps, Reprepares int64
}

// TrackSQL turns the counts per SQL text on or off, for every database the
// driver opens in this process. Turned on after it was off, the counts start
// from zero. Turned off, no call is counted, and the counts stay readable
// until the next TrackSQL(true) or ResetSQLStats. A call that started while
// it was on is counted to its end.
//
// SQLStats shows the SQL as the program sent it, values written into the
// text included: put it behind authentication.
func TrackSQL(on bool) {
	sqlSwitch.Lock()
	defer sqlSwitch.Unlock()
	if on && !sqlTrack.Load() {
		sqlReg.Store(newSQLRegistry())
	}
	sqlTrack.Store(on)
}

// ResetSQLStats starts the counts over from zero, on or off.
func ResetSQLStats() {
	sqlSwitch.Lock()
	defer sqlSwitch.Unlock()
	sqlReg.Store(newSQLRegistry())
}

// SQLStats gives the counts per SQL text, the SQL with the most Time first.
// It runs no SQL and takes no lock a read or a write waits for. It is made
// for a person or a debug page, not a loop: it adds up every text.
func SQLStats() SQLReport {
	r := SQLReport{On: sqlTrack.Load(), Statements: []SQLStat{}}
	reg := sqlReg.Load()
	if reg == nil {
		return r
	}
	r.Since = reg.since
	reg.mu.Lock()
	reg.entries.Range(func(_, v any) bool {
		e := v.(*sqlEntry)
		reg.pending.Add(-e.fold())
		var sum sqlValues
		e.sum(&sum)
		if sum[cCalls] != 0 || sum[cVMSteps] != 0 {
			r.Statements = append(r.Statements, sum.stat(e.key))
		}
		return true
	})
	r.Evicted = reg.evicted.Load()
	reg.mu.Unlock()
	slices.SortFunc(r.Statements, func(a, b SQLStat) int {
		if c := cmp.Compare(b.Time, a.Time); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.SQL, b.SQL)
	})
	return r
}

// The counts of a text, by index.
const (
	cCalls = iota
	cErrors
	cRowsReturned
	cRowsChanged
	cTime
	cMaxTime
	cLockWait
	cBatch
	cFullScan
	cSorts
	cAutoIndex
	cVMSteps
	cReprepares
	nCounts
)

type sqlValues [nCounts]int64

// add adds w to v: MaxTime is the larger, the others the sum.
func (v *sqlValues) add(w *sqlValues) {
	for i := range v {
		if i == cMaxTime {
			v[i] = max(v[i], w[i])
		} else {
			v[i] += w[i]
		}
	}
}

func (v *sqlValues) stat(k sqlKey) SQLStat {
	return SQLStat{
		Path: k.path, SQL: k.sql,
		Calls: v[cCalls], Errors: v[cErrors], RowsReturned: v[cRowsReturned], RowsChanged: v[cRowsChanged],
		Time: time.Duration(v[cTime]), MaxTime: time.Duration(v[cMaxTime]),
		LockWaitTime: time.Duration(v[cLockWait]), BatchTime: time.Duration(v[cBatch]),
		FullScanSteps: v[cFullScan], Sorts: v[cSorts], AutoIndexRows: v[cAutoIndex], VMSteps: v[cVMSteps], Reprepares: v[cReprepares],
	}
}

// sqlKey is a text on a file.
type sqlKey struct{ path, sql string }

// keyOf is the key of sql on the file at path. A text longer than
// maxSQLText is kept by its start, cut where a character starts, its length
// and a hash of it all: two that differ only past the start are two keys.
func keyOf(path, sql string) sqlKey {
	if len(sql) > maxSQLText {
		h := maphash.String(sqlSeed, sql)
		cut := maxSQLText
		for cut > 0 && !utf8.RuneStart(sql[cut]) {
			cut--
		}
		sql = sql[:cut] + " /* " + strconv.Itoa(len(sql)) + " bytes, hash " + strconv.FormatUint(h, 16) + " */"
	}
	return sqlKey{path, sql}
}

// sqlRegistry holds the counts from one start (TrackSQL, ResetSQLStats).
type sqlRegistry struct {
	gen   uint64
	since time.Time
	// mu is the reader's: it folds and evicts under it. A writer only ever
	// takes it with TryLock.
	mu      sync.Mutex
	entries sync.Map // sqlKey to *sqlEntry
	// count and bytes are the entries and their bytes of SQL, otherSQL
	// left out, reserved before an entry is made: they never pass the bound.
	count, bytes atomic.Int64
	// pending counts the trackers marked done and not folded yet.
	pending atomic.Int64
	evicted atomic.Int64
	// folding says a goroutine of foldLater runs.
	folding atomic.Bool
}

// sqlGen counts the registries made, so that a tracker of an earlier one is
// known (tracker.gen). Guarded by sqlSwitch.
var sqlGen uint64

func newSQLRegistry() *sqlRegistry {
	sqlGen++
	return &sqlRegistry{gen: sqlGen, since: time.Now()}
}

// The states of an entry: evicting while the reader checks that no tracker
// came, evicted once it is out of the map.
const (
	entryLive int32 = iota
	entryEvicting
	entryEvicted
)

// sqlEntry is one text of one file: what its folded trackers counted, and
// the trackers that count now.
type sqlEntry struct {
	key   sqlKey
	state atomic.Int32
	head  atomic.Pointer[tracker]
	// folded is guarded by the registry's mu.
	folded sqlValues
}

// push links t to e. t.next is written only before t is on the list, and
// after that only by the reader under its mutex.
func (e *sqlEntry) push(t *tracker) {
	for {
		h := e.head.Load()
		t.next = h
		if e.head.CompareAndSwap(h, t) {
			return
		}
	}
}

// fold adds the done trackers of e to e.folded and unlinks them, and says
// how many of those pending counts it folded. The registry's mu is held.
func (e *sqlEntry) fold() int64 {
	var n int64
	var prev *tracker
	for t := e.head.Load(); t != nil; {
		next := t.next
		if !t.done.Load() {
			prev, t = t, next
			continue
		}
		var w sqlValues
		t.values(&w)
		e.folded.add(&w)
		if !t.orphan {
			n++
		}
		if prev != nil {
			prev.next = next
		} else if !e.head.CompareAndSwap(t, next) {
			// Trackers were pushed in front of t since: find the one before it.
			p := e.head.Load()
			for p.next != t {
				p = p.next
			}
			p.next = next
			prev = p
		}
		t = next
	}
	return n
}

// sum is what e counted: folded, and its trackers that count now. The
// registry's mu is held, and e is folded.
func (e *sqlEntry) sum(v *sqlValues) {
	*v = e.folded
	for t := e.head.Load(); t != nil; t = t.next {
		var w sqlValues
		t.values(&w)
		v.add(&w)
	}
}

// tracker counts the calls of one statement while TrackSQL is on. Only the
// connection of the statement writes it, one call at a time: its counts are
// atomics with one writer, which the reader reads as they run.
type tracker struct {
	gen  uint64 // of its registry
	next *tracker
	// done says its statement was finalized: it counts no more, and the
	// reader may fold it.
	done atomic.Bool
	// orphan says it never counted: its entry was going as it was linked.
	// It is not in pending. Written before done is set.
	orphan bool
	// reprep is the count of Reprepares of the statement as last read. The
	// counts of SQLite are read and started over (csqlite.Stmt.Work), but
	// Reprepares is never started over: the caches read it.
	reprep int
	// q is the query whose rows are open, which its rows count (rows.t).
	q queryCall
	n [nCounts]atomic.Int64
}

// queryCall is what a query counts until its rows close.
type queryCall struct {
	start, waited time.Duration
	changes       int64 // total_changes as it started, for a query that writes
	rows          int64
	failed        bool
}

func (t *tracker) values(v *sqlValues) {
	for i := range v {
		v[i] = t.n[i].Load()
	}
}

// add adds d to count i. There is one writer: no read-modify-write is
// needed.
func (t *tracker) add(i int, d int64) {
	if d != 0 {
		t.n[i].Store(t.n[i].Load() + d)
	}
}

// arm is the tracker of s for the counts of now, made when s has none of
// them, before a call of s runs. It is nil when s cannot run.
func (s *stmt) arm() *tracker {
	if s.s == nil || s.c.c.Broken() {
		return nil
	}
	reg := sqlReg.Load()
	if t := s.t; t != nil && t.gen == reg.gen {
		return t
	}
	return s.newTracker(reg)
}

// newTracker links a new tracker of s to the entry of its text in reg, and
// starts SQLite's counts of s over, so that what s did before is not
// counted.
func (s *stmt) newTracker(reg *sqlRegistry) *tracker {
	if s.t != nil {
		s.untrack()
	}
	path := ""
	if s.c.wl != nil {
		path = s.c.wl.path
	}
	e := reg.entry(keyOf(path, s.sql), !s.c.writing && !s.c.leading)
	t := &tracker{gen: reg.gen}
	e.push(t)
	// The reader marks an entry evicting before it looks whether a tracker
	// is linked: it saw t, or t sees the mark.
	if e.state.Load() != entryLive {
		// The entry goes, or may: the reader then lets it go, or keeps it
		// for t. Neither is waited for. t stays on it empty, left out of
		// pending, and s counts under otherSQL, which never goes.
		t.orphan = true
		t.done.Store(true)
		t = &tracker{gen: reg.gen}
		reg.other(path).push(t)
	}
	s.s.Work()
	t.reprep = s.s.Reprepares()
	s.t = t
	return t
}

// entry is the entry of k, made when there is none. When the bound is
// reached, entries go to make room if mayEvict and the reader's mutex is
// free. Otherwise k is counted under otherSQL.
func (r *sqlRegistry) entry(k sqlKey, mayEvict bool) *sqlEntry {
	if v, ok := r.entries.Load(k); ok {
		return v.(*sqlEntry)
	}
	n := int64(len(k.sql))
	if !r.reserve(n) {
		if !mayEvict || !r.mu.TryLock() {
			return r.other(k.path)
		}
		r.evict()
		r.mu.Unlock()
		if !r.reserve(n) {
			return r.other(k.path)
		}
	}
	k.sql = strings.Clone(k.sql) // it may be cut from a longer string of the program's
	e := &sqlEntry{key: k}
	if v, loaded := r.entries.LoadOrStore(k, e); loaded {
		r.count.Add(-1)
		r.bytes.Add(-n)
		return v.(*sqlEntry)
	}
	return e
}

// reserve takes room for an entry of n bytes of text, if the bound leaves
// it.
func (r *sqlRegistry) reserve(n int64) bool {
	if r.count.Add(1) > maxSQLEntries {
		r.count.Add(-1)
		return false
	}
	if r.bytes.Add(n) > maxSQLBytes {
		r.bytes.Add(-n)
		r.count.Add(-1)
		return false
	}
	return true
}

// other is the entry otherSQL of the file at path, which is never evicted
// and takes no room in the bound: one more entry for each file at most.
func (r *sqlRegistry) other(path string) *sqlEntry {
	k := sqlKey{path, otherSQL}
	if v, ok := r.entries.Load(k); ok {
		return v.(*sqlEntry)
	}
	v, _ := r.entries.LoadOrStore(k, &sqlEntry{key: k})
	return v.(*sqlEntry)
}

// evict lets go of about a tenth of the entries, those with the fewest calls
// that no tracker counts into. r.mu is held.
func (r *sqlRegistry) evict() {
	type candidate struct {
		e     *sqlEntry
		calls int64
	}
	var free []candidate
	n := 0
	r.entries.Range(func(_, v any) bool {
		e := v.(*sqlEntry)
		r.pending.Add(-e.fold())
		if e.key.sql == otherSQL {
			return true
		}
		n++
		if e.head.Load() == nil {
			free = append(free, candidate{e, e.folded[cCalls]})
		}
		return true
	})
	slices.SortFunc(free, func(a, b candidate) int { return cmp.Compare(a.calls, b.calls) })
	want := max(1, n/evictShare)
	for _, c := range free {
		if want == 0 {
			break
		}
		e := c.e
		if !e.state.CompareAndSwap(entryLive, entryEvicting) {
			continue
		}
		if e.head.Load() != nil {
			e.state.Store(entryLive) // a tracker came: it stays
			continue
		}
		r.entries.CompareAndDelete(e.key, e)
		r.count.Add(-1)
		r.bytes.Add(-int64(len(e.key.sql)))
		r.evicted.Add(1)
		e.state.Store(entryEvicted)
		want--
	}
}

// foldAll folds the done trackers of every entry. r.mu is held.
func (r *sqlRegistry) foldAll() {
	r.entries.Range(func(_, v any) bool {
		r.pending.Add(-v.(*sqlEntry).fold())
		return true
	})
}

// untrack marks the tracker of s done, as s is finalized. When many wait to
// be folded, a goroutine folds them.
func (s *stmt) untrack() {
	t := s.t
	s.t = nil
	t.done.Store(true)
	reg := sqlReg.Load()
	if reg.gen != t.gen {
		return // of counts started over since: no one reads them
	}
	if reg.pending.Add(1) > maxPending {
		reg.foldLater()
	}
}

// foldLater folds the done trackers in a goroutine of its own, one at a
// time: the statement that finalized the last of them may hold the write
// lock, and the reader may hold r.mu as long as it reads.
func (r *sqlRegistry) foldLater() {
	if !r.folding.CompareAndSwap(false, true) {
		return
	}
	go func() {
		r.mu.Lock()
		r.foldAll()
		r.mu.Unlock()
		r.folding.Store(false)
	}()
}

// countWork adds what SQLite did for s since t last read it.
func (s *stmt) countWork(t *tracker) {
	if s.s == nil || s.c.c.Broken() {
		return
	}
	w := s.s.Work()
	t.add(cFullScan, w.FullScanSteps)
	t.add(cSorts, w.Sorts)
	t.add(cAutoIndex, w.AutoIndexRows)
	t.add(cVMSteps, w.VMSteps)
	if p := s.s.Reprepares(); p != t.reprep {
		if p > t.reprep {
			t.add(cReprepares, int64(p-t.reprep))
		} else {
			// Fewer: an EXPLAIN prepared anew (prepareAgain), whose count
			// started at 0.
			t.add(cReprepares, int64(p))
		}
		t.reprep = p
	}
}

// count counts a call of s on t that started at start, as it returns.
func (s *stmt) count(t *tracker, start, waited, taken time.Duration, returned, changed int64, failed bool) {
	end := clock()
	s.countWork(t)
	t.add(cCalls, 1)
	if failed {
		t.add(cErrors, 1)
	}
	t.add(cRowsReturned, returned)
	t.add(cRowsChanged, changed)
	d := end - start
	t.add(cTime, int64(d))
	if int64(d) > t.n[cMaxTime].Load() {
		t.n[cMaxTime].Store(int64(d))
	}
	t.add(cLockWait, int64(waited))
	if taken != 0 {
		t.add(cBatch, int64(end-taken))
	}
}

// execTracked is exec counted for TrackSQL: every Exec, of a kept write, of
// each statement of an Exec of several, and of a *sql.Stmt, goes through
// it. A merged write counts its wait in the queue and the time of the batch
// that ran it here, and the connection that ran it counts SQLite's work
// (runOne).
func (s *stmt) execTracked(ctx context.Context, args []driver.NamedValue) (*result, error) {
	c := s.c
	start := clock()
	t := s.arm()
	c.tracking, c.waited, c.taken = true, 0, 0
	r, err := s.exec(ctx, args)
	waited, taken := c.waited, c.taken
	c.tracking, c.waited, c.taken = false, 0, 0
	if t != nil {
		var changed int64
		if r != nil {
			changed = r.n
		}
		s.count(t, start, waited, taken, 0, changed, err != nil)
	}
	return r, err
}

// queryTracked is conn.QueryContext counted for TrackSQL, from before the
// statement is found kept or prepared.
func (c *conn) queryTracked(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	start := clock()
	defer c.unmark()
	if err := c.checkReplication(); err != nil {
		return nil, c.noteErr(err)
	}
	st, err := c.queryStmt(ctx, query)
	if err != nil {
		if c.gate != nil {
			// Not known to be a read: it committed nothing (gate.go).
			c.beginCall()
			err = c.endCall(ctx, err)
		}
		return nil, c.noteErr(err)
	}
	if c.gate != nil && !st.s.CannotCommit() {
		c.beginCall()
	}
	r, err := st.queryCounted(ctx, start, args)
	if c.call.on {
		r, err = c.endQuery(ctx, r, err)
	}
	if err != nil {
		if st.kept != "" {
			c.dropQuery(st)
		} else {
			st.Close()
		}
		return nil, c.noteErr(err)
	}
	return r, nil
}

// queryTracked is stmt.QueryContext counted for TrackSQL.
func (s *stmt) queryTracked(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := clock()
	defer s.c.unmark()
	if err := s.c.checkReplication(); err != nil {
		return nil, s.c.noteErr(err)
	}
	if s.c.gate != nil && (s.s == nil || !s.s.CannotCommit()) {
		s.c.beginCall()
	}
	r, err := s.queryCounted(ctx, start, args)
	if s.c.call.on {
		r, err = s.c.endQuery(ctx, r, err)
	}
	if err != nil {
		return nil, s.c.noteErr(err)
	}
	return r, nil
}

// queryCounted runs query, and has its rows count the call until they
// close (rows.closeTracked). A query that fails is counted here.
func (s *stmt) queryCounted(ctx context.Context, start time.Duration, args []driver.NamedValue) (*rows, error) {
	c := s.c
	t := s.arm()
	var changes int64
	if t != nil && !s.readOnly {
		changes = c.c.TotalChanges()
	}
	c.waited = 0
	r, err := s.query(ctx, args)
	waited := c.waited
	c.waited = 0
	if t == nil {
		return r, err
	}
	if err != nil {
		s.count(t, start, waited, 0, 0, 0, true)
		return nil, err
	}
	t.q = queryCall{start: start, waited: waited, changes: changes}
	r.t = t
	return r, nil
}

// closeTracked is the rest of rows.Close for the rows of a counted query,
// after the reset gave err, which counts the call before the statement may
// be finalized. The rows a write changed (INSERT ... RETURNING), which
// SQLite counts as the statement ends, are read before the write lock goes
// back: giving it back may run the writes that queued meanwhile as a batch
// on this connection. The time ends after, as for a write that gives the
// lock back. The rest is as in Close.
func (r *rows) closeTracked(err error) error {
	s, t := r.s, r.t
	r.t = nil
	q := t.q
	var changed int64
	// A write that changed no row (CREATE TABLE) leaves the count of the
	// statement before it in changes().
	if !s.readOnly && !s.c.c.Broken() && s.c.c.TotalChanges() != q.changes {
		changed = s.c.c.Changes()
	}
	s.c.endWrite()
	s.count(t, q.start, q.waited, 0, q.rows, changed, q.failed || err != nil && !r.done)
	if s.once {
		if ferr := s.Close(); err == nil {
			err = ferr
		}
	} else if s.kept != "" {
		if kerr := s.c.keepQuery(s, err); err == nil {
			err = kerr
		}
	}
	if r.done {
		return nil
	}
	return s.c.noteErr(err)
}
