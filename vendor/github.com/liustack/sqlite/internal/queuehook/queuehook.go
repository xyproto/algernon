// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package queuehook gives the queue (package queue) what it needs of the
// driver and the driver does not offer its users. Package sqlite fills it in
// as it is initialized.
package queuehook

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Wake, given as the last argument of a statement, is not bound: it tells
// the driver that what the statement writes is something a queue waits
// for. The Signal of the file fires when the write the statement is part of
// ends: the statement itself in autocommit mode, also when group commit ran
// it on another connection, or its transaction.
type Wake struct{}

// Signal tells that a write that carried Wake ended in this process, on one
// database file: a hint to look at the file again. The driver fires it as
// the connection that ran the write gives the file's write lock back, after
// what it committed can be read. It also fires when that write failed or
// was rolled back, and the queue fires it itself, so it tells more often
// than there is something new.
//
// Commits it cannot see as they end, of another process or to the file as a
// database attached to another, fire it within about 100ms while someone
// watches (Watch): the driver then looks for them each 100ms. Whoever
// waits with no one watching still has to look again now and then.
//
// A file keeps its Signal, whatever connections to it open and close, while
// a queue holds the Signal or a connection to the file is open. Once neither
// is the case the driver lets go of it, and the file gets a new one when a
// queue next asks.
type Signal struct {
	n       atomic.Uint64
	waiting atomic.Bool
	ch      atomic.Pointer[chan struct{}]
	// tables are the tables of the queues of the file (AddTable), nil for
	// none. A new list replaces the old one under mu.
	tables atomic.Pointer[[]string]
	mu     sync.Mutex
	// watchers counts those that watch (Watch), and look is what the
	// driver runs as the first of them starts (SetLook).
	watchers atomic.Int32
	look     atomic.Pointer[func()]
	// ticks is told of each look of the driver, for a test (SetTicks).
	ticks atomic.Pointer[Ticks]
}

// A Tick is one look of the driver for the commits Watch speaks of, run by
// a timer due each 100ms.
type Tick struct {
	// Due is when the timer of the look was due, as read just after it was
	// set: no earlier than it was due. It is zero when the timer was set
	// before the Ticks were.
	Due time.Time
	// Ran is when the look began, once Before returned.
	Ran time.Time
	// Fired says the look fired the Signal.
	Fired bool
}

// Ticks is told of the looks of the driver on the file of a Signal, for a
// test that bounds how long a commit of another process takes to fire it:
// the timer of a look can run late while the process runs (a timer waits
// for its P, golang/go#45632), and the test then knows by how much.
type Ticks struct {
	// Before, when not nil, runs as a look begins, before Ran is read: a
	// test makes a look late with it.
	Before func()
	// Done is told of each look that ran, as it ends, in the order they
	// ran. A look that finds no one watching is not told of.
	Done func(Tick)
}

// SetTicks has the driver tell t of each look it runs, from its next
// look on, nil for none. A Ticks is set once: each call gives a new one.
func (s *Signal) SetTicks(t *Ticks) { s.ticks.Store(t) }

// Ticks is what SetTicks set, nil for none. The driver loads it once for
// each look, and does nothing more for the test while it is nil.
func (s *Signal) Ticks() *Ticks { return s.ticks.Load() }

// Queues holds the queues opened through one connector of the driver, one
// sql.DB, all on its main database file. sqlite.Stats lists them while that
// sql.DB has a connection to the file: a queue goes with its database.
type Queues struct {
	// OnClose makes the close of the sql.DB run f and wait for it, until
	// remove. ok is false, and f never runs, once it is closed. The driver
	// sets it before the first Of.
	OnClose func(f func() error) (remove func(), ok bool)

	mu   sync.Mutex
	list []*Queue // sorted by table and then name
}

// A Queue is a queue of a Queues. Its rounds of cleanup give it the messages
// they count (Count), and the driver reports the last count in sqlite.Stats.
type Queue struct {
	Table, Name string
	// Path is the database file of the queue, as the driver first opened
	// it.
	Path string
	// OnClose is that of the Queues.
	OnClose func(f func() error) (remove func(), ok bool)
	counted atomic.Pointer[Counted]
}

// Counted is how the messages of each subscription of a queue stood when a
// round of cleanup counted them, at At.
type Counted struct {
	At   time.Time
	Subs []Backlog
}

// Backlog is how the messages of a subscription stand, as queue.SubStats
// has it.
type Backlog struct {
	Sub                          string
	Waiting, Delayed, Held, Dead int
	OldestWait                   time.Duration
}

// Of gives the Queue of the queue name in table, of the database file path,
// made the first time it is asked for. SQLite does not tell apart the names of tables in other cases
// of ASCII letters, and neither does Of: the table keeps the name it was
// first given.
func (r *Queues) Of(table, name, path string) *Queue {
	r.mu.Lock()
	defer r.mu.Unlock()
	i, found := slices.BinarySearchFunc(r.list, [2]string{table, name}, compareQueue)
	if found {
		return r.list[i]
	}
	q := &Queue{Table: table, Name: name, Path: path, OnClose: r.OnClose}
	r.list = slices.Insert(r.list, i, q)
	return q
}

// compareQueue orders the queues by table, in any case of ASCII letters, and
// then by name.
func compareQueue(q *Queue, key [2]string) int {
	if c := strings.Compare(strings.ToLower(q.Table), strings.ToLower(key[0])); c != 0 {
		return c
	}
	return strings.Compare(q.Name, key[1])
}

// All gives the queues, sorted by table and then name.
func (r *Queues) All() []*Queue {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.list)
}

// CompareQueues orders queues as All does: by table, in any case of ASCII
// letters, and then by name.
func CompareQueues(a, b *Queue) int { return compareQueue(a, [2]string{b.Table, b.Name}) }

// Count records how the messages of the queue stood at at: subs, which the
// Queue keeps.
func (q *Queue) Count(at time.Time, subs []Backlog) {
	q.counted.Store(&Counted{At: at, Subs: subs})
}

// Counted is what the last Count recorded, nil before the first.
func (q *Queue) Counted() *Counted { return q.counted.Load() }

// Wait gives the count of the signal and a channel that is closed when it
// next fires. Whoever reads the file after Wait and finds nothing can sleep
// on the channel: a write that ended after Wait closes it. The channel may
// be closed already, when a Fire ran beside the Wait: then the count is the
// one after that Fire.
func (s *Signal) Wait() (n uint64, fired <-chan struct{}) {
	ch := s.ch.Load()
	for ch == nil {
		c := make(chan struct{})
		s.ch.CompareAndSwap(nil, &c)
		ch = s.ch.Load()
	}
	// The channel is read before waiting is set, and the count after: a
	// Fire that does not see waiting set moved the count before this reads
	// it, and one that sees it closes this channel or a later one, which
	// it puts in place only after it cleared waiting.
	s.waiting.Store(true)
	return s.n.Load(), *ch
}

// Fire wakes those that wait. It takes no lock and does not block: the
// driver calls it with the write lock of the file in its hands.
func (s *Signal) Fire() {
	s.n.Add(1)
	if !s.waiting.Load() {
		return
	}
	s.waiting.Store(false)
	next := make(chan struct{})
	if old := s.ch.Swap(&next); old != nil {
		close(*old)
	}
}

// Watch says that the caller sleeps on a channel of Wait, until it calls
// done, once. While anyone watches, the driver looks each 100ms for commits
// that do not fire the Signal as they end: of another process, or to the
// file as a database attached to another. It fires the Signal when it finds
// one, or cannot tell, and also for a few commits that wrote nothing new: a
// checkpoint that starts the WAL over, a write of this process (fired
// already), and the first look after the driver opened the file again.
// With no one watching it looks at nothing. A commit made while no one
// watched fires the Signal at the next look.
func (s *Signal) Watch() (done func()) {
	if s.watchers.Add(1) == 1 {
		if f := s.look.Load(); f != nil {
			(*f)()
		}
	}
	var once sync.Once
	return func() { once.Do(func() { s.watchers.Add(-1) }) }
}

// Watched says someone watches (Watch).
func (s *Signal) Watched() bool { return s.watchers.Load() > 0 }

// SetLook makes the driver's look run as the first watcher starts, and
// right away when someone watches already. It replaces old, and does
// nothing when the look is no longer old: nil for none.
func (s *Signal) SetLook(old, look *func()) {
	if !s.look.CompareAndSwap(old, look) {
		return
	}
	// The look is put in place before the watchers are read, and Watch
	// counts before it reads the look: one of the two sees the other.
	if look != nil && s.Watched() {
		(*look)()
	}
}

// Of gives the Signal of the main database file of a connection of the
// driver, as sql.Conn.Raw hands it over. It fails for anything else, for a
// database that has no file, with ErrRuled under its error for a
// connection with an authorizer of the program (sqlite.WithAuthorizer), and
// with ErrTriggerDepth under it for one whose triggers may not fire
// triggers 2 deep.
var Of func(driverConn any) (*Signal, error)

// ErrRuled is under the error of Of for a connection with an authorizer of
// the program, which the SQL of a queue would meet.
var ErrRuled = errors.New("a queue needs a *sql.DB without an authorizer (WithAuthorizer): give it the program's own *sql.DB of the file")

// ErrTriggerDepth is under the error of Of for a connection whose triggers
// may not fire triggers 2 deep (sqlite.WithLimit with LimitTriggerDepth
// below 2): the triggers of a queue do, and SQLite would fail each result
// of a handler there.
var ErrTriggerDepth = errors.New("a queue needs a *sql.DB whose triggers may fire triggers 2 deep (WithLimit(LimitTriggerDepth, n) with n of 2 or more): give it the program's own *sql.DB of the file")

// Register gives the Queue of the queue name in table, of the main database
// file of a connection of the driver, as sql.Conn.Raw hands it over: in the
// Queues of the connector of the connection (Queues.Of). It also lists table
// on the Signal of the file (Signal.AddTable).
var Register func(driverConn any, table, name string) (*Queue, error)

// noInterrupt is the key of the mark of NoInterrupt.
type noInterrupt struct{}

// NoInterrupt gives ctx with a mark that tells the driver not to interrupt
// a statement run with it once the statement started. ctx still ends the
// wait for a connection of the pool, for the write lock, and for the turn
// of the statement in a batch of group commit: a statement whose ctx ended
// before it started does not run, and its caller gets the error of ctx.
// Once it started, it runs to its end, and its caller gets what it did.
//
// An interrupt of a statement in a batch would roll back the whole batch,
// the writes of other callers with it. A statement of the queue is short,
// unless it calls a Go function of the program that does not return.
//
// database/sql still closes the rows of a query once ctx ends, and rolls
// back a transaction begun with it.
func NoInterrupt(ctx context.Context) context.Context {
	return context.WithValue(ctx, noInterrupt{}, true)
}

// Uninterrupted says ctx has the mark of NoInterrupt.
func Uninterrupted(ctx context.Context) bool {
	return ctx.Value(noInterrupt{}) != nil
}

// consumes are the Consumes that run in this process, in the order they
// started.
var consumes struct {
	sync.Mutex
	list []*consume
}

type consume struct {
	q     *Queue
	state func() ConsumeState
}

// ConsumeState is how a Consume of a queue stands now.
type ConsumeState struct {
	// Path, Table and Queue are the database file, the table and the name
	// of the queue, filled in by Consumes.
	Path, Table, Queue string
	// Sub is its subscription, and Dead says it hands out dead messages.
	Sub  string
	Dead bool
	// Workers is how many workers it has, and Stuck how many of them are
	// held by a handler that ran past MaxRun and did not return since.
	Workers, Stuck int
	// LastError is the last error of the database it met, nil before the
	// first, LastErrorAt when it came, and Errors how many it met.
	LastError   error
	LastErrorAt time.Time
	Errors      int64
}

// Consuming adds a Consume of the queue, which state tells how it stands,
// and gives the func that removes it once it returns. It is listed apart
// from the files and their connections, so that sqlite.Stats shows it also
// while its database fails and its file has no connection open. state is
// called with no lock of this package held.
func (q *Queue) Consuming(state func() ConsumeState) (remove func()) {
	c := &consume{q: q, state: state}
	consumes.Lock()
	consumes.list = append(consumes.list, c)
	consumes.Unlock()
	return func() {
		consumes.Lock()
		consumes.list = slices.DeleteFunc(consumes.list, func(o *consume) bool { return o == c })
		consumes.Unlock()
	}
}

// Consumes gives how each Consume that runs in this process stands, in the
// order they started.
func Consumes() []ConsumeState {
	consumes.Lock()
	list := slices.Clone(consumes.list)
	consumes.Unlock()
	out := make([]ConsumeState, len(list))
	for i, c := range list {
		s := c.state()
		s.Path, s.Table, s.Queue = c.q.Path, c.q.Table, c.q.Name
		out[i] = s
	}
	return out
}

// AddTable lists table, of the main database, as the table of a queue of
// the file. The driver fires the Signal as a write that inserts into it
// ends, as for a write with Wake: an INSERT of the program, or one in the
// body of a trigger. It says whether table was not listed yet.
func (s *Signal) AddTable(table string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []string
	if l := s.tables.Load(); l != nil {
		if slices.ContainsFunc(*l, func(t string) bool { return sameTable(t, table) }) {
			return false
		}
		list = slices.Clone(*l)
	}
	list = append(list, table)
	s.tables.Store(&list)
	return true
}

// HasTables says AddTable listed a table.
func (s *Signal) HasTables() bool { return s.tables.Load() != nil }

// HasTable says AddTable listed table, in any case of ASCII letters, as
// SQLite tells names of tables apart.
func (s *Signal) HasTable(table string) bool {
	l := s.tables.Load()
	return l != nil && slices.ContainsFunc(*l, func(t string) bool { return sameTable(t, table) })
}

// sameTable says a and b name one table: they are equal but for the case of
// ASCII letters.
func sameTable(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
