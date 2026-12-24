// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

// Package words cuts text into words with a dictionary, for languages written
// without spaces, such as Chinese. A dictionary is data in a packed form that
// is searched as it lies in the program (Dict), so that it takes little time to
// load and next to no memory. A Cutter cuts with one, and with words of the
// program beside it.
//
// The package knows nothing of any language. Which characters go to it, and
// how they are folded, is for the caller to say.
package words

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"sort"
)

// A Cutter cuts runs of characters into words. Of all the ways to cut a run it
// takes the most probable one by the counts of the words, as jieba does
// without its model for unknown words: the way with the largest product of
// count/total, total being the sum of all counts of the dictionary. A character
// no word covers counts 1. Of two ways that are as good, the one with the longer
// word first is taken.
//
// A Cutter never changes, and any number of goroutines may use it at once, each
// with a Run of its own. It works with integers only, so that the cut does not
// depend on the machine.
type Cutter struct {
	dict *Dict
	own  *Dict // the words of the program, nil without any
	cost int64 // what a word costs: the logarithm of total
}

// New makes a cutter with a dictionary.
func New(d *Dict) *Cutter { return &Cutter{dict: d, cost: log2(max(d.total, 1))} }

// With gives a cutter that knows these words too, beside the dictionary, which
// it shares with c. Neither the order of the words nor a word given twice
// changes how it cuts, and words given to c by an earlier call are not kept.
//
// A word gets the smallest count with which it is cut as one word when it
// stands alone, whatever the dictionary and the shorter words of the list make
// of its parts (as suggest_freq of jieba does), or the count it has in the
// dictionary when that is larger. In a sentence other cuts may still win.
func (c *Cutter) With(list []string) (*Cutter, error) {
	all := make([]Word, 0, len(list))
	for _, w := range list {
		all = append(all, Word{Text: w, Count: 1})
	}
	// Shorter words first, so that a longer one is weighed against them.
	slices.SortFunc(all, func(a, b Word) int {
		return cmp.Or(cmp.Compare(len(a.Text), len(b.Text)), cmp.Compare(a.Text, b.Text))
	})
	all = slices.Compact(all)
	known := make(map[string]int64, len(all))
	r := Run{}
	for i := range all {
		w := &all[i]
		least := c.least(&r, w.Text, known)
		w.Count = max(least, c.dict.Count(w.Text))
		known[w.Text] = log2(uint64(w.Count))
	}
	data, err := Pack(all)
	if err != nil {
		return nil, err
	}
	own, err := Open(string(data))
	if err != nil {
		return nil, err
	}
	return &Cutter{dict: c.dict, own: own, cost: c.cost}, nil
}

// least gives the smallest count that beats every cut of the word into parts,
// which are words of the dictionary, those known and characters alone.
func (c *Cutter) least(r *Run, word string, known map[string]int64) uint32 {
	r.Reset(&Cutter{dict: c.dict, cost: c.cost})
	var at []int // where each character starts in word
	for i, ch := range word {
		r.Add(ch)
		at = append(at, i)
	}
	n := len(at)
	at = append(at, len(word))
	best := make([]int64, n+1)
	for i := n - 1; i >= 0; i-- {
		best[i] = math.MinInt64
		r.ends, r.scores = r.ends[:0], r.scores[:0]
		r.find(i)
		for k, end := range r.ends {
			if int(end) < n || i > 0 {
				best[i] = max(best[i], r.scores[k]+best[end])
			}
		}
		for j := i + 1; j <= n; j++ {
			if log, ok := known[word[at[i]:at[j]]]; ok && (i > 0 || j < n) {
				best[i] = max(best[i], log-c.cost+best[j])
			}
		}
	}
	return uint32(sort.Search(math.MaxUint32, func(count int) bool {
		return count > 0 && log2(uint64(count))-c.cost > best[0]
	}))
}

// log2 gives the logarithm of n to base 2 in units of 1<<-32, rounded down. It
// uses integers only.
func log2(n uint64) int64 {
	e := bits.Len64(n) - 1
	m := n << (63 - e) // n/1<<e as m/1<<63, from 1 up to 2
	w := int64(e)
	for range 32 {
		w <<= 1
		if hi, lo := bits.Mul64(m, m); hi>>63 != 0 {
			w |= 1
			m = hi
		} else {
			m = hi<<1 | lo>>63
		}
	}
	return w
}

// Window is how many characters of a run are looked at together at most.
const Window = 2048

// A Run is a run of characters being cut, and keeps the memory for it. A
// caller adds characters until the run ends or Len is Window, calls Cut, reads
// the pieces that are settled, drops them, and goes on in the same way until
// the run is done. So a run of any length takes bounded memory and a time in
// proportion to its length. The pieces depend on nothing but the characters of
// the run, as long as the caller fills the window each time.
type Run struct {
	c          *Cutter
	codes, own []uint16 // by character

	// The words of character i are at first[i] up to first[i+1] in ends and
	// scores, the shortest first. The first of them is the character alone.
	first  []int32
	ends   []int32 // the character after the word
	scores []int64 // the logarithm of count/total

	best []int64 // of the way from a character on
	next []int32 // the end of the piece that starts there
}

// Reset starts a run to cut with c.
func (r *Run) Reset(c *Cutter) {
	r.c, r.codes, r.own = c, r.codes[:0], r.own[:0]
}

// Add adds a character.
func (r *Run) Add(ch rune) {
	r.codes = append(r.codes, r.c.dict.code(ch))
	if r.c.own != nil {
		r.own = append(r.own, r.c.own.code(ch))
	}
}

// Len is the number of characters added and not dropped.
func (r *Run) Len() int { return len(r.codes) }

// Drop forgets the first n characters.
func (r *Run) Drop(n int) {
	r.codes = append(r.codes[:0], r.codes[n:]...)
	if r.c.own != nil {
		r.own = append(r.own[:0], r.own[n:]...)
	}
}

// Cut cuts the characters added, and tells how many of them are settled:
// characters to come do not change their pieces. done says that none come,
// and then all are.
//
// The run falls into parts no word crosses, and the best way through the run
// is the best way through each part.
func (r *Run) Cut(done bool) (settled int) {
	n := len(r.codes)
	ready := n // the characters with all the words that start at them
	if !done {
		ready = n - MaxWord
	}
	r.first = slices.Grow(r.first[:0], n+1)[:n+1]
	r.best = slices.Grow(r.best[:0], n+1)[:n+1]
	r.next = slices.Grow(r.next[:0], n+1)[:n+1]
	r.ends, r.scores = r.ends[:0], r.scores[:0]
	from, end := 0, 0 // the part, up to the end of its words so far
	for i := range ready {
		r.first[i] = int32(len(r.ends))
		r.find(i)
		end = max(end, int(r.ends[len(r.ends)-1]))
		if end == i+1 {
			r.first[end] = int32(len(r.ends))
			r.solve(from, end)
			from = end
		}
	}
	if done || from > 0 {
		return from
	}
	// One part fills the window. Take the way through what is seen of it, and
	// leave its end, where characters not yet seen may change the way, for
	// the next window. This happens in text that repeats itself for
	// thousands of characters.
	for i := ready; i < end; i++ {
		r.first[i] = int32(len(r.ends))
		r.ends, r.scores = append(r.ends, int32(i+1)), append(r.scores, -r.c.cost)
	}
	r.first[end] = int32(len(r.ends))
	r.solve(0, end)
	for from < ready-MaxWord {
		from = int(r.next[from])
	}
	return from
}

// solve finds the best way from a to b, which no word crosses.
func (r *Run) solve(a, b int) {
	r.best[b] = 0
	for i := b - 1; i >= a; i-- {
		best, next := int64(math.MinInt64), int32(0)
		for k := r.first[i]; k < r.first[i+1]; k++ {
			if s := r.scores[k] + r.best[r.ends[k]]; s >= best {
				best, next = s, r.ends[k]
			}
		}
		r.best[i], r.next[i] = best, next
	}
}

// End gives the end of the piece that starts at i, one of the settled
// characters where a piece does.
func (r *Run) End(i int) int { return int(r.next[i]) }

// Words gives the ends of all the words of two characters and more that start
// at i, one of the settled characters, the shortest first. They are valid until
// the next call of Cut.
func (r *Run) Words(i int) []int32 { return r.ends[r.first[i]+1 : r.first[i+1]] }

// find appends the character i alone and the words that start there.
func (r *Run) find(i int) {
	from := len(r.ends)
	r.ends, r.scores = append(r.ends, int32(i+1)), append(r.scores, -r.c.cost)
	d := r.c.dict
	for state, j := uint32(0), i; j < len(r.codes); j++ {
		e, count := d.step(state, r.codes[j])
		if e&wordEnds != 0 {
			score := d.logs[count] - r.c.cost
			if j == i {
				r.scores[from] = score
			} else {
				r.ends, r.scores = append(r.ends, int32(j+1)), append(r.scores, score)
			}
		}
		if state = e & targetMask; state == 0 {
			break
		}
	}
	if d = r.c.own; d == nil {
		return
	}
	for state, j := uint32(0), i; j < len(r.own); j++ {
		e, count := d.step(state, r.own[j])
		if e&wordEnds != 0 {
			// Its count is never below the one in the dictionary.
			score := d.logs[count] - r.c.cost
			k, found := slices.BinarySearch(r.ends[from:], int32(j+1))
			if found {
				r.scores[from+k] = score
			} else {
				r.ends = slices.Insert(r.ends, from+k, int32(j+1))
				r.scores = slices.Insert(r.scores, from+k, score)
			}
		}
		if state = e & targetMask; state == 0 {
			break
		}
	}
}
