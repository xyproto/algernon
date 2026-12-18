// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build (linux || darwin) && (amd64 || arm64)

package vfs

import (
	"bytes"
	"encoding/binary"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// When a sync fails, Linux marks the pages it could not write clean: the
// page cache still shows them, a later sync succeeds, and once the kernel
// evicts them they read back as the disk holds them. Under
// synchronous=NORMAL the WAL is synced only by a checkpoint, so after its
// sync fails the next checkpoint would copy frames that may not be on disk
// into the database, and the database is damaged once they are evicted.
//
// So the first failed sync of a WAL stops it in the process: every File of
// the WAL then fails each read, write, truncate and sync, and no new File of
// it opens. The WAL is cut at the first byte written since its last good
// sync, which drops the frames that may not be on disk, from the page cache
// too. Under synchronous=FULL a failed commit never made its frames part of
// the WAL, and the cut drops only them.
//
// The WAL index in the -shm, which every process with the database open
// shares, still counts the frames cut: a process that went on with it would
// write past the cut and read the gap as pages of zeros. So the cut is made
// only while this process holds the DMS lock of the -shm for writing, which
// it gets when no other process has the -shm open (see lockDMS). It keeps
// that lock as long as it has the -shm open, so a process that opens the
// database meanwhile waits, and it empties the -shm as it closes it, as the
// first process to open one does. The next connection of any process then
// has SQLite rebuild the WAL index from the frames on disk.
//
// The cut keeps every frame that a checkpoint may have copied into the
// database, in whole or in part. A checkpoint of another process may have
// copied frames this process never synced, and so may one of this process
// under synchronous=OFF. Without them the frames left in the WAL would read
// in place of newer pages of the database. Once the WAL is stopped the
// process no longer writes the database, so no checkpoint of it copies a
// frame that the cut drops. When what was copied cannot be told, the WAL is
// not cut and stays stopped as long as the process runs.
//
// A process knows only its own syncs. Another process that committed since
// the last good sync of this one may have synced the WAL, the frames of this
// one with it, and been told its commit is on disk: a cut at the first byte
// this process wrote would take that commit. So the WAL is not cut then, and
// opens as it is once no other process has it open, as SQLite's own VFS
// leaves it. Such a commit shows in the header of the WAL index, which
// SQLite writes only under WAL_WRITE_LOCK and which every commit changes:
// the process keeps the header as it lets that lock go, and looks again as
// it takes it and at the failure. What it keeps goes with the WAL, by the
// identity of the database file (walTrust).
//
// While another process has the -shm open, the WAL stays as it is and stays
// stopped here: that process goes on as with SQLite's own VFS. Once it is
// gone, the cut is made if the WAL, its index and the database are as the
// failed sync left them. If they are not, another process wrote or made a
// checkpoint meanwhile, over frames that may not be on disk: no cut is sound
// then, and the WAL opens as it is. A cut that fails is tried again.
//
// With locking_mode=EXCLUSIVE from the start, the WAL index is in memory and
// no other process has the database: the cut needs no lock.
//
// A failed sync of the database stops its WAL the same way, and cuts
// nothing. A checkpoint that a reader holds back copies frames into the
// database without syncing it, and the WAL index counts them as copied:
// from then on readers read those pages from the database, and the next
// checkpoint copies only the frames after them. When a later sync of the
// database fails, the kernel may drop those pages too, and the next sync
// succeeds. A checkpoint would then count every frame as copied, and the
// next writer would start the WAL over, writing over the only copy of the
// pages. Stopped, the WAL keeps every frame, and no one uses the index of
// the failure once the WAL opens again: the next connection builds it from
// the frames, with nothing counted as copied, and its checkpoint copies
// every frame again. When this process was alone, the node empties the -shm
// as it closes. When it was not, settle empties it (stopped.reindex).

// wal is a WAL file of one or more Files of the process.
type wal struct {
	id   fileID
	name string // the name the first File opened it by
	nRef int    // Files of the WAL, under wals

	// io is held shared by each write and truncate, from its check that the
	// WAL is not stopped to its end, and alone by each sync. So a sync knows
	// every byte written before it, and no write lands after a cut.
	io sync.RWMutex
	// dirty is the first byte written since the last good sync, clean when
	// none was.
	dirty atomic.Int64
	// trust is what the process knows of the commits to the WAL, nil when
	// its database could not be found as it opened. Set by attachWAL.
	trust *walTrust
	// failed says a sync failed. It is set with io held alone, under wals.
	failed atomic.Bool
	// settled says the stopped WAL is fit to open again: it was cut, or it
	// is left to the process that wrote it since. Under wals.
	settled bool
	// settling says a goroutine is at the cut, without wals: the WAL is not
	// dropped meanwhile, and no other goroutine tries. Under wals.
	settling bool
	// stop is what the failed sync left, nil when that could not be
	// learned: the WAL then stays stopped. It is set under wals, and used
	// by the goroutine that set settling.
	stop *stopped
	// held is a descriptor of the stopped WAL, -1 when none. It makes the
	// cut, and keeps the inode, which names the WAL in wals, from being
	// given to a new file while it stays there. Under wals.
	held int
}

const clean = math.MaxInt64

// wals are the WALs open in the process, and those a failed sync stopped
// until they open again. The mutex is held to find, make, count and drop
// them.
var wals struct {
	sync.Mutex
	m map[fileID]*wal
}

// attachWAL gives f, a WAL just opened, the wal of its file. A WAL that a
// failed sync stopped opens only when it can again.
func (f *File) attachWAL() int {
	if err := unix.Fstat(f.fd, &f.st); err != nil {
		return IOErrFstat
	}
	id := fileID{uint64(f.st.Dev), uint64(f.st.Ino)}
	wals.Lock()
	defer wals.Unlock()
	w := wals.m[id]
	if w != nil && w.failed.Load() {
		if !w.lift() {
			return IOErr
		}
		w = wals.m[id]
	}
	if w == nil {
		// A stopped WAL that is no longer the file of this name was deleted:
		// SQLite does that once no connection of any process has the
		// database open, and then no one reads its frames again.
		for _, w := range wals.m {
			if w.name == f.path && w.nRef == 0 && w.failed.Load() && !w.settling {
				w.drop()
			}
		}
		w = &wal{id: id, name: f.path, held: -1}
		var db unix.Stat_t
		if unix.Stat(strings.TrimSuffix(f.path, "-wal"), &db) == nil {
			w.trust = holdTrust(fileID{uint64(db.Dev), uint64(db.Ino)})
		}
		w.dirty.Store(clean)
		if wals.m == nil {
			wals.m = make(map[fileID]*wal)
		}
		wals.m[id] = w
	}
	w.nRef++
	f.wal = w
	return OK
}

// WALStopped says a failed sync stopped the WAL of the database name, the
// name SQLite opened it by, and it cannot open yet. It lets the WAL go when
// it can: a connection that is only asked whether it is valid, or pinged,
// would otherwise never open the WAL, which is where it goes.
func WALStopped(name string) bool {
	if !WALsStopped() {
		return false
	}
	wals.Lock()
	defer wals.Unlock()
	for _, w := range wals.m {
		if w.name == name+"-wal" && w.failed.Load() && !w.lift() {
			return true
		}
	}
	return false
}

// lift lets the stopped WAL w open again when it can: it is settled, and no
// File of the process has it open. It is called under wals, and lets go of
// wals while it tries the cut: on a disk that fails the cut may take long.
func (w *wal) lift() bool {
	if !w.settled && !w.settling && w.stop != nil && w.held >= 0 {
		w.settling = true
		wals.Unlock()
		settled := w.stop.settle(w.name, w.held)
		wals.Lock()
		w.settled, w.settling = settled, false
	}
	if w.nRef > 0 || !w.settled || w.settling {
		return false
	}
	w.drop()
	return true
}

// stopped is what a failed sync left of a WAL.
type stopped struct {
	wal, db unix.Stat_t // the WAL and the database
	// shared says the WAL index is in the -shm, and idx is what it held.
	shared bool
	idx    index
	// at is where to cut: the first byte written since the last good sync,
	// or later, after the frames a checkpoint may have copied. clean when
	// there is nothing to cut.
	at int64
	// reindex says a sync of the database failed: the index counts frames
	// as copied that may not be in the database. So settle empties the -shm
	// it opened itself also when nothing is cut, as cut does for frames it
	// cuts. The next process to open the -shm empties it in any case, but a
	// process that saw the DMS lock held by the other process, and takes its
	// own once settle let go, would use the index as it is. Under a node of
	// this process, node.alone empties it as the node closes.
	reindex bool
	// wiped says settle emptied the -shm before a cut that then failed.
	wiped bool
	// truncated says the cut was made and noted, and only its sync failed.
	truncated bool
	// noted says the cut was noted (addCut): its first Ftruncate returned.
	noted bool
	// noCut says another process committed since the last good sync: the
	// WAL is not cut, and opens as it is once no other process has the
	// database open.
	noCut bool
}

// index is what the cut needs of a WAL index: its header, which every commit
// changes, the frames that checkpoints copied into the database, and the
// frames the last checkpoint set out to copy.
type index struct {
	hdr                  [48]byte
	nBackfill, attempted uint32
}

// salts are the salts of the WAL the index is of, as the header of that WAL
// has them.
func (x *index) salts() [8]byte { return [8]byte(x.hdr[32:40]) }

// readIndex reads the WAL index of the descriptor shm. ok is false when it
// is not built.
func readIndex(shm int) (x index, ok bool) {
	// Two copies of the header, of 48 bytes each, nBackfill at byte 96 and
	// nBackfillAttempted at byte 128. isInit is byte 12 of a header.
	var b [132]byte
	for range 100 {
		if n, err := unix.Pread(shm, b[:], 0); err != nil || n != len(b) || b[12] == 0 {
			return x, false
		}
		if bytes.Equal(b[:48], b[48:96]) {
			x.hdr = [48]byte(b[:48])
			x.nBackfill = binary.NativeEndian.Uint32(b[96:])
			x.attempted = binary.NativeEndian.Uint32(b[128:])
			return x, true
		}
		// A commit of this process is writing the header.
		runtime.Gosched()
	}
	return x, false
}

// kept is the offset in the WAL of the descriptor wal after its first
// frames frames, which checkpoints may have copied into the database as the
// WAL index x counts them. ok is false when it cannot be told.
func kept(x *index, frames uint32, wal int) (off int64, ok bool) {
	var hdr [32]byte
	n, err := unix.Pread(wal, hdr[:], 0)
	if err != nil {
		return 0, false
	}
	if salts := x.salts(); n == len(hdr) && !bytes.Equal(hdr[16:24], salts[:]) {
		// The index is not of this WAL yet: a writer of the process wrote
		// the header, its first commit under it is not made, and no frame
		// was copied. The other way round, a header older than the index,
		// is not found at a failed sync: a writer syncs after it wrote the
		// header, and a checkpoint syncs only when the index counts frames,
		// which are those under the header.
		return 0, true
	}
	if frames == 0 {
		return 0, true
	}
	magic, page := binary.BigEndian.Uint32(hdr[:]), int64(binary.BigEndian.Uint32(hdr[8:]))
	if n != len(hdr) || magic&^1 != 0x377f0682 || page < 512 || page > 65536 || page&(page-1) != 0 {
		return 0, false
	}
	return 32 + int64(frames)*(24+page), true
}

// learn takes down what the failed sync left of the WAL name, of the
// descriptor fd, dirty being the first byte written since its last good
// sync, and cuts the WAL when no other process has the database open.
// foreign says another process committed since the last good sync, as far as
// the process saw as the sync began (walTrust). reindex is stopped.reindex.
// settled says the WAL is fit to open again. s is nil when what was left
// could not be learned.
func learn(name string, fd int, dirty int64, foreign bool, reindex bool) (s *stopped, settled bool) {
	s = &stopped{at: dirty, reindex: reindex}
	db := strings.TrimSuffix(name, "-wal")
	if unix.Stat(db, &s.db) != nil {
		return nil, false
	}
	node := lockNode(fileID{uint64(s.db.Dev), uint64(s.db.Ino)}, name)
	if node == nil {
		// The WAL index is in memory.
		if fd < 0 || unix.Fstat(fd, &s.wal) != nil {
			return nil, false
		}
		return s, s.cut(name, fd, -1)
	}
	defer node.mu.Unlock()
	// From here no checkpoint of the process copies a page, and no
	// connection of it reads the database: see copies.
	node.stopped.Store(true)
	if fd < 0 {
		return nil, false
	}
	// The lock comes before the look at the WAL index and the files: until
	// it is had, a checkpoint of another process may be copying frames.
	alone := node.lockDMSAlone()
	if unix.Fstat(fd, &s.wal) != nil || alone && unix.Stat(db, &s.db) != nil {
		return nil, false
	}
	s.shared = true
	// Under the mutex of WAL_WRITE_LOCK: a connection of the process that
	// holds it, or EXCLUSIVE on the database, noted as it took it what
	// another process committed before, and no other process commits while
	// it holds it. Without one, the header of the index tells: the one read
	// here is the one settle holds the WAL to later.
	node.slots[0].mu.Lock()
	held := node.slots[0].state.Load()&slotExcl != 0 || node.excl
	var ok bool
	s.idx, ok = readIndex(node.fd)
	foreign = foreign || node.trust.foreign.Load() || ok && !held && node.trust.changed(s.idx.hdr)
	node.slots[0].mu.Unlock()
	if !ok {
		return nil, false
	}
	// With nothing written since the last good sync there is nothing to
	// cut, whatever a checkpoint copied.
	if dirty != clean {
		if foreign {
			// Another process committed since the last good sync, and may
			// have synced the WAL: a cut could take a commit it was told is
			// durable. Nothing is cut, and the WAL opens as it is, as when
			// another process writes after the failure (settle): once no
			// other process has the database open, as for a cut.
			s.noCut = true
			return s, alone
		}
		frames := max(s.idx.nBackfill, s.idx.attempted)
		if node.slots[shmCkptSlot].state.Load()&slotExcl != 0 || node.excl {
			// A connection of the process may be at a checkpoint, and then
			// what the index says a checkpoint set out to copy is its own
			// mark, which it wrote before its sync of the WAL. If that is
			// the sync that failed, it copied nothing, and the mark would
			// keep every frame that may not be on disk. So what counts is
			// what was noted: the mark that was there before, and its own
			// once it copied a page.
			if !node.ckpt.ok {
				return nil, false
			}
			frames = s.idx.nBackfill
			if node.ckpt.salts == s.idx.salts() {
				frames = max(frames, node.ckpt.attempted)
			}
		}
		keep, ok := kept(&s.idx, frames, fd)
		if !ok {
			return nil, false
		}
		s.at = max(dirty, keep)
	}
	if !alone {
		return s, false
	}
	return s, s.cut(name, fd, -1)
}

// settle cuts the WAL name, of the descriptor fd, some time after its sync
// failed, when no other process has the database open and nothing was
// written since. It says the WAL is fit to open again.
func (s *stopped) settle(name string, fd int) bool {
	db := strings.TrimSuffix(name, "-wal")
	var st unix.Stat_t
	if unix.Stat(db, &st) != nil {
		return false
	}
	shm, own, unlock := lockDMSAlone(name, fileID{uint64(st.Dev), uint64(st.Ino)})
	if unlock == nil {
		return false
	}
	defer unlock()
	if s.noCut {
		return true
	}
	// With the lock, no other process writes.
	if unix.Stat(db, &st) != nil || !same(&st, &s.db) {
		return true
	}
	if unix.Fstat(fd, &st) != nil {
		return false
	}
	if !same(&st, &s.wal) {
		return true
	}
	// An -shm this process emptied, and that no one built since, holds
	// nothing to look at.
	if s.shared && !(s.wiped && unix.Fstat(shm, &st) == nil && st.Size <= 3) {
		if x, ok := readIndex(shm); !ok || x != s.idx {
			return true
		}
	}
	if !own {
		shm = -1
	}
	return s.cut(name, fd, shm)
}

// cut cuts the WAL name, of the descriptor fd, at s.at, and says it is
// done. shm is a descriptor of the -shm when no one maps it, and -1 when
// there is none or a node of the process maps it: the node empties it when
// it closes.
func (s *stopped) cut(name string, fd, shm int) bool {
	if s.truncated {
		// The cut is made and noted: only its sync is left.
		return syncCut(fd) == nil
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return false
	}
	none := s.at >= st.Size
	if none && !s.reindex {
		return true
	}
	if shm >= 0 {
		// The -shm goes first, as when the first process opens it, so that
		// no process finds a WAL index that counts the frames cut, or
		// counts frames as copied into a database whose sync failed.
		if retry(func() error { return unix.Ftruncate(shm, 3) }) != nil {
			return false
		}
		s.wiped = true
	}
	if none {
		return true
	}
	var c WALCut
	if !s.noted {
		var idx *index
		if s.shared {
			idx = &s.idx
		}
		c = noteCut(name, fd, st.Size, s.at, idx)
	}
	// As the sync that failed, the cut may not reach the disk (a fault),
	// and an Ftruncate that returned an error may have cut the file or not.
	failed := faultOn(name, OpTruncate) != OK || retry(func() error { return unix.Ftruncate(fd, s.at) }) != nil
	if !s.noted {
		// The cut is noted once, as its first Ftruncate returns: when that
		// one failed, as one that may have cut, and a later one that works
		// cuts no more than it may have.
		s.noted = true
		c.Failed = failed
		addCut(name, c)
	}
	if failed {
		return false
	}
	// The frames are gone from the file as from the page cache: only the
	// sync is left, whether it works or is tried again.
	s.truncated = true
	// settle then knows the WAL as the cut left it.
	if unix.Fstat(fd, &s.wal) != nil {
		return false
	}
	return syncCut(fd) == nil
}

// A WALCut is a cut of a stopped WAL (TakeWALCuts): the salts in the header
// of the WAL as it was cut, and the frames the cut kept. Header is false
// when the header did not read as a WAL header: then neither is known, nor
// Before. Before is the whole frames the WAL file held before the cut,
// committed or not. Index says the WAL index was read as the sync failed:
// MaxFrame is then the frames it counted as committed in the generation of
// the header, 0 when the index was of the one before (a writer wrote the
// header of a new generation and did not commit under it).
// Partial says the cut left part of a frame: SQLite synced inside the
// frames that repeat the last frame of a commit up to a sector boundary
// (psow=0, synchronous=FULL), and wrote the rest after the sync, so the
// frames cut may be only those repeats.
// Failed says the Ftruncate of the cut returned an error: the WAL may be
// cut or not, and a cut made by a later try is not noted again.
// Seq numbers the cuts of the process, of any WAL, from 1 (WALCutSeq).
type WALCut struct {
	Salt     [8]byte
	Frames   uint32
	Header   bool
	Before   uint32
	Index    bool
	MaxFrame uint32
	Partial  bool
	Failed   bool
	Seq      uint64
}

// walCuts are the cuts made in the process and not taken yet, by the name
// of the WAL, and the number of the last cut of each WAL.
var walCuts struct {
	sync.Mutex
	m    map[string][]WALCut
	last map[string]uint64
	seq  uint64
}

// WALCutSeq is the number of the last cut the process made of any WAL, 0
// for none: a cut of a WAL with a larger Seq was made after.
func WALCutSeq() uint64 {
	walCuts.Lock()
	defer walCuts.Unlock()
	return walCuts.seq
}

// WALCutSeqOf is the number of the last cut of the WAL of the database
// name, taken or not, 0 for none.
func WALCutSeqOf(name string) uint64 {
	walCuts.Lock()
	defer walCuts.Unlock()
	return walCuts.last[name+"-wal"]
}

// TakeWALCuts gives the cuts of the WAL of the database name made since the
// last call, and forgets them. A cut is made before the WAL opens again,
// so once WALStopped says false after it said true, the cut, if one was
// made, is here. The replicator learns from it whether frames it had read
// from the WAL are gone.
func TakeWALCuts(name string) []WALCut {
	walCuts.Lock()
	defer walCuts.Unlock()
	cuts := walCuts.m[name+"-wal"]
	delete(walCuts.m, name+"-wal")
	return cuts
}

// noteCut notes the cut of the WAL name, of the descriptor fd and size
// bytes, at the offset at, read before it is made. idx is the WAL index as
// the sync failed, nil when it is not in the -shm.
func noteCut(name string, fd int, size, at int64, idx *index) WALCut {
	var c WALCut
	var hdr [32]byte
	n, err := unix.Pread(fd, hdr[:], 0)
	magic, page := binary.BigEndian.Uint32(hdr[:]), int64(binary.BigEndian.Uint32(hdr[8:]))
	if err != nil || n != len(hdr) || magic&^1 != 0x377f0682 || page < 512 || page > 65536 || page&(page-1) != 0 {
		return c
	}
	c.Header, c.Salt = true, [8]byte(hdr[16:24])
	if at > 32 {
		c.Frames = uint32((at - 32) / (24 + page))
		c.Partial = (at-32)%(24+page) != 0
	}
	if size > 32 {
		c.Before = uint32((size - 32) / (24 + page))
	}
	if idx != nil {
		c.Index = true
		if idx.salts() == c.Salt {
			// mxFrame of the header of the index (struct WalIndexHdr).
			c.MaxFrame = binary.NativeEndian.Uint32(idx.hdr[16:])
		}
	}
	return c
}

// addCut records c, a cut of the WAL name that was made.
func addCut(name string, c WALCut) {
	walCuts.Lock()
	defer walCuts.Unlock()
	if walCuts.m == nil {
		walCuts.m = make(map[string][]WALCut)
		walCuts.last = make(map[string]uint64)
	}
	walCuts.seq++
	c.Seq = walCuts.seq
	walCuts.last[name] = c.Seq
	walCuts.m[name] = append(walCuts.m[name], c)
}

// lockNode returns the node of the database id, whose WAL is wal, with its
// mutex held, and nil when the process has none. A database whose file was
// replaced while it is open is found by the name of its -shm.
func lockNode(id fileID, wal string) *shmNode {
	shmNodes.Lock()
	defer shmNodes.Unlock()
	node := shmNodes.m[id]
	if node == nil {
		shm := strings.TrimSuffix(wal, "-wal") + "-shm"
		for _, n := range shmNodes.m {
			if n.path == shm {
				node = n
				break
			}
		}
	}
	if node != nil {
		// A node in shmNodes has its descriptor open: see ShmUnmap.
		node.mu.Lock()
	}
	return node
}

// lockDMSAlone takes the DMS lock of the node for writing, which it gets
// only when no other process has the -shm open, and keeps it until the node
// closes: the WAL index it maps may count frames that are cut, and no other
// process may come to use it. node.mu is held.
func (node *shmNode) lockDMSAlone() bool {
	if node.readOnly || setLock(node.fd, &node.fl, unix.F_WRLCK, shmDMS, 1) != nil {
		return false
	}
	node.alone = true
	return true
}

// lockDMSAlone takes the DMS lock of the -shm of the WAL wal, of the
// database id, for writing, which it gets only when no other process has
// the -shm open.
// unlock, nil when the lock was not had, is to be called after the work.
// shm is a descriptor of the -shm, -1 when there is no such file. own says
// the process has no node of it and the descriptor is the caller's own: the
// lock goes with it, and a node made meanwhile finds the lock taken, as it
// would find another process's.
func lockDMSAlone(wal string, id fileID) (shm int, own bool, unlock func()) {
	if node := lockNode(id, wal); node != nil {
		if !node.lockDMSAlone() {
			node.mu.Unlock()
			return -1, false, nil
		}
		return node.fd, false, node.mu.Unlock
	}
	fd, err := openFD(strings.TrimSuffix(wal, "-wal")+"-shm", unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == unix.ENOENT {
		return -1, false, func() {}
	}
	if err != nil {
		return -1, false, nil
	}
	var fl unix.Flock_t
	if setLock(fd, &fl, unix.F_WRLCK, shmDMS, 1) != nil {
		unix.Close(fd)
		return -1, false, nil
	}
	return fd, true, func() { unix.Close(fd) }
}

// drop lets the stopped WAL w go. Under wals.
func (w *wal) drop() {
	delete(wals.m, w.id)
	w.trust.release()
	stoppedWALs.Add(-1)
	if w.held >= 0 {
		unix.Close(w.held)
		w.held = -1
	}
}

// detachWAL drops f from its wal. A WAL a failed sync stopped stays until
// it can open again: see lift.
func (f *File) detachWAL() {
	w := f.wal
	f.wal = nil
	wals.Lock()
	defer wals.Unlock()
	w.release()
}

// release drops a File of w, or the hold of stopWAL. Under wals.
func (w *wal) release() {
	w.nRef--
	switch {
	case w.nRef > 0:
	case w.failed.Load():
		w.lift()
	default:
		delete(wals.m, w.id)
		w.trust.release()
	}
}

// wrote notes that bytes from off on are about to be written. w.io is held
// shared.
func (w *wal) wrote(off int64) {
	if t := w.trust; t != nil && !t.wrote.Load() {
		t.wrote.Store(true)
	}
	for {
		d := w.dirty.Load()
		if d <= off || w.dirty.CompareAndSwap(d, off) {
			return
		}
	}
}

// fail stops the WAL after a sync failed, dirty being the first byte written
// since the last good sync of the WAL, and cuts it there when it can. fd is
// a descriptor of the WAL, -1 when there is none: the WAL then stays stopped
// as long as the process runs. foreign is wal.foreign as the sync began.
// reindex is stopped.reindex. w.io is held alone.
func (w *wal) fail(fd int, dirty int64, foreign, reindex bool) {
	wals.Lock()
	w.failed.Store(true)
	stoppedWALs.Add(1)
	if fd >= 0 {
		if held, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3); err == nil {
			w.held, fd = held, held
		}
	}
	w.settling = true
	wals.Unlock()
	// Without wals: on a disk that fails the cut may take long.
	s, settled := learn(w.name, fd, dirty, foreign, reindex)
	wals.Lock()
	w.stop, w.settled, w.settling = s, settled, false
	wals.Unlock()
}

// stopWAL stops the WAL of f, a main database, after a sync of f failed,
// as a failed sync of the WAL stops it, and cuts nothing: see the top of
// this file. A database whose WAL no File of the process has open is not in
// WAL mode, and is left as it is.
func (f *File) stopWAL() {
	name := f.path + "-wal"
	wals.Lock()
	var w *wal
	for _, o := range wals.m {
		if o.name == name && o.nRef > 0 && !o.failed.Load() {
			w = o
			break
		}
	}
	if w == nil {
		wals.Unlock()
		return
	}
	// Held as a File of it is, so that it is not dropped meanwhile.
	w.nRef++
	wals.Unlock()
	defer func() {
		wals.Lock()
		w.release()
		wals.Unlock()
	}()
	w.io.Lock()
	defer w.io.Unlock()
	if w.failed.Load() {
		return
	}
	// A descriptor of the WAL for fail, which keeps a copy of it.
	fd, err := openFD(name, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		fd = -1
	} else if unix.Fstat(fd, &f.st) != nil || (fileID{uint64(f.st.Dev), uint64(f.st.Ino)}) != w.id {
		unix.Close(fd)
		fd = -1
	}
	w.fail(fd, clean, false, true)
	if fd >= 0 {
		unix.Close(fd)
	}
}

// syncCut syncs the WAL of the descriptor fd after its cut. A test makes it
// fail.
var syncCut = func(fd int) error { return fullFsync(fd, true) }

// A walTrust is what the process knows of the commits to the WAL of one
// database, by the identity of the database file: whether another process
// committed since the last good sync of the WAL, which a cut must not
// take. It lives as long as the wal or the shmNode of the database is in
// the process, so that a node unmapped and mapped again while the WAL
// stays open does not lose what was known.
//
// SQLite writes the header of the WAL index only under WAL_WRITE_LOCK, and
// every commit changes it. The node keeps the header as the process lets
// that lock go (left) and compares as it takes it again (took): when they
// differ, another process committed in between.
type walTrust struct {
	id   fileID // of the database
	nRef int    // under trusts

	// last is the header as the process last let WAL_WRITE_LOCK go, or as
	// it first mapped the index, and lastOK says it was read whole. They
	// are read and written under slots[0].mu of the node of the database,
	// which is one at a time (shmNodes): the mutex every take and release
	// of WAL_WRITE_LOCK holds already.
	last   [48]byte
	lastOK bool
	// foreign says another process committed since the last good sync, or
	// that cannot be told. Sync takes it with dirty.
	foreign atomic.Bool
	// wrote says the process wrote to the WAL since its last good sync.
	// Sync takes it with dirty.
	wrote atomic.Bool
}

var trusts struct {
	sync.Mutex
	m map[fileID]*walTrust
}

// holdTrust gives the walTrust of the database id, made if there is none.
func holdTrust(id fileID) *walTrust {
	trusts.Lock()
	defer trusts.Unlock()
	t := trusts.m[id]
	if t == nil {
		t = &walTrust{id: id}
		if trusts.m == nil {
			trusts.m = make(map[fileID]*walTrust)
		}
		trusts.m[id] = t
	}
	t.nRef++
	return t
}

// release lets go of a hold of holdTrust. t may be nil.
func (t *walTrust) release() {
	if t == nil {
		return
	}
	trusts.Lock()
	defer trusts.Unlock()
	if t.nRef--; t.nRef == 0 {
		delete(trusts.m, t.id)
	}
}

// mapped takes down the header h, ok when read whole, as the node maps the
// index first, unless a header the process left is known: a commit of
// another process from then on is told from it. Before that the process
// wrote nothing, so every commit before is before its writes.
func (t *walTrust) mapped(h [48]byte, ok bool) {
	if !t.lastOK {
		t.last, t.lastOK = h, ok
	}
}

// took compares the header h, ok when read, as a connection of the process
// takes WAL_WRITE_LOCK, with the one the process left, and notes a commit
// of another process. Without a header to compare, as when the process
// builds the index it found empty, that is one only when the process
// wrote since its last good sync: then what came between cannot be told.
func (t *walTrust) took(h [48]byte, ok bool) {
	if ok && t.lastOK {
		if h != t.last {
			t.foreign.Store(true)
		}
	} else if t.wrote.Load() {
		t.foreign.Store(true)
	}
}

// left takes down the header h, ok when read, as a connection of the
// process lets WAL_WRITE_LOCK go, before another process can take it.
func (t *walTrust) left(h [48]byte, ok bool) {
	t.last, t.lastOK = h, ok
}

// changed says whether the header h is not the one the process left, or
// that cannot be told: another process committed since.
func (t *walTrust) changed(h [48]byte) bool {
	return !t.lastOK || t.last != h
}
