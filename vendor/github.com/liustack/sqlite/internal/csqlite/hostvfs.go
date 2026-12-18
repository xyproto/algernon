// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"crypto/rand"
	"time"

	"github.com/liustack/sqlite/internal/vfs"
)

// The VFS callbacks of engine/os.c. Each turns the words of the C into Go
// values and calls internal/vfs. An int of the C arrives in a word whose
// upper bits are not set: int32 cuts it.

var files table[vfs.File]

func i32(w uintptr) int { return int(int32(w)) }

// testFiles, set by a test only, changes what the VFS does with the files of
// SQLite. TestFuzzData keeps them in one directory (path maps each name) and
// smaller than maxSize bytes, as fuzzcheck's VFS does: a write or a truncate
// that would reach it is SQLITE_FULL.
var testFiles struct {
	path    func(string) string
	maxSize int64
}

// fileName is the file name at a, as the VFS takes it.
func fileName(a uintptr) string {
	name := cstring(a)
	if testFiles.path != nil && name != "" {
		name = testFiles.path(name)
	}
	return name
}

// tooLarge says a file of size bytes is past testFiles.maxSize.
func tooLarge(size int64) bool { return testFiles.maxSize > 0 && size >= testFiles.maxSize }

func rc(r int) uintptr { return uintptr(int32(r)) }

func putInt(p uintptr, v int) { *(*int32)(at(p)) = int32(v) }

// host_open opens a file. a is engine/host.h's struct host_open_args.
func host_open(sp, name, flags, a uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	allow := allowOf(sp)
	if err := vfs.CheckOpen(fileName(name), i32(flags), allow); err != nil {
		openRefused(sp, err)
		return sqliteCantOpen
	}
	f, out, r := vfs.OpenWith(fileName(name), i32(flags), vfs.OpenOptions{
		ModeOf:      cstring(*(*uintptr)(at(a))),
		ReadOnlyShm: *(*int32)(at(a + 16)) != 0,
		Allow:       allow,
	})
	if r != sqliteOK {
		return rc(r)
	}
	h := files.add(f)
	fileOpened(sp, h)
	*(*int64)(at(a + 8)) = int64(h)
	putInt(a+20, out)
	putInt(a+24, f.DeviceCharacteristics())
	return sqliteOK
}

func host_delete(sp, name, syncDir uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	return rc(vfs.Delete(fileName(name), i32(syncDir) != 0))
}

func host_access(sp, name, flags, res uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	ok, r := vfs.Access(fileName(name), i32(flags))
	v := 0
	if ok {
		v = 1
	}
	putInt(res, v)
	return rc(r)
}

func host_full_pathname(sp, name, n, out uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	p, r := vfs.FullPathname(fileName(name))
	if r != vfs.OK && r != vfs.OKSymlink {
		return rc(r)
	}
	if len(p)+1 > i32(n) {
		return sqliteCantOpen
	}
	b := bytesAt(out, len(p)+1)
	copy(b, p)
	b[len(p)] = 0
	return rc(r)
}

func host_randomness(sp, out, n uintptr) {
	defer failQuiet(sp)
	rand.Read(bytesAt(out, i32(n)))
}

// host_sleep is the xSleep of the VFS. SQLite calls it only as it tries
// again to start a read of the WAL (walTryBeginRead): the busy handler is
// the host's (host_busy), and the driver calls no sqlite3_sleep. The
// connection sleeps as it set (Conn.SetSleep), or as asked.
func host_sleep(sp, us uintptr) {
	defer failQuiet(sp)
	d := time.Duration(i32(us)) * time.Microsecond
	if v, ok := stacks.Load(stackBase(sp)); ok {
		if st := v.(*stack); st.sleep != nil {
			var reserve func() bool
			if st.writesMain {
				reserve = st.reserveWrite
			}
			st.sleep(d, reserve)
			return
		}
	}
	time.Sleep(d)
}

// SleepFunc sleeps for d, as SQLite asks between two tries to start a read
// of the WAL, and may end the sleep early once reserve, called as often as
// it likes, took WAL_WRITE_LOCK of the database for the connection
// (vfs.File.ReserveWriteLock): the next try then starts the read. reserve is
// nil when the read is not known to be one SQLite writes after: in the step
// of a statement that writes the main database, or of BEGIN IMMEDIATE or
// EXCLUSIVE, it is (Stmt.Step). Otherwise SQLite would not take the lock,
// and it would keep the other writers out with nothing written. A lock
// reserved goes, when SQLite did not take it, as the step returns. It runs
// on the goroutine that called SQLite, inside the call.
type SleepFunc func(d time.Duration, reserve func() bool)

// reserveWrite reserves WAL_WRITE_LOCK of the database of the connection,
// and reports whether it did. SQLite does not say which database it tries
// to read: with another one attached, it may be that one, whose wal-index
// another process is still setting up, and the reserve of main would keep
// the writers of main out for a read of another file. So a connection with
// a database attached reserves nothing, as one whose database has no
// wal-index yet (vfs.File.ReserveWriteLock).
func (st *stack) reserveWrite() bool {
	f := st.reservable()
	if f == nil || !f.ReserveWriteLock() {
		return false
	}
	st.reserved = f
	return true
}

// reservable is the database whose WAL_WRITE_LOCK reserveWrite would try
// for, nil when it could never take it, whatever other connections hold:
// the connection has another database attached or none, or its database
// has no wal-index, as in a rollback journal, or holds the lock already
// (vfs.File.CanReserveWriteLock).
func (st *stack) reservable() *vfs.File {
	var f *vfs.File
	for _, h := range st.open {
		if g := files.get(h); g.IsDatabase() {
			if f != nil {
				return nil
			}
			f = g
		}
	}
	if f == nil || !f.CanReserveWriteLock() {
		return nil
	}
	return f
}

// busyDelays are the times SQLite's own busy handler sleeps, in
// milliseconds: the first, the second and so on, and the last one from then
// on.
var busyDelays = [...]time.Duration{1, 2, 5, 10, 15, 20, 25, 25, 25, 50, 50, 100}

// BusyFunc waits when a connection finds a file locked, and returns for the
// lock to be tried again. sleep is how long SQLite's own handler would
// sleep now: it waits no longer, and less when it knows the lock is gone.
// late says the connection has waited half its busy timeout. A token on
// interrupted ends the wait. again is false to give up: the connection gets
// SQLITE_BUSY. polled says it slept less than sleep for a lock it cannot
// know the end of, as one another process holds, and looks again soon: the
// busy timeout then counts the time on the clock (host_busy).
//
// reserve is as for a SleepFunc: it takes WAL_WRITE_LOCK of the database
// for the connection, and reports whether it did. It is nil outside the
// step of a statement that writes main, where it could never take the lock
// (a rollback journal, a database attached, the lock held already:
// reservable), and in the wait after a try that held a lock reserved and
// still found a file locked: that lock was not what kept it out. A wait
// with no reserve looks again as soon as it did before.
//
// SQLite gives up the read it started as it asks the busy handler, so with
// the lock reserved its next try starts a read that no process can make
// old, and writes. Without it, a try that started its read before another
// process committed finds the lock free only once that commit made its
// read old, and fails then too. SQLite built with
// SQLITE_ENABLE_SETLK_TIMEOUT takes the lock before the read for the same
// reason (btreeBeginTrans).
type BusyFunc func(sleep time.Duration, late bool, interrupted <-chan struct{}, reserve func() bool) (again, polled bool)

// host_busy is the busy handler of the connection on the stack of sp
// (goBusy in engine/os.c): it waits and gives 1 for the lock to be tried
// again, or 0 when the waits since the first of this row have taken the
// busy timeout, ms.
//
// A wait counts as SQLite's own handler counts: the sleep it asked for, not
// the time it took. A goroutine that woke late, as with every core busy,
// does not give up after fewer tries than SQLite would. A wait that ended
// early counts the time it took.
//
// A wait that polled counts the time on the clock instead, the try of the
// lock after the wait before it too. Its tries come each millisecond, and
// what they take beside the sleeps would otherwise let the wait last
// several times its busy timeout: on windows a try for SQLite's SHARED lock
// sleeps 2 ms while another process commits, and a goroutine back from a
// lock call can wait for a core.
func host_busy(sp, ms, count uintptr) (ret uintptr) {
	defer failWith(sp, &ret, 0)
	v, ok := stacks.Load(stackBase(sp))
	if !ok {
		return 0
	}
	st := v.(*stack)
	// SQLite waits for a lock after the read it started with a write lock
	// a sleep or a wait reserved, and has not taken that lock: the
	// connection holds none while it waits on another, which could be
	// waiting for it.
	held := st.dropReserved()
	start := time.Now()
	n := int(i32(count))
	if n <= 0 {
		n, st.busyWaited = 0, 0
	} else if st.busyPolled {
		st.busyWaited += start.Sub(st.busyEnd)
	}
	st.busyPolled = false
	timeout := time.Duration(i32(ms)) * time.Millisecond
	left := timeout - st.busyWaited
	if left <= 0 {
		return 0
	}
	sleep := min(busyDelays[min(n, len(busyDelays)-1)]*time.Millisecond, left)
	polled := false
	if st.busy != nil {
		var again bool
		var reserve func() bool
		if st.writesMain && !held && st.reservable() != nil {
			reserve = st.reserveWrite
		}
		if again, polled = st.busy(sleep, left <= timeout/2, st.interrupted, reserve); !again {
			return 0
		}
	} else {
		t := time.NewTimer(sleep)
		select {
		case <-t.C:
		case <-st.interrupted:
			t.Stop()
		}
	}
	end := time.Now()
	if polled {
		st.busyWaited += end.Sub(start)
	} else {
		st.busyWaited += min(end.Sub(start), sleep)
	}
	st.busyPolled, st.busyEnd = polled, end
	return 1
}

// testNowMs, set by a test only, is the time host_now_ms gives in place of
// the clock's: TestDiffC runs the engine at the time its C side runs at.
var testNowMs int64

func host_now_ms(sp uintptr) uintptr {
	if testNowMs != 0 {
		return uintptr(testNowMs)
	}
	return uintptr(time.Now().UnixMilli())
}

// host_localtime writes the fields of struct tm for Unix time t in
// time.Local (engine/host.h).
func host_localtime(sp, t, out uintptr) {
	defer failQuiet(sp)
	lt := time.Unix(int64(t), 0).In(time.Local)
	isDST := 0
	if lt.IsDST() {
		isDST = 1
	}
	for i, v := range [9]int{lt.Second(), lt.Minute(), lt.Hour(), lt.Day(), int(lt.Month()) - 1,
		lt.Year() - 1900, int(lt.Weekday()), lt.YearDay() - 1, isDST} {
		putInt(out+uintptr(4*i), v)
	}
}

func host_close(sp, f uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	file := files.get(f)
	held, keeps := file.Holds(), file.KeepsOut()
	r := file.Close()
	noteLock(sp, held, keeps, false, false)
	files.remove(f)
	fileClosed(sp, f)
	return rc(r)
}

func host_read(sp, f, buf, n, off uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	return rc(files.get(f).ReadAt(bytesAt(buf, i32(n)), int64(off)))
}

func host_write(sp, f, buf, n, off uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	if tooLarge(int64(off) + int64(i32(n))) {
		return sqliteFull
	}
	return rc(files.get(f).WriteAt(bytesAt(buf, i32(n)), int64(off)))
}

func host_truncate(sp, f, size uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	if tooLarge(int64(size)) {
		return sqliteFull
	}
	return rc(files.get(f).Truncate(int64(size)))
}

func host_sync(sp, f, flags uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	return rc(files.get(f).Sync(i32(flags)))
}

func host_file_size(sp, f, size uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	s, r := files.get(f).Size()
	*(*int64)(at(size)) = s
	return rc(r)
}

func host_lock(sp, f, level uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	file := files.get(f)
	held, keeps := file.Holds(), file.KeepsOut()
	r := file.Lock(i32(level))
	if r == sqliteCantOpen {
		if err := file.Refused(); err != nil {
			openRefused(sp, err)
		}
	}
	// Also when it failed: a File refused EXCLUSIVE keeps PENDING.
	noteLock(sp, held, keeps, file.Holds(), file.KeepsOut())
	return rc(r)
}

func host_unlock(sp, f, level uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	file := files.get(f)
	held, keeps := file.Holds(), file.KeepsOut()
	r := file.Unlock(i32(level))
	noteLock(sp, held, keeps, file.Holds(), file.KeepsOut())
	return rc(r)
}

// LockNote is told when a file of a connection starts (1) or stops (-1)
// holding a lock: held is for SHARED or more, which keeps a commit without a
// WAL out, and keeps for PENDING or more, which keeps every other connection
// out. One of the two is not 0.
type LockNote func(held, keeps int)

// noteLock tells the connection on the stack of sp what a call changed of
// the locks one of its files holds, when it changed any.
func noteLock(sp uintptr, held, keeps, heldNow, keepsNow bool) {
	if held == heldNow && keeps == keepsNow {
		return
	}
	v, ok := stacks.Load(stackBase(sp))
	if !ok {
		return
	}
	if note := v.(*stack).lockNote; note != nil {
		note(delta(held, heldNow), delta(keeps, keepsNow))
	}
}

func delta(was, now bool) int {
	switch {
	case was == now:
		return 0
	case now:
		return 1
	}
	return -1
}

func host_check_reserved_lock(sp, f, res uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	ok, r := files.get(f).CheckReservedLock()
	v := 0
	if ok {
		v = 1
	}
	putInt(res, v)
	return rc(r)
}

func host_lock_state(sp, f uintptr) (ret uintptr) {
	defer failWith(sp, &ret, 0)
	return rc(files.get(f).LockState())
}

func host_size_hint(sp, f, size uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	if tooLarge(int64(size)) {
		return sqliteFull
	}
	return rc(files.get(f).SizeHint(int64(size)))
}

func host_chunk_size(sp, f, n uintptr) {
	defer failQuiet(sp)
	files.get(f).SetChunkSize(i32(n))
}

func host_has_moved(sp, f uintptr) (ret uintptr) {
	defer failWith(sp, &ret, 0)
	if files.get(f).HasMoved() {
		return 1
	}
	return 0
}

func host_shm_map(sp, f, region, size, extend, p uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	a, r := files.get(f).ShmMap(i32(region), i32(size), i32(extend) != 0)
	*(*uintptr)(at(p)) = a
	return rc(r)
}

func host_shm_lock(sp, f, offset, n, flags uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	return rc(files.get(f).ShmLock(i32(offset), i32(n), i32(flags)))
}

func host_shm_barrier(sp uintptr) {
	defer failQuiet(sp)
	vfs.ShmBarrier()
}

func host_shm_unmap(sp, f, del uintptr) (ret uintptr) {
	defer failWith(sp, &ret, sqliteIOErr)
	return rc(files.get(f).ShmUnmap(i32(del) != 0))
}

const sqliteCantOpen = 14

// stepped ends the step of a statement that writes the main database: its
// sleeps reserve no more, and a lock one of them reserved that SQLite did
// not take goes now, when the statement failed before it wrote. It runs no
// C.
func (st *stack) stepped() {
	st.writesMain = false
	st.dropReserved()
}

// dropReserved lets go of the write lock a sleep or a busy wait reserved,
// when SQLite did not take it, and reports whether there was one. A lock
// SQLite took is its own, and stays.
func (st *stack) dropReserved() bool {
	f := st.reserved
	if f == nil {
		return false
	}
	st.reserved = nil
	f.DropReservedWriteLock()
	return true
}
