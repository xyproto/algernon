// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package chinese

import (
	"fmt"
	"sync"

	"github.com/liustack/sqlite/internal/multilingual"
)

// The dictionary of chinese1 and the sets of words of the program, as the
// public package chinese gives them. The driver and package search look
// here, so that neither imports the dictionary.
var registry struct {
	sync.RWMutex
	dict func() *Dict
	sets map[string]*Dict
}

// Install gives the dictionary of chinese1. dict runs when a table first
// needs it, and gives the same Dict every time.
func Install(dict func() *Dict) {
	registry.Lock()
	defer registry.Unlock()
	registry.dict = dict
}

// Installed gives the dictionary of chinese1, or nil when the program does
// not import it.
func Installed() *Dict {
	registry.RLock()
	dict := registry.dict
	registry.RUnlock()
	if dict == nil {
		return nil
	}
	return dict()
}

// AddSet keeps d under the name of its set of words, as Dict.Words gave it.
func AddSet(set string, d *Dict) {
	registry.Lock()
	defer registry.Unlock()
	if registry.sets == nil {
		registry.sets = map[string]*Dict{}
	}
	registry.sets[set] = d
}

// ImportPath is the package a program imports to have the dictionary.
const ImportPath = "github.com/liustack/sqlite/chinese"

// Lookup gives the Dict of a table made with tokenize='chinese1 args...', and
// whether the table cuts words in camelCase (the argument camelcase last).
// Its error says what the program must do: a table whose words are not the
// ones the program has can be neither searched nor written, since other
// words would be cut from its rows than the index holds.
func Lookup(args []string) (d *Dict, camelCase bool, err error) {
	args, camelCase = multilingual.TakeCamelCase(args)
	d, err = lookup(args)
	return d, camelCase, err
}

func lookup(args []string) (*Dict, error) {
	switch {
	case len(args) > 1:
		return nil, fmt.Errorf("this version of the driver does not know the argument %q of the tokenizer %s", args[1], Name)
	case Installed() == nil:
		return nil, fmt.Errorf("the tokenizer %s needs its dictionary: import _ %q in the program", Name, ImportPath)
	case len(args) == 0:
		return Installed(), nil
	}
	registry.RLock()
	d := registry.sets[args[0]]
	registry.RUnlock()
	if d == nil {
		return nil, fmt.Errorf("the tokenizer %s does not have the set of words %s: the table was made with other words than the program gives chinese.Words now. Give it the words the table was made with (the sqlite command reads them from a file, -words NAME=FILE), or make the table again with chinese.Rebuild", Name, args[0])
	}
	return d, nil
}
