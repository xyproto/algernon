// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liustack/sqlite/internal/csqlite"
	"github.com/liustack/sqlite/internal/replhook"
	"github.com/liustack/sqlite/internal/vfs"
)

func init() {
	replhook.AttachGated = attachOpen
	vfs.CheckpointGuard = replhook.CheckpointGuard
	vfs.OpenGuard = replhook.OpenGuard
	vfs.LockGuard = replhook.OpenGuard
	vfs.ExclusiveGuard = replhook.ExclusiveGuard
	replhook.AttachOpen = func(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error) (func(), error) {
		return attachOpen(ctx, path, committed, held, nil)
	}
	replhook.Bind = bind
	replhook.Lock = lockFile
	replhook.TryLock = tryLockFile
	replhook.SetStats = setReplicaStats
	replhook.Follow = follow
	replhook.SchemaOf = schemaOf
	replhook.SchemaFrom = schemaFrom
	replhook.Stop = stopFile
	replhook.Stopped = stoppedErr
}

// attachOpen is replhook.AttachGated, and replhook.AttachOpen with no gate.
func attachOpen(ctx context.Context, path string, committed func(frames, salt uint32, limit int64), held func() error, gate *replhook.Gate) (detach func(), err error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	l := findWriteLock(file)
	if l == nil {
		l = newWriteLock(file, path)
	}
	// The reference of the attachment, taken now so that the lock stays
	// while it is waited for.
	l.refs++
	writeLocks.Unlock()
	// Written through an earlier write lock of the file, which its last
	// connection retired: looked up once l has its reference, so that a
	// write after the lookup is one of l (wrote). Without writeLocks, as it
	// may read the file system.
	before := wasWritten(identify(path, file))
	if writtenLookedUp != nil {
		writtenLookedUp()
	}
	if err := l.acquire(ctx, math.MaxInt64); err != nil {
		closeWriteLock(l, nil)
		return nil, err
	}
	// Every commit of this process to the file is before this hold or after
	// it, and so are the checkpoints the driver runs.
	writeLocks.Lock()
	l.mu.Lock()
	switch {
	case l.attached:
		err = errors.New("sqlite: " + path + " is replicated already")
	case l.attachRefs > 0:
		err = errors.New("sqlite: " + path + " is attached to a connection (ATTACH): writes through it would not be replicated")
	case l.wrote || before:
		err = fmt.Errorf("%w: %s", replhook.ErrWritten, path)
	default:
		// What the driver probed was this process's own lock, taken
		// by replica.Start.
		l.attached, l.probed = true, false
		if committed != nil {
			l.committed.Store(&committed)
		}
		// With the lock held (writeLock.gate): each connection takes it as
		// it next takes the lock, or sets itself up (setRepl). The gate of
		// a replication before stays until then: once it ended, it refuses
		// the writes, which no replication would take.
		l.gate = gate
		l.setRepl()
	}
	l.mu.Unlock()
	writeLocks.Unlock()
	if err != nil {
		l.release(nil)
		closeWriteLock(l, nil)
		return nil, err
	}
	if held != nil {
		if err := held(); err != nil {
			// Detached before the writers that wait go on: what they
			// write is not replicated.
			l.unattach()
			l.release(nil)
			closeWriteLock(l, nil)
			return nil, err
		}
	}
	l.release(nil)
	return l.detacher(), nil
}

// detacher is the detach of replhook.AttachOpen for l, attached.
func (l *writeLock) detacher() func() {
	return func() {
		l.unattach()
		closeWriteLock(l, nil)
	}
}

// unattach ends the replication of l. The connections open then set
// themselves up as before it before their next statement: they keep the
// WAL while the staging folder is there, looked at first, so that they
// never run a checkpoint in between.
func (l *writeLock) unattach() {
	there, _ := replhook.Staging(l.path)
	writeLocks.Lock()
	l.mu.Lock()
	l.attached = false
	l.staging = there
	l.setRepl()
	l.mu.Unlock()
	l.committed.Store(nil)
	if !l.follow {
		l.n.replica.Store(nil)
	}
	writeLocks.Unlock()
}

// setRepl sets replOn, keepWAL and started from attached, follow, probed
// and staging, and moves replGen on, so that each connection sets itself up
// again before its next statement. writeLocks and l.mu are held.
func (l *writeLock) setRepl() {
	l.replOn = l.attached || l.follow || l.probed
	l.keepWAL = l.replOn || l.staging
	l.started.Store(l.attached || l.follow)
	l.replGen.Add(1)
}

// follow is replhook.Follow.
func follow(ctx context.Context, path string) (unfollow func(), err error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	l := findWriteLock(file)
	if l == nil {
		l = newWriteLock(file, path)
	}
	l.refs++
	writeLocks.Unlock()
	// As in attachOpen: once l has its reference.
	before := wasWritten(identify(path, file))
	if writtenLookedUp != nil {
		writtenLookedUp()
	}
	if err := l.acquire(ctx, math.MaxInt64); err != nil {
		closeWriteLock(l, nil)
		return nil, err
	}
	writeLocks.Lock()
	l.mu.Lock()
	switch {
	case l.attached || l.follow:
		err = errors.New("sqlite: " + path + " is replicated already")
	case l.attachRefs > 0:
		err = errors.New("sqlite: " + path + " is attached to a connection (ATTACH): writes through it would not be replicated")
	case l.wrote || before:
		err = fmt.Errorf("%w: %s", replhook.ErrWritten, path)
	default:
		l.follow = true
		l.setRepl()
	}
	l.mu.Unlock()
	writeLocks.Unlock()
	l.release(nil)
	if err != nil {
		closeWriteLock(l, nil)
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			// As in unattach.
			there, _ := replhook.Staging(l.path)
			writeLocks.Lock()
			l.mu.Lock()
			l.follow = false
			l.staging = there
			l.setRepl()
			if !l.attached {
				l.n.replica.Store(nil)
			}
			l.mu.Unlock()
			writeLocks.Unlock()
			closeWriteLock(l, nil)
		})
	}, nil
}

// probe looks whether the staging folder of the file of l is there and
// another process holds its lock (replhook.Staging), unless this process
// replicates it or follows: the connections of the file are set up for
// replication while one does, so that what they write stays in the WAL for
// it, and keep the WAL while the folder is there (keepWAL). It opens one
// file, and is called with no lock of the driver held: as a connection of
// the file opens, and before a checkpoint.
func (l *writeLock) probe(path string) (held bool) {
	if l.started.Load() {
		return false
	}
	there, held := replhook.Staging(path)
	writeLocks.Lock()
	l.mu.Lock()
	if !l.attached && !l.follow && (l.probed != held || l.staging != there) {
		l.probed, l.staging = held, there
		l.setRepl()
	}
	l.mu.Unlock()
	writeLocks.Unlock()
	return held
}

// probeEvery is the frames the WAL grows by, while another process holds
// the lock of the staging of the file, between two looks at that lock: as
// often as the automatic checkpoints the driver would run with SQLite's
// default wal_autocheckpoint.
const probeEvery = 1000

// probeDue says the driver should look at the lock of the staging again:
// another process held it at the last look, and the WAL, of frames frames
// and salt salt now, has grown by probeEvery frames since, or started over.
// c holds the write lock l. l.mu is held.
func (c *conn) probeDue(l *writeLock, frames int64, salt uint32) bool {
	if !l.probed || l.attached || l.follow {
		return false
	}
	if salt != l.probeSalt || frames < l.probeAt {
		l.probeSalt, l.probeAt = salt, frames
		return false
	}
	if frames-l.probeAt < probeEvery {
		return false
	}
	l.probeAt = frames
	return true
}

// checkReplication sets c up for the replication of its file as it is now,
// when that changed since c last did (writeLock.replGen): before each call
// that runs a statement, and before each prepare (conn.prepare), at the
// cost of one atomic load when nothing changed. A
// connection opened before replication started gets no automatic
// checkpoints and refuses the PRAGMAs that would checkpoint from its next
// statement on, as one opened after it (setUp), and back after it ended.
// What a statement that started before does is the replicator's to find
// (replica/internal/capture).
func (c *conn) checkReplication() error {
	if c.wl == nil || c.wl.replGen.Load() == c.replGen {
		return nil
	}
	l := c.wl
	l.mu.Lock()
	on, gen, gate := l.keepWAL, l.replGen.Load(), l.gate
	l.mu.Unlock()
	if gate != c.gate {
		c.setGate(gate)
	}
	if on != c.replicated {
		if err := c.replicate(on); err != nil {
			return err
		}
	}
	c.replGen = gen
	return nil
}

// replicate sets c up to keep the WAL of its file for replication
// (writeLock.keepWAL), or back as before it: no automatic checkpoints, the
// PRAGMAs that would checkpoint refused, and none as it closes. SetGuard
// expires the statements of c, so that one prepared before is prepared
// again, and refused if it is guarded. It reads and sets wal_autocheckpoint
// as the PRAGMA does, without a statement: an authorizer of the program is
// not asked, and no limit is met.
func (c *conn) replicate(on bool) error {
	if on {
		was, err := c.c.WALAutoCheckpoint()
		if err != nil {
			return err
		}
		// The replicator runs every checkpoint, after it has read the
		// frames, also against the PRAGMAs of the connector.
		if err := c.c.SetWALAutoCheckpoint(0); err != nil {
			return err
		}
		if err := c.c.NoCheckpointOnClose(); err != nil {
			return err
		}
		c.walWas = int64(was)
		c.c.SetGuard(true)
	} else {
		c.c.SetGuard(false)
		if err := c.c.CheckpointOnClose(); err != nil {
			return err
		}
		if err := c.c.SetWALAutoCheckpoint(int(c.walWas)); err != nil {
			return err
		}
	}
	c.replicated = on
	c.takeCheckpoints()
	return nil
}

// noteWAL notes the WAL as c takes the write lock, while the file is not
// known to be written (walMoved). Once it is, or while this process
// replicates the file or follows its replication, it runs nothing.
func (c *conn) noteWAL() {
	if c.wl == nil || c.wl.started.Load() || c.wl.wroteSet.Load() {
		return
	}
	c.holdFrames, c.holdSalt, c.holdOK = c.c.WALNow()
}

// walMoved says the WAL, of frames frames and salt salt now, is not as it
// was when c took the write lock l (noteWAL): c wrote to the file. When c
// had not read the WAL then, it is compared with the WAL as the last writer
// of the process left it, and with none, any frame counts. That last guess
// can take a write that changed nothing, in a WAL another process left, for
// a write. l.mu is held.
func (c *conn) walMoved(l *writeLock, frames, salt uint32) bool {
	switch {
	case c.holdOK:
		return frames != c.holdFrames || salt != c.holdSalt
	case l.walKnown:
		return int64(frames) != l.walLast || salt != l.walLastSalt
	}
	return frames > 0
}

// bind is replhook.Bind.
func bind(driverConn any) (path string, onClose func(f func() error) (remove func(), ok bool), err error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return "", nil, errors.New("sqlite: not a connection of this driver: a database opened with sqlite.Open, or sql.Open(\"sqlite\", ...), can be replicated")
	}
	if c.connector.opts.auth != nil {
		// Its SQL would meet the program's rules.
		return "", nil, errRuled("replica.Start")
	}
	if c.wl == nil {
		return "", nil, errors.New("sqlite: a database in memory or temporary cannot be replicated")
	}
	if c.c.ReadOnly() {
		return "", nil, errors.New("sqlite: " + c.c.Filename("main") + " is open read-only: it cannot be replicated")
	}
	// The replicator follows the WAL, and the driver sees a write before
	// replication by the WAL too. Read on the connection: PRAGMA
	// journal_mode through the pool would wait for the write lock.
	mode, err := c.journalMode()
	if err != nil {
		return "", nil, err
	}
	if !strings.EqualFold(mode, "wal") {
		return "", nil, fmt.Errorf("sqlite: %s is in journal mode %s: replication needs WAL mode, which sqlite.Open and sql.Open choose unless the DSN names a journal mode", c.c.Filename("main"), mode)
	}
	return c.c.Filename("main"), c.connector.onClose, nil
}

// schemaOf is replhook.SchemaOf.
func schemaOf(driverConn any) (func(*csqlite.Conn) error, error) {
	c, ok := driverConn.(*conn)
	if !ok {
		return nil, errors.New("sqlite: not a connection of this driver")
	}
	return c.connector.opts.setUpSchema, nil
}

// schemaFrom is replhook.SchemaFrom.
func schemaFrom(opts []any) (func(*csqlite.Conn) error, error) {
	own := make([]Option, len(opts))
	for i, opt := range opts {
		o, ok := opt.(Option)
		if !ok {
			return nil, fmt.Errorf("sqlite: %T is not an Option", opt)
		}
		own[i] = o
	}
	o, _, err := applyOptions(own)
	if err != nil {
		return nil, err
	}
	return o.setUpSchema, nil
}

// attachment is a file attached to a connection (ATTACH), and the reference
// to its write lock, which replhook.AttachOpen refuses.
type attachment struct {
	schema, name string
	l            *writeLock
}

// syncAttached brings c.attached in line with the files attached to c,
// after each statement that changes the connection, failed or not. A file
// attached anew takes a reference to its write lock, so that it cannot be
// replicated while attached, and a file detached gives its reference back.
//
// A replicated file is detached again, and the statement fails: writes to
// it from c would take neither its write lock nor the replicator's
// committed call, and would checkpoint it, so the replica would miss them.
// That covers a connection of the file itself, which writes to the file
// under the attached name through a pager of its own.
func (c *conn) syncAttached() error {
	// A broken connection runs nothing more, and keeps its references
	// until it closes.
	if c.c.Broken() || len(c.attached) == 0 && !c.c.Attached() {
		return nil
	}
	// A name too long for the limits of c is detached again, and the
	// statement fails: SQLite read its schema as empty (schemaFits).
	var errs []error
	var detach []string
	for _, name := range c.c.AttachedSchemas() {
		if err := c.schemaFits(name); err != nil {
			errs = append(errs, err)
			detach = append(detach, name)
		}
	}
	schemas, names := c.c.Attachments()
	for i := 0; i < len(schemas); i++ {
		if slices.Contains(detach, schemas[i]) {
			schemas = slices.Delete(schemas, i, i+1)
			names = slices.Delete(names, i, i+1)
			i--
		}
	}
	kept := make([]attachment, 0, len(schemas))
	stays := make([]bool, len(c.attached))
	var add []int // indexes in schemas
	for i := range schemas {
		if j := slices.IndexFunc(c.attached, func(a attachment) bool { return a.schema == schemas[i] && a.name == names[i] }); j >= 0 {
			stays[j] = true
			kept = append(kept, c.attached[j])
		} else {
			add = append(add, i)
		}
	}
	var drop []attachment
	for j, a := range c.attached {
		if !stays[j] {
			drop = append(drop, a)
		}
	}
	for _, i := range add {
		// ATTACH opened the file a moment ago.
		file, err := fileOf(names[i])
		if there, _ := replhook.Staging(names[i]); err == nil && there {
			// Its WAL is kept for the next replica.Start (keepWAL), and
			// only a connection that opens it as its main database starts
			// it over past _wal_limit (restartWAL): writes through c
			// would let it grow for good.
			err = fmt.Errorf("sqlite: %s has the staging folder of a replica (%s): ATTACH cannot write to it, open it as the main database of a connection", names[i], filepath.Dir(replhook.LockFile(names[i])))
		}
		if err == nil {
			writeLocks.Lock()
			l := findWriteLock(file)
			stop := stoppedOf(names[i], file)
			switch {
			case stop != nil:
				err = fmt.Errorf("sqlite: the writes to %s stopped in this process: ATTACH cannot write to it", names[i])
			case l != nil && (l.attached || l.follow):
				// Also in a process that follows: writes through it would take
				// no write lock of the file, and the attachment would keep the
				// process from taking over (AttachOpen).
				err = fmt.Errorf("sqlite: %s is replicated: only a connection that opens it can write to it, ATTACH cannot", names[i])
			case l == nil:
				l = newWriteLock(file, names[i])
				fallthrough
			default:
				l.refs++
				l.attachRefs++
				kept = append(kept, attachment{schemas[i], names[i], l})
			}
			writeLocks.Unlock()
		}
		if err != nil {
			errs = append(errs, err)
			detach = append(detach, schemas[i])
		}
	}
	for _, a := range drop {
		dropAttachment(a.l)
	}
	c.attached = kept
	for _, schema := range detach {
		// Right after ATTACH, which only read the schema of the file, a
		// failure of SQLite itself (memory, I/O), a limit or the authorizer
		// of the program stops DETACH. An authorizer that ignores it makes
		// it nothing, with no error, so what tells is the schema. A file
		// left attached retires c, which runs nothing more and is closed: in
		// a transaction, that rolls the transaction back (tx.end).
		err := c.c.Exec(`DETACH "` + strings.ReplaceAll(schema, `"`, `""`) + `"`)
		if err == nil && slices.Contains(c.c.AttachedSchemas(), schema) {
			err = errors.New("sqlite: DETACH " + schema + " left it attached")
		}
		if err != nil {
			c.bad = true
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dropAttachment gives back the reference of an attachment to l.
func dropAttachment(l *writeLock) {
	writeLocks.Lock()
	l.attachRefs--
	writeLocks.Unlock()
	closeWriteLock(l, nil)
}

// lockFile is replhook.Lock.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	l, err := attachedLock(path)
	if err != nil {
		return nil, err
	}
	if err := l.acquire(ctx, math.MaxInt64); err != nil {
		return nil, err
	}
	return func() { l.release(nil) }, nil
}

// tryLockFile is replhook.TryLock.
func tryLockFile(path string) (unlock func(), ok bool, err error) {
	l, err := attachedLock(path)
	if err != nil {
		return nil, false, err
	}
	// With no wait, acquire fails only when the lock is held.
	if l.acquire(context.Background(), 0) != nil {
		return nil, false, nil
	}
	return func() { l.release(nil) }, true, nil
}

// attachedLock is the write lock of path, which must be attached.
func attachedLock(path string) (*writeLock, error) {
	file, err := fileOf(path)
	if err != nil {
		return nil, err
	}
	writeLocks.Lock()
	l := findWriteLock(file)
	writeLocks.Unlock()
	if l == nil || !l.attached {
		return nil, errors.New("sqlite: " + path + " is not replicated")
	}
	return l, nil
}

// written holds the files a statement of the program wrote to while they
// were not replicated (writeLock.wrote): the write lock of a file goes with
// its last connection, and the mark must not, or a program that wrote
// through a sql.DB it closed could start replication after it. A file is
// known by its identity and its birth time, so that a new file that takes
// a deleted one's inode is another one. Where the file system has no birth
// time, an entry goes once its path no longer names its file. It holds
// writtenMax entries at most, the oldest dropped first: a dropped one only
// lets a write before replication go unseen, which the content of the
// database still shows (replica.Start). Its lock is taken last, and no file
// is read while it is held.
var written struct {
	sync.Mutex
	files []fileID
}

// writtenMax is the most entries of written.
const writtenMax = 1024

// A fileID is a file: its identity, its name and its birth time.
type fileID struct {
	file     os.FileInfo
	path     string
	birth    time.Time
	hasBirth bool
}

// identify is the fileID of file, named path. It reads the file system.
func identify(path string, file os.FileInfo) fileID {
	b, ok := birthTime(path)
	return fileID{file: file, path: path, birth: b, hasBirth: ok}
}

// same says a and b are one file.
func (a fileID) same(b fileID) bool {
	if !os.SameFile(a.file, b.file) {
		return false
	}
	return !a.hasBirth || !b.hasBirth || a.birth.Equal(b.birth)
}

// markWritten notes that file, opened by path, was written while not
// replicated.
func markWritten(path string, file os.FileInfo) {
	id := identify(path, file)
	written.Lock()
	defer written.Unlock()
	if slices.ContainsFunc(written.files, id.same) {
		return
	}
	if len(written.files) == writtenMax {
		written.files = slices.Delete(written.files, 0, 1)
	}
	written.files = append(written.files, id)
}

// wasWritten says markWritten noted the file id. The entries with no birth
// time whose path no longer names their file go first.
func wasWritten(id fileID) bool {
	written.Lock()
	var check []fileID
	for _, w := range written.files {
		if !w.hasBirth {
			check = append(check, w)
		}
	}
	written.Unlock()
	var gone []fileID
	for _, w := range check {
		if now, err := os.Stat(w.path); err != nil || !os.SameFile(now, w.file) {
			gone = append(gone, w)
		}
	}
	written.Lock()
	defer written.Unlock()
	written.files = slices.DeleteFunc(written.files, func(w fileID) bool {
		return slices.ContainsFunc(gone, func(g fileID) bool { return g.path == w.path && os.SameFile(g.file, w.file) })
	})
	return slices.ContainsFunc(written.files, id.same)
}

// writtenLookedUp, when set by a test, runs once AttachOpen or Follow
// looked up the files written.
var writtenLookedUp func()
