// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

//go:build ((linux || darwin) && (amd64 || arm64)) || (windows && (amd64 || arm64))

package csqlite

import "sync/atomic"

// WakeTables are the tables of the main database that keep the messages of
// queues, on the file of a connection. A statement that inserts into one,
// itself or in the body of a trigger it fires, wakes the queues (Wakes).
type WakeTables interface {
	// Any says there is one at least. It is asked before each prepare, so
	// it must be cheap.
	Any() bool
	// Has says table is one of them, in any case of ASCII letters.
	Has(table string) bool
}

// The words of goClassifyWord (engine/os.c) for the tables of queues, from
// the start of the word.
const (
	queuesOffset = 32 // not 0 while goClassify asks host_queue_table
	wakesOffset  = 36 // set to 1 by goClassify when a statement inserts into one
)

// wakeGen counts the times a WakeTables listed a table it did not list
// before (WakeTablesChanged). A statement sorted before is sorted again
// (Sort, at its next Step): goClassify asks of the tables only as SQLite
// prepares.
var wakeGen atomic.Uint32

// WakeTablesChanged says a WakeTables lists a table it did not list before.
func WakeTablesChanged() { wakeGen.Add(1) }

// SetWakeTables gives the connection the tables of queues of its file, nil
// for none. Statements prepared from then on ask it.
func (c *Conn) SetWakeTables(t WakeTables) { c.st.wake = t }

// askQueues tells goClassify whether to ask host_queue_table in the prepare
// that follows, as the tables of queues stand now, and gives wakeGen as it
// was before.
func (c *Conn) askQueues() uint32 {
	g := wakeGen.Load()
	var on int32
	if t := c.st.wake; t != nil && t.Any() {
		on = 1
	}
	*(*int32)(at(c.classifyWord() + queuesOffset)) = on
	return g
}

// Wakes says the statement inserts into the table of a queue of the file,
// itself or in the body of a trigger, as goClassify saw it when SQLite last
// prepared it: the write that runs it wakes the queues of the file. A table
// listed after that is seen once the statement is sorted again (Sort),
// which its next Step does, and a statement SQLite prepared again inside a
// step that inserts into one is marked by that step.
func (s *Stmt) Wakes() bool { return s.kind&wakes != 0 }

// host_queue_table says table is one of the tables of queues of the file of
// the connection of sp (goClassify). A panic of the host here marks the
// connection broken.
func host_queue_table(sp, table uintptr) (ret uintptr) {
	defer failWith(sp, &ret, 0)
	v, ok := stacks.Load(stackBase(sp))
	if !ok {
		panic("csqlite: goClassify ran on a stack the host did not make")
	}
	if t := v.(*stack).wake; t != nil && t.Has(cstring(table)) {
		return 1
	}
	return 0
}
