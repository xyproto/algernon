// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package chinese

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/liustack/sqlite/internal/multilingual"
	"github.com/liustack/sqlite/internal/words"
)

// Fold gives a word as it is in an index, and whether it is one a dictionary
// may hold: Han characters only, with nothing between them that separates.
func Fold(word string) (string, bool) {
	var m multilingual.Tokenizer
	m.Reset([]byte(word), false)
	var b []byte
	end := 0
	for m.NextSingle() {
		c, from, to := m.Token()
		r, size := utf8.DecodeRune(c)
		if n, _ := m.Chars(); n != 1 || size < len(c) || !isHan(r) || m.Apart() {
			return "", false
		}
		if end == 0 && from > 0 {
			return "", false
		}
		b, end = append(b, c...), to
	}
	return string(b), end > 0 && end == len(word)
}

// hanRuns gives the runs of Han characters of text with nothing between them,
// each as it is in an index: the stretches a tokenizer looks up in the
// dictionary.
func hanRuns(text string) (runs []string) {
	var m multilingual.Tokenizer
	m.Reset([]byte(text), false)
	var run []byte
	end := func() {
		if len(run) > 0 {
			runs = append(runs, string(run))
			run = run[:0]
		}
	}
	for m.NextSingle() {
		c, _, _ := m.Token()
		r, size := utf8.DecodeRune(c)
		// A Han character with a mark that stays on it is in no word.
		n, _ := m.Chars()
		han := n == 1 && size == len(c) && isHan(r)
		if !han || m.Apart() {
			end()
		}
		if han {
			run = append(run, c...)
		}
	}
	end()
	return runs
}

// Words gives d with the words of a program beside those it has, and the name
// of the set of them: name and a fingerprint of the words, such as
// shop_8c1f2a3b9d0e. The name stands in the schema of a table, so that a table
// made with other words is told by it. It depends on nothing but the words
// themselves: not on their order, on words given twice or written another way
// (繁體), or on the version of this package. Words that d has already count
// too, as they may change how text is cut.
//
// name holds lower case letters of ASCII, digits and underscores. Of each
// entry of the list its Chinese counts, since only Han is looked up in the
// dictionary: every run of two Han characters and more with nothing between
// them is a word. So 问界M9 gives 问界, which beside the word M9 does it, and
// T恤, iPhone and 茶 give nothing: a run of letters and digits is a word
// already, and a character is found without one. How much a word counts is
// said at words.Cutter.With.
func (d *Dict) Words(name string, list []string) (*Dict, string, error) {
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return nil, "", fmt.Errorf("the name %q of a set of words: only lower case letters, digits and underscores may be in it", name)
	}
	all := make([]string, 0, len(list))
	for _, w := range list {
		for _, run := range hanRuns(w) {
			switch n := utf8.RuneCountInString(run); {
			case n > words.MaxWord:
				return nil, "", fmt.Errorf("the word %q has %d Chinese characters side by side, more than %d", w, n, words.MaxWord)
			case n > 1:
				all = append(all, run)
			}
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	cutter, err := d.cutter.With(all)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256([]byte(strings.Join(all, "\n")))
	return &Dict{cutter}, name + "_" + hex.EncodeToString(sum[:6]), nil
}
