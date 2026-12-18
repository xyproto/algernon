// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"

	"github.com/liustack/sqlite/internal/vfs"
)

// What the replicator (replica/internal/capture) needs of a connection.

// ErrGuarded is under the error of a PRAGMA refused on a connection to a
// replicated database (SetGuard).
var ErrGuarded = errors.New("sqlite: the replicator runs the checkpoints of this database")

// guardedMsg is the message of that error.
const guardedMsg = "the replicator runs the checkpoints of this database: PRAGMA wal_checkpoint, " +
	"wal_autocheckpoint, journal_mode other than WAL and locking_mode=EXCLUSIVE are refused"

// The bit goClassify adds when it refuses one (engine/os.c).
const guarded = 8

// SetGuard makes the connection refuse the PRAGMAs that would take the
// checkpoints of its main database from the replicator: wal_checkpoint,
// wal_autocheckpoint, journal_mode other than WAL and locking_mode other
// than NORMAL. SQLite refuses them as it prepares them, so a change expires
// the statements of the connection: each is prepared again before it next
// starts (one running goes on to its end), and one that is refused then
// fails with the error of a refused PRAGMA.
func (c *Conn) SetGuard(on bool) {
	w := (*int32)(at(c.classifyWord() + 16))
	was := *w != 0
	*w = 0
	if on {
		*w = 1
	}
	if was != on && c.brokenErr() == nil {
		// Installing the authorizer again expires the statements
		// (sqlite3_set_authorizer).
		go_classify(c.sp, c.db, c.classifyWord())
	}
}

// takeRefusal takes, for the error r of the call (errOf), the error of the
// authorizer of the program and the refusal of goClassify of a PRAGMA a
// replicated database must not run, so that neither is left for a later
// call: Exec and Prepare clear the word of goClassify, a Step does not, and
// SQLite may go on past a refused statement it prepared beneath another.
// authErr is nil unless its denial made r, the last error SQLite found:
// SQLITE_AUTH, which a later error of the statement replaces with
// SQLITE_ERROR (sqlite3ErrorMsg), or for a function SQLITE_ERROR with the
// message of its denial (funcDenied). An error of another cause in the same
// call, past a denial SQLite went on from, is not the authorizer's.
func (c *Conn) takeRefusal(r int) (authErr error, guardedNow bool) {
	authErr, c.st.authErr = c.st.authErr, nil
	switch {
	case r&0xff == sqliteAuth:
	case r&0xff == sqliteError && c.st.authFunc && c.db != 0 &&
		strings.HasPrefix(cstring(sqlite3_errmsg(c.sp, c.db)), funcDenied):
	default:
		authErr = nil
	}
	if c.st.base == 0 {
		return authErr, false
	}
	w := (*int32)(at(c.classifyWord()))
	guardedNow = *w&guarded != 0
	*w &^= guarded
	return authErr, guardedNow
}

// WALHeader is the header of the WAL a read transaction reads: struct
// WalIndexHdr of SQLite's wal.c, also the header of the -shm file.
type WALHeader struct {
	Change    uint32 // counts the transactions written
	BigEndian bool   // the frame checksums are computed on big-endian words
	PageSize  int
	MaxFrame  uint32    // the last frame of the last transaction the read transaction sees
	Pages     uint32    // the size of the database in pages
	Checksum  [2]uint32 // the checksum of frame MaxFrame
	Salt      [8]byte   // the salts of the WAL, as its header and its frames hold them
}

// WALHeader is the WAL header the open read transaction of the connection
// reads.
func (c *Conn) WALHeader() (WALHeader, error) {
	if err := c.brokenErr(); err != nil {
		return WALHeader{}, err
	}
	a := c.args()
	out := a.space(48)
	if r := int32(go_wal_header(a.top, c.db, out)); r != OK {
		return WALHeader{}, &Error{code: int(r), msg: "no read transaction on a database in WAL mode"}
	}
	b := bytesAt(out, 48)
	ne := binary.NativeEndian
	h := WALHeader{
		Change:    ne.Uint32(b[8:]),
		BigEndian: b[13] != 0,
		PageSize:  int(ne.Uint16(b[14:])),
		MaxFrame:  ne.Uint32(b[16:]),
		Pages:     ne.Uint32(b[20:]),
		Checksum:  [2]uint32{ne.Uint32(b[24:]), ne.Uint32(b[28:])},
	}
	if h.PageSize == 1 {
		h.PageSize = 65536
	}
	copy(h.Salt[:], b[32:40])
	return h, nil
}

// WALNow is the WAL of the main database as it is now: its length in frames,
// and a number that changes each time the WAL starts over. ok is false when
// the connection has not read that WAL yet, has none, or is broken.
//
// It needs no transaction, and it is not what the connection last saw: a
// connection that has not touched the main database for a while, as one
// that writes only its temporary tables, still gets the WAL of now.
func (c *Conn) WALNow() (frames, salt uint32, ok bool) {
	if c.brokenErr() != nil {
		return 0, 0, false
	}
	a := c.args()
	v := uint64(go_wal_now(a.top, c.db))
	if v == math.MaxUint64 {
		return 0, 0, false
	}
	return uint32(v), uint32(v >> 32), true
}

// PageCount is the size of the main database in pages, as the open read
// transaction sees it.
func (c *Conn) PageCount() (uint32, error) {
	if err := c.brokenErr(); err != nil {
		return 0, err
	}
	a := c.args()
	n := a.word()
	if r := int32(go_page_count(a.top, c.db, n)); r != OK {
		return 0, &Error{code: int(r), msg: "no read transaction"}
	}
	return *(*uint32)(at(n)), nil
}

// ReadPage reads page pgno of the main database, as the open read
// transaction sees it, into buf, which is one page long. The lock page
// cannot be read.
func (c *Conn) ReadPage(pgno uint32, buf []byte) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if len(buf) > 65536 {
		return &Error{code: 1, msg: "not a page size"}
	}
	a := c.args()
	out := a.space(len(buf))
	if r := int32(go_read_page(a.top, c.db, uintptr(pgno), out, uintptr(len(buf)))); r != OK {
		return c.err(int(r))
	}
	copy(buf, bytesAt(out, len(buf)))
	return nil
}

// The modes of Checkpoint (SQLITE_CHECKPOINT_*).
const (
	CheckpointPassive  = 0
	CheckpointFull     = 1
	CheckpointRestart  = 2
	CheckpointTruncate = 3
)

// Checkpoint checkpoints the main database. log is the number of frames in
// the WAL, ckpt the number of them now in the database file: -1 each when
// the database is not in WAL mode.
func (c *Conn) Checkpoint(mode int) (log, ckpt int, err error) {
	if err := c.brokenErr(); err != nil {
		return 0, 0, err
	}
	a := c.args()
	pLog, pCkpt := a.word(), a.word()
	z := a.str("main")
	r := int32(sqlite3_wal_checkpoint_v2(a.top, c.db, z, uintptr(mode), pLog, pCkpt))
	log, ckpt = int(*(*int32)(at(pLog))), int(*(*int32)(at(pCkpt)))
	return log, ckpt, c.errOf(int(r)) // not c.err: see Spent
}

// Backup copies the main database of src into the main database of c, all
// of it in one step (sqlite3_backup_step with -1). In WAL mode it is one
// write transaction of c: a reader of c's database sees the database before
// it or after it. SQLite gives the schema cookie of c's database the value
// it had plus one, not the one of src. It fails when c has a transaction
// open, and in WAL mode when the page sizes of the two differ.
//
// held, when not nil, runs once the backup holds the write transaction of
// c's database, before it copies anything: no connection, of any process,
// can commit to it meanwhile. An error of held gives up the backup, which
// wrote nothing, and is returned. With held, a source with no page is
// refused before anything is written.
func (c *Conn) Backup(src *Conn, held func() error) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	if err := src.brokenErr(); err != nil {
		return err
	}
	if held != nil {
		// From a source with no page, the step of zero pages below ends the
		// backup: it writes an empty database over c's before held runs.
		n, err := src.pageCount()
		if err != nil {
			return err
		}
		if n == 0 {
			return &Error{code: 1, msg: "the database to copy has no page"}
		}
	}
	a := c.args()
	main := a.str("main")
	b := sqlite3_backup_init(a.top, c.db, main, src.db, main)
	if b == 0 {
		return c.err(int(int32(sqlite3_extended_errcode(a.top, c.db))))
	}
	if held != nil {
		// Zero pages: it begins the write transaction and copies nothing.
		// Done would say it copied the whole source, which has pages.
		if r := int32(sqlite3_backup_step(a.top, b, 0)); r != OK {
			sqlite3_backup_finish(a.top, b)
			if r == Done {
				return &Error{code: 1, msg: "the backup ended before it held the write transaction"}
			}
			return c.err(int(r))
		}
		if err := held(); err != nil {
			sqlite3_backup_finish(a.top, b)
			return err
		}
	}
	r := int32(sqlite3_backup_step(a.top, b, ^uintptr(0)))
	f := int32(sqlite3_backup_finish(a.top, b))
	if r != Done {
		return c.err(int(r))
	}
	return c.err(int(f))
}

// pageCount is the size of the main database of c in pages, as PRAGMA
// page_count gives it.
func (c *Conn) pageCount() (int64, error) {
	s, _, err := c.Prepare("PRAGMA main.page_count")
	if err != nil {
		return 0, err
	}
	defer s.Finalize()
	row, err := s.Step()
	if err != nil {
		return 0, err
	}
	if !row {
		return 0, &Error{code: 1, msg: "PRAGMA page_count gave no row"}
	}
	return s.ColumnInt64(0), nil
}

// NoCheckpointOnClose makes c leave the WAL as it is when it closes as the
// last connection of the database, where SQLite would checkpoint it and
// delete it (SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE).
func (c *Conn) NoCheckpointOnClose() error { return c.noCheckpointOnClose(1) }

// CheckpointOnClose undoes NoCheckpointOnClose: c checkpoints the WAL and
// deletes it when it closes as the last connection of the database, as
// SQLite does by default.
func (c *Conn) CheckpointOnClose() error { return c.noCheckpointOnClose(0) }

// noCheckpointOnClose sets SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE to on, 1 or 0.
func (c *Conn) noCheckpointOnClose(on uintptr) error {
	if err := c.brokenErr(); err != nil {
		return err
	}
	a := c.args()
	// The variable arguments, as the engine takes them: an int, on, and a
	// null int*, each in a slot of 8 bytes.
	p := a.space(16)
	*(*uintptr)(at(p)) = on
	*(*uintptr)(at(p + 8)) = 0
	return c.err(int(int32(sqlite3_db_config(a.top, c.db, dbconfigNoCkptOnClose, p))))
}

// dbconfigNoCkptOnClose is SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE.
const dbconfigNoCkptOnClose = 1006

// OnWALWriteLock makes f run each time c takes the write lock of the WAL of
// its main database, once it holds it, until OnWALWriteLock(nil): while f
// runs, no connection of any process commits to that WAL. It runs on the
// goroutine that runs the C of c, inside the call of c that takes the
// lock, and may use other connections, not c. When f returns an error or
// panics, the lock goes and the call of c fails with SQLITE_IOERR_SHMLOCK
// (vfs.File.SetOnWriteLock). The main database of c is a file, opened with
// no VFS named: it fails for one in memory.
func (c *Conn) OnWALWriteLock(f func() error) error {
	file, err := c.mainFile()
	if err != nil {
		return err
	}
	file.SetOnWriteLock(f)
	return nil
}

// OnWALRestart makes f run each time c asks for the locks that start the WAL
// of its main database over, before it does, until OnWALRestart(nil): a
// checkpoint RESTART or TRUNCATE of c asks for them once it copied every
// frame of the WAL into the database, holding the write lock of the WAL, so
// that no commit comes while f runs. It runs on the goroutine that runs the
// C of c, inside the call of c, and may use other connections, not c. When
// f returns an error or panics, the locks are refused and the call of c
// fails with SQLITE_IOERR_SHMLOCK (vfs.File.SetOnRestart). The main database
// of c is a file, opened with no VFS named: it fails for one in memory.
func (c *Conn) OnWALRestart(f func() error) error {
	file, err := c.mainFile()
	if err != nil {
		return err
	}
	file.SetOnRestart(f)
	return nil
}

// ReadsDatabaseAlone says whether the read transaction of c reads the main
// database file alone, none of its WAL: SQLite begins such a read when every
// frame of the WAL was copied into the database, and it keeps any checkpoint
// from copying a frame while it lasts (vfs.File.ReadsDatabaseAlone).
func (c *Conn) ReadsDatabaseAlone() (bool, error) {
	file, err := c.mainFile()
	if err != nil {
		return false, err
	}
	return file.ReadsDatabaseAlone(), nil
}

// CheckpointPermitted is Checkpoint with a permit on the file of the main
// database of c while it runs (vfs.File.PermitCheckpoint), which no other
// connection holds. The main database of c is a file, opened with no VFS
// named: it fails for one in memory.
func (c *Conn) CheckpointPermitted(mode int) (log, ckpt int, err error) {
	file, err := c.mainFile()
	if err != nil {
		return 0, 0, err
	}
	file.PermitCheckpoint(true)
	defer file.PermitCheckpoint(false)
	return c.Checkpoint(mode)
}

// mainFile is the Go file of the main database of c.
func (c *Conn) mainFile() (*vfs.File, error) {
	if err := c.brokenErr(); err != nil {
		return nil, err
	}
	if c.Filename("main") == "" {
		return nil, &Error{code: 1, msg: "the main database is not a file"}
	}
	a := c.args()
	p := a.word()
	z := a.str("main")
	if r := int32(sqlite3_file_control(a.top, c.db, z, fcntlFilePointer, p)); r != OK {
		return nil, c.errOf(int(r))
	}
	file := *(*uintptr)(at(p))
	if file == 0 {
		return nil, &Error{code: 1, msg: "the main database is not open"}
	}
	// struct GoFile of engine/os.c: the sqlite3_file, one pointer, then
	// the handle of the Go file.
	return files.get(uintptr(*(*int64)(at(file + 8)))), nil
}

// fcntlFilePointer is SQLITE_FCNTL_FILE_POINTER.
const fcntlFilePointer = 7
