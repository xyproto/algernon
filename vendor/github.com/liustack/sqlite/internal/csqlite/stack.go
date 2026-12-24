// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/liustack/sqlite/internal/vfs"
)

// The shadow stack holds what the C keeps in memory on its stack: locals
// whose address is taken, and variable arguments. The generated code finds
// the base of its region by clearing the low bits of the shadow pointer, so
// the region is aligned to its size. It is mmap memory, which the Go garbage
// collector neither scans nor moves.
const (
	stackSize = 1 << shadowSizeLog2
	// stackHeader is the start of the region the host keeps: the poll
	// counter is inside it. The C stack starts after it.
	stackHeader = 4096
	// classifyOffset is the struct goClassifyWord of the header (engine/os.c):
	// the int goClassify writes the kind of a statement to as it is
	// prepared, the int that says the connection merges (SetMerging), then
	// the connection, the int that says it refuses the PRAGMAs a
	// replicated database must not run (SetGuard), then the ints of the
	// authorizer of the program (authorize.go), and those of the tables of
	// queues (wake.go).
	classifyOffset = 64
	classifySize   = 40
	// rollbackOffset is the word go_count_rollbacks (engine/os.c) counts
	// the rolled back transactions of the connection in.
	rollbackOffset = 128
	// effectsOffset is the int a call of a Go function that may have side
	// effects sets (markEffects), and SetMerging clears.
	effectsOffset = 136
	// arenaOffset is the byte with the arena the C of the stack takes its
	// memory from (malloc.go).
	arenaOffset = 144
	// pollInterval is how many ticks of the code run between two calls of
	// host_poll.
	pollInterval = 10000
)

// pageSize is the page of the operating system: 4 KiB on most machines, 16 KiB
// on darwin/arm64, and 4, 16 or 64 KiB on linux/arm64. Every mapping, trim and
// guard page is a whole number of them.
var pageSize = uintptr(os.Getpagesize())

func init() {
	if pageSize == 0 || pageSize&(pageSize-1) != 0 || stackSize%pageSize != 0 {
		panic("csqlite: the page size does not divide the shadow stack")
	}
	if pollCounterOffset+8 > stackHeader {
		panic("csqlite: the poll counter is outside the host's header")
	}
	if classifyOffset+classifySize > rollbackOffset || rollbackOffset+8 > effectsOffset || effectsOffset+4 > arenaOffset || arenaOffset+1 > pollCounterOffset {
		panic("csqlite: the words of the host's header meet")
	}
}

// A stack is the shadow-stack region of one connection. One goroutine at a
// time runs C on it. A guard page follows the region.
type stack struct {
	base uintptr
	// arena is the arena the C of the stack takes its memory from. The
	// header has a copy for malloc (arenaOffset).
	arena uint8
	// broken is set when a panic in a host callback left the C half way. Its
	// frames are gone and SQLite may hold locks, so no C runs on it again.
	broken atomic.Bool
	cause  atomic.Value // the first panic value, as a string
	// collatePanic is the panic of a Go collation during the call of C
	// running now, or "". Only the goroutine that runs the C touches it.
	collatePanic string
	// tokenizerErr is why the tokenizer failed during the call of C running
	// now, or "" (tokenizerFailed). Only the goroutine that runs the C
	// touches it.
	tokenizerErr string
	// merges and reads say that what runs now leaves nothing half done when
	// the tokenizer fails with a plain error: the connection runs the
	// statements of a batch, each in a savepoint the driver rolls back
	// (SetMerging), or the statement being stepped writes nothing. See
	// tokenizerFailure.
	merges, reads bool
	// db is the connection on the stack, for go_collate_failed.
	db uintptr
	// open holds the handles of the files SQLite opened for the connection
	// and has not closed, in the order it opened them. Only the goroutine
	// that runs the C touches it, and Close once no C runs.
	open []uintptr
	// busy is how the connection of the stack waits when it finds a file
	// locked (Conn.SetBusy), nil to sleep as SQLite's own handler does.
	// busyWaited is how much of its busy timeout the wait running now has
	// taken so far, busyPolled says its last sleep polled and busyEnd is
	// when that sleep ended (host_busy). Only the goroutine that runs the C
	// touches them.
	busy       BusyFunc
	busyWaited time.Duration
	busyPolled bool
	busyEnd    time.Time
	// lockNote is told when a file of the connection starts or stops
	// holding a lock (Conn.SetBusy). It runs on the goroutine that runs
	// the C.
	lockNote LockNote
	// refused is why vfs.OpenGuard refused the last open of a main database
	// of the connection, until the error of that open is made (errOf). Only
	// the goroutine that runs the C touches it.
	refused error
	// allow is what the files of the connection are opened with for
	// vfs.OpenGuard and vfs.LockGuard (OpenAllowed), nil for none.
	allow any
	// auth is the authorizer of the program (Conn.SetAuthorizer). authErr
	// is the error or panic of its last denial in the call that runs, nil
	// when that denial was a plain DENY, and authFunc says the denial was
	// of a function. The call takes them for its error (errOf) or drops
	// them as it succeeds: no call gets the error of another. Only the
	// goroutine that runs the C touches them.
	auth     Authorizer
	authErr  error
	authFunc bool
	// unasked says a statement of the driver's own runs (Conn.Synchronous):
	// the authorizer is not asked about it, and allows. Only the goroutine
	// that runs the C touches it.
	unasked bool
	// wake is the tables of the queues of the file of the connection
	// (SetWakeTables), nil for none.
	wake WakeTables
	// interrupted gets a token from Conn.Interrupt, which ends the sleep
	// of a wait for a lock. A token may be left from an interrupt with no
	// wait: it ends one sleep early, and the lock is tried once more.
	interrupted chan struct{}
	// sleep is how the connection sleeps when SQLite asks the VFS to
	// (Conn.SetSleep), nil to sleep as asked. writesMain says the step that
	// runs is of a statement that writes the main database (Stmt.Step):
	// only its sleeps may reserve. reserved is the File whose WAL_WRITE_LOCK
	// a sleep of that step reserved, nil for none (reserveWrite), until the
	// step returns (stepped). Only the goroutine that runs the C touches
	// them.
	sleep      SleepFunc
	writesMain bool
	reserved   *vfs.File
}

// stacks finds the stack of a shadow pointer, for a callback that must mark
// it or needs what it holds. It is read on the failure path and when a
// connection waits for a lock.
var stacks sync.Map // base -> *stack

// poison marks the stack of sp as broken after a panic in a host callback.
func poison(sp uintptr, cause any) {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		s := v.(*stack)
		s.cause.CompareAndSwap(nil, fmt.Sprint(cause))
		s.broken.Store(true)
	}
}

// fileOpened notes that SQLite opened the file of handle h for the
// connection on the stack of sp.
func fileOpened(sp, h uintptr) {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		s := v.(*stack)
		s.open = append(s.open, h)
	}
}

// openRefused notes that vfs.OpenGuard refused an open of the connection on
// the stack of sp for err, for the error of the call that opened (errOf).
func openRefused(sp uintptr, err error) {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		v.(*stack).refused = err
	}
}

// allowOf is what the files of the connection on the stack of sp are
// opened with for the guards of package vfs (OpenAllowed).
func allowOf(sp uintptr) any {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		return v.(*stack).allow
	}
	return nil
}

// fileClosed notes that SQLite closed the file of handle h.
func fileClosed(sp, h uintptr) {
	if v, ok := stacks.Load(stackBase(sp)); ok {
		s := v.(*stack)
		if i := slices.Index(s.open, h); i >= 0 {
			s.open = slices.Delete(s.open, i, i+1)
		}
	}
}

// closeFiles closes the files SQLite left open for a broken connection,
// last opened first, as its xClose would: each gives back its locks, those
// of the shared memory too, and leaves the shared memory and the file's
// locks to the other connections. The connection's SQLite runs no more, so
// for the other connections of the file it is as if its process had died,
// which SQLite recovers from: what it had not committed is past the end of
// the WAL, or in a journal the next connection rolls back. No C runs.
func (s *stack) closeFiles() {
	for i := len(s.open) - 1; i >= 0; i-- {
		s.closeFile(s.open[i])
	}
	s.open = nil
}

// closeFile closes the file of handle h. A panic there, after the one that
// broke the connection, is not let out of Close.
func (s *stack) closeFile(h uintptr) {
	defer func() { recover() }()
	f := files.get(h)
	held, keeps := f.Holds(), f.KeepsOut()
	f.Close()
	noteLock(s.base, held, keeps, false, false)
	files.remove(h)
}

// stackLayout is where the shadow stack goes in a mapping of 2*stackSize+page
// bytes at start (a multiple of page): base is the aligned region, and the
// guard page follows it, so end is the end of what is kept. start, base and end
// are all multiples of page, so each trim is whole pages.
func stackLayout(start, page uintptr) (base, end uintptr) {
	base = (start + stackSize - 1) &^ (stackSize - 1)
	return base, base + stackSize + page
}

// roundUp rounds n up to a multiple of page (a power of two).
func roundUp(n, page uintptr) uintptr { return (n + page - 1) &^ (page - 1) }

func newStack() (*stack, error) {
	base, err := mapStack()
	if err != nil {
		return nil, fmt.Errorf("csqlite: map a shadow stack: %w", err)
	}
	s := &stack{base: base, interrupted: make(chan struct{}, 1)}
	stacks.Store(base, s)
	*s.pollCounter() = pollInterval
	s.arena = takeArena()
	*(*uint8)(at(base + arenaOffset)) = s.arena
	return s, nil
}

// sp is the shadow pointer a call into the C starts with.
func (s *stack) sp() uintptr { return s.base + stackHeader }

func (s *stack) pollCounter() *int64 { return (*int64)(at(s.base + pollCounterOffset)) }

func (s *stack) free() error {
	dropArena(s.arena)
	stacks.Delete(s.base)
	unmapStack(s.base)
	s.base = 0
	return nil
}

// stackBase is the base of the region a shadow pointer is in.
func stackBase(sp uintptr) uintptr { return sp &^ (stackSize - 1) }

// host_poll runs when the code has ticked pollInterval times. Its stack
// check is where the Go runtime can stop the goroutine (for the garbage
// collector, or to run another one): a loop of the C would otherwise hold
// the whole process at a stop. It calls a function, so that it is not a
// leaf the compiler leaves without a stack check (the post-link check holds
// it to one).
func host_poll(sp uintptr) {
	resetPoll(sp)
}

//go:noinline
func resetPoll(sp uintptr) {
	*(*int64)(at(stackBase(sp) + pollCounterOffset)) = pollInterval
}

// host_trap stands for a trap instruction of the C: a check that failed, or
// the shadow stack run out.
func host_trap(sp uintptr) {
	poison(sp, "the C trapped")
	panic("csqlite: the C trapped")
}

// at makes a pointer of an address of C memory (mmap memory, not Go's).
func at(a uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&a)) }

// bytesAt is the n bytes of C memory at a.
func bytesAt(a uintptr, n int) []byte { return unsafe.Slice((*byte)(at(a)), n) }

// cstring is the NUL-terminated string at a, copied.
func cstring(a uintptr) string {
	if a == 0 {
		return ""
	}
	n := 0
	for *(*byte)(at(a + uintptr(n))) != 0 {
		n++
	}
	return string(bytesAt(a, n))
}

// markEffects notes on the connection of sp that a Go function that may have
// side effects ran (Conn.RanEffects).
func markEffects(sp uintptr) {
	*(*int32)(at(stackBase(sp) + effectsOffset)) = 1
}
