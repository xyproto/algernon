// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package words

import (
	"errors"
	"fmt"
	"iter"
)

// A Dict is a dictionary in its packed form: read only bytes that are
// searched as they lie, such as a string embedded in the program. A Dict never
// changes, and any number of goroutines may use it.
//
// # The packed form
//
// All numbers are little endian.
//
//	offset size
//	0      8    "WORDS\x00\x00\x02", the last byte is the version of the form
//	8      4    edges: the number of entries of the table of edges
//	12     4    words: the number of words
//	16     2    blocks: the number of entries of the block table
//	18     2    pages: the number of pages, page 0 being all zero
//	20     4    counts: the number of entries of the table of counts
//	24     8    the sum of the counts of all words
//	32          counts, 4 bytes each: the different counts of the words, the
//	            smallest first
//	            blocks, 2 bytes each: the page of the characters r with
//	            r>>8 equal to the index
//	            pages, 512 bytes each: the code of the character at r&0xff,
//	            2 bytes, 0 for one that is in no word
//	            edges, 7 bytes each
//
// The words are a minimal automaton: a tree of characters in which equal
// branches, the common ends of words, are kept once. A state is the place of
// its first edge. An edge is:
//
//	0  2  the code of its character
//	2  3  bits 0 to 21: the state it leads to, or 0 when no word goes on from
//	      here. Bit 22: a word ends here. Bit 23: the last edge of its state
//	5  2  the place of the count of that word in the table of counts
//
// The start state is 0, and its edge for code c is at place c, with code 0
// when there is none. The edges of any other state are sorted by their codes.
// A state with more than 8 has an entry before them with code 0 and their
// number in the 3 bytes, for a binary search. So all the words that start at a
// character are found in one walk, with one state looked through for each
// character.
//
// The form holds up to 65,535 different characters of all of Unicode, 4
// million edges, 65,536 different counts and words of up to MaxWord
// characters. Pack refuses what does not fit.
type Dict struct {
	blocks string
	pages  string
	edges  string
	n      uint32 // entries in edges
	words  int
	counts []uint32
	logs   []int64 // of the counts, see log2
	total  uint64  // the sum of the counts of all words
}

const (
	magic      = "WORDS\x00\x00\x02"
	headerSize = 32
	pageSize   = 512
	edgeSize   = 7

	targetMask = 1<<22 - 1
	wordEnds   = 1 << 22
	lastEdge   = 1 << 23

	// scanned is the most edges of a state without an entry with their
	// number, which are looked through one by one.
	scanned = 8

	// MaxWord is the longest word in characters.
	MaxWord = 128
)

func u16(s string, i int) uint32 {
	return uint32(s[i]) | uint32(s[i+1])<<8
}

func u32(s string, i int) uint32 {
	return u16(s, i) | u16(s, i+2)<<16
}

// Open gives the dictionary in data, which Pack made. It checks the header
// and the length only: data is a part of the program or was packed by it.
func Open(data string) (*Dict, error) {
	if len(data) < headerSize || data[:len(magic)] != magic {
		return nil, errors.New("words: not a packed dictionary")
	}
	d := &Dict{n: u32(data, 8), words: int(u32(data, 12)), total: uint64(u32(data, 24)) | uint64(u32(data, 28))<<32}
	blocks, pages, counts := int(u16(data, 16)), int(u16(data, 18)), int(u32(data, 20))
	if want := headerSize + int64(counts)*4 + int64(blocks)*2 + int64(pages)*pageSize + int64(d.n)*edgeSize; int64(len(data)) != want {
		return nil, fmt.Errorf("words: a packed dictionary of %d bytes, want %d", len(data), want)
	}
	at := headerSize
	d.counts, d.logs = make([]uint32, counts), make([]int64, counts)
	for i := range d.counts {
		d.counts[i] = u32(data, at)
		d.logs[i] = log2(uint64(d.counts[i]))
		at += 4
	}
	d.blocks = data[at : at+blocks*2]
	at += blocks * 2
	d.pages = data[at : at+pages*pageSize]
	d.edges = data[at+pages*pageSize:]
	return d, nil
}

// Len is the number of words.
func (d *Dict) Len() int { return d.words }

// All gives every word with its count, in no order that means anything.
func (d *Dict) All() iter.Seq2[string, uint32] {
	return func(yield func(string, uint32) bool) {
		chars := make([]rune, len(d.pages)/2)
		for b := 0; b < len(d.blocks); b += 2 {
			page := int(u16(d.blocks, b)) * pageSize
			for i := 0; page > 0 && i < pageSize; i += 2 {
				if code := u16(d.pages, page+i); code != 0 {
					chars[code] = rune(b/2<<8 | i/2)
				}
			}
		}
		var word []rune
		var walk func(state uint32) bool
		each := func(code uint16, e uint32, count uint16) bool {
			word = append(word, chars[code])
			if e&wordEnds != 0 && !yield(string(word), d.counts[count]) {
				return false
			}
			if next := e & targetMask; next != 0 && !walk(next) {
				return false
			}
			word = word[:len(word)-1]
			return true
		}
		walk = func(state uint32) bool {
			if code, _, _ := d.edge(state); code == 0 {
				state++
			}
			for ; ; state++ {
				code, e, count := d.edge(state)
				if !each(code, e, count) {
					return false
				}
				if e&lastEdge != 0 {
					return true
				}
			}
		}
		for c := uint32(1); c < d.n && c < uint32(len(chars)); c++ {
			code, e, count := d.edge(c)
			if chars[c] == 0 {
				return // past the codes there are
			}
			if code != 0 && !each(code, e, count) {
				return
			}
		}
	}
}

// Count gives the count of a word, 0 when the dictionary does not have it.
func (d *Dict) Count(word string) uint32 {
	var e, state uint32
	var count uint16
	for _, r := range word {
		if e != 0 && state == 0 {
			return 0
		}
		if e, count = d.step(state, d.code(r)); e == 0 {
			return 0
		}
		state = e & targetMask
	}
	if e&wordEnds == 0 {
		return 0
	}
	return d.counts[count]
}

// code gives the code of a character, 0 when no word has it.
func (d *Dict) code(r rune) uint16 {
	b := int(r>>8) * 2
	if b >= len(d.blocks) {
		return 0
	}
	return uint16(u16(d.pages, int(u16(d.blocks, b))*pageSize+int(r&0xff)*2))
}

// step follows the edge of a code out of a state. It gives the 3 bytes of the
// edge (the next state and the flags), which are 0 when there is no such edge,
// and the place of the count.
func (d *Dict) step(state uint32, code uint16) (e uint32, count uint16) {
	if code == 0 {
		return 0, 0
	}
	if state == 0 {
		_, e, count = d.edge(uint32(code))
		return e, count
	}
	i := state
	c, e, count := d.edge(i)
	if c == 0 {
		lo, hi := i+1, i+1+e
		for lo < hi {
			i = (lo + hi) / 2
			switch c, e, count = d.edge(i); {
			case c == code:
				return e, count
			case c < code:
				lo = i + 1
			default:
				hi = i
			}
		}
		return 0, 0
	}
	for c < code && e&lastEdge == 0 {
		i++
		c, e, count = d.edge(i)
	}
	if c != code {
		return 0, 0
	}
	return e, count
}

// edge reads the entry at place i of the table of edges.
func (d *Dict) edge(i uint32) (code uint16, e uint32, count uint16) {
	s := d.edges[int(i)*edgeSize:][:edgeSize]
	return uint16(s[0]) | uint16(s[1])<<8, uint32(s[2]) | uint32(s[3])<<8 | uint32(s[4])<<16, uint16(s[5]) | uint16(s[6])<<8
}
