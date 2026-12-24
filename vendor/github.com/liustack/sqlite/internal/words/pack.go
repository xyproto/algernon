// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package words

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
)

// A Word is a word of a dictionary.
type Word struct {
	Text string
	// Count is how often the word was seen in the text the dictionary was
	// made from.
	Count uint32
}

// Pack makes the packed form (see Dict) of a list of words. A word that is
// there more than once has the sum of its counts. The order of the list does
// not matter: the same words always give the same bytes.
func Pack(list []Word) ([]byte, error) {
	all := make([]packWord, 0, len(list))
	for _, w := range list {
		n := utf8.RuneCountInString(w.Text)
		switch {
		case n == 0:
			return nil, errors.New("words: an empty word")
		case n > MaxWord:
			return nil, fmt.Errorf("words: %q has %d characters, more than %d", w.Text, n, MaxWord)
		case !utf8.ValidString(w.Text):
			return nil, fmt.Errorf("words: %q is not UTF-8", w.Text)
		case w.Count == 0:
			return nil, fmt.Errorf("words: %q has no count", w.Text)
		}
		all = append(all, packWord{text: []rune(w.Text), count: uint64(w.Count)})
	}
	slices.SortFunc(all, func(a, b packWord) int { return slices.Compare(a.text, b.text) })
	n := 0
	for i, w := range all {
		if i > 0 && slices.Equal(all[n-1].text, w.text) {
			all[n-1].count += w.count
			continue
		}
		all[n] = w
		n++
	}
	all = all[:n]

	var counts []uint32
	var total uint64
	for _, w := range all {
		if w.count > math.MaxUint32 {
			return nil, fmt.Errorf("words: %q has a count of %d", string(w.text), w.count)
		}
		counts = append(counts, uint32(w.count))
		total += w.count
	}
	slices.Sort(counts)
	counts = slices.Compact(counts)
	if len(counts) > 1<<16 {
		return nil, fmt.Errorf("words: %d different counts, more than the %d the packed form holds", len(counts), 1<<16)
	}
	for i := range all {
		at, _ := slices.BinarySearch(counts, uint32(all[i].count))
		all[i].place = uint16(at)
	}
	return pack(all, counts, total)
}

// packWord is a word to pack, with the place of its count.
type packWord struct {
	text  []rune
	count uint64
	place uint16
}

type packEdge struct {
	r     rune
	ends  bool
	count uint16 // its place
	to    int32  // the number of a state, 0 for none
}

// pack lays out words that are sorted and all different.
func pack(all []packWord, counts []uint32, total uint64) ([]byte, error) {
	// The automaton, by the algorithm of Daciuk and others for sorted words:
	// a branch no later word can change is looked up among those kept, and
	// one that is equal takes its place.
	states := [][]packEdge{nil} // states[0] is no state
	kept := map[string]int32{}
	var open [MaxWord + 1][]packEdge // the states along the last word
	var key []byte
	closeFrom := func(depth, to int) {
		for ; depth > to; depth-- {
			es := open[depth]
			key = key[:0]
			for _, e := range es {
				key = binary.LittleEndian.AppendUint32(key, uint32(e.r)<<1|uint32(b2i(e.ends)))
				key = binary.LittleEndian.AppendUint16(key, e.count)
				key = binary.LittleEndian.AppendUint32(key, uint32(e.to))
			}
			id := int32(0)
			if len(es) > 0 {
				var ok bool
				if id, ok = kept[string(key)]; !ok {
					id = int32(len(states))
					states = append(states, slices.Clone(es))
					kept[string(key)] = id
				}
			}
			open[depth] = open[depth][:0]
			up := open[depth-1]
			up[len(up)-1].to = id
		}
	}
	var last []rune
	for _, w := range all {
		same := 0
		for same < len(last) && same < len(w.text) && last[same] == w.text[same] {
			same++
		}
		closeFrom(len(last), same)
		for i := same; i < len(w.text); i++ {
			open[i] = append(open[i], packEdge{r: w.text[i]})
		}
		e := &open[len(w.text)-1][len(open[len(w.text)-1])-1]
		e.ends, e.count = true, w.place
		last = w.text
	}
	closeFrom(len(last), 0)
	root := open[0]

	// Codes, the most frequent character on an edge first, as the edges of a
	// state are looked through in the order of their codes.
	seen := map[rune]int{}
	for _, es := range append(states, root) {
		for _, e := range es {
			seen[e.r]++
		}
	}
	chars := make([]rune, 0, len(seen))
	for r := range seen {
		chars = append(chars, r)
	}
	slices.SortFunc(chars, func(a, b rune) int {
		return cmp.Or(cmp.Compare(seen[b], seen[a]), cmp.Compare(a, b))
	})
	if len(chars) > math.MaxUint16 {
		return nil, fmt.Errorf("words: %d different characters, more than the %d the packed form holds", len(chars), math.MaxUint16)
	}
	codes := make(map[rune]uint16, len(chars))
	top := rune(-1)
	for i, r := range chars {
		codes[r] = uint16(i + 1)
		top = max(top, r)
	}

	// The edges: those of the start state each at its code, then the other
	// states one after the other.
	at := uint32(len(chars) + 1)
	first := make([]uint32, len(states))
	for i, es := range states[1:] {
		first[i+1] = at
		at += uint32(len(es))
		if len(es) > scanned {
			at++
		}
	}
	if at > targetMask {
		return nil, fmt.Errorf("words: the dictionary needs %d edges, more than the %d the packed form holds", at, targetMask)
	}
	edges := make([]byte, int(at)*edgeSize)
	put := func(i uint32, code uint16, to uint32, count uint16) {
		e := edges[int(i)*edgeSize:]
		e[0], e[1], e[2], e[3], e[4], e[5], e[6] = byte(code), byte(code>>8), byte(to), byte(to>>8), byte(to>>16), byte(count), byte(count>>8)
	}
	putEdge := func(i uint32, e packEdge, last bool) {
		put(i, codes[e.r], first[e.to]|uint32(b2i(e.ends))*wordEnds|uint32(b2i(last))*lastEdge, e.count)
	}
	for _, e := range root {
		putEdge(uint32(codes[e.r]), e, false)
	}
	for i, es := range states[1:] {
		slices.SortFunc(es, func(a, b packEdge) int { return cmp.Compare(codes[a.r], codes[b.r]) })
		i := first[i+1]
		if len(es) > scanned {
			put(i, 0, uint32(len(es)), 0)
			i++
		}
		for k, e := range es {
			putEdge(i+uint32(k), e, k == len(es)-1)
		}
	}

	// The table of codes by character.
	blocks := make([]uint16, (top>>8)+1)
	pages := make([][256]uint16, 1)
	slices.Sort(chars)
	for _, r := range chars {
		b := r >> 8
		if blocks[b] == 0 {
			blocks[b] = uint16(len(pages))
			pages = append(pages, [256]uint16{})
		}
		pages[blocks[b]][r&0xff] = codes[r]
	}

	le := binary.LittleEndian
	out := append([]byte(nil), magic...)
	out = le.AppendUint32(out, at)
	out = le.AppendUint32(out, uint32(len(all)))
	out = le.AppendUint16(out, uint16(len(blocks)))
	out = le.AppendUint16(out, uint16(len(pages)))
	out = le.AppendUint32(out, uint32(len(counts)))
	out = le.AppendUint64(out, total)
	for _, n := range counts {
		out = le.AppendUint32(out, n)
	}
	for _, p := range blocks {
		out = le.AppendUint16(out, p)
	}
	for _, p := range pages {
		for _, c := range p {
			out = le.AppendUint16(out, c)
		}
	}
	return append(out, edges...), nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
