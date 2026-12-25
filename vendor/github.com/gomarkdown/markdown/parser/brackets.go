package parser

import (
	"sort"

	"github.com/gomarkdown/markdown/internal/textutil"
)

// bracketTable maps each '[' in one Inline() buffer to its matching ']'.
// Built once per buffer so a run of unmatched '[' is O(n) (GHSA-85vw-wvf9-r522).
type bracketTable struct {
	data  []byte
	pairs delimiterTable
	emph  [3][]int
	// emphFails records positions from which a search for the closer of
	// emphasis is known to fail. The search only depends on where it is, so
	// a later search that gets there stops instead of scanning on.
	emphFails map[emphSearch]struct{}
	// emphFinds records the result of findEmphChar from places its search
	// went on from, as the result only depends on that place.
	emphFinds map[emphFind]int
}

type emphFind struct {
	pos int
	c   byte
}

type emphSearch struct {
	pos    int
	c      byte
	double bool
}

func (t *bracketTable) emphFailed(s emphSearch) bool {
	_, failed := t.emphFails[s]
	return failed
}

func (t *bracketTable) markEmphFailed(searches []emphSearch) {
	for _, s := range searches {
		textutil.MapSet(&t.emphFails, s, struct{}{})
	}
}

func (t *bracketTable) lookup(open int) (closeAt int, nested, ok bool) {
	t.ensure()
	return t.pairs.lookup(open)
}

// firstEmphasis returns the first emphasis delimiter in [start, end). The
// positions are collected while building the bracket table, so an unmatched
// '[' does not require another scan to the end of the inline buffer.
func (t *bracketTable) firstEmphasis(start, end int, c byte) (int, bool) {
	t.ensure()
	slot := emphSlot(c)
	if slot < 0 {
		return 0, false
	}
	positions := t.emph[slot]
	i := sort.SearchInts(positions, start)
	if i == len(positions) || positions[i] >= end {
		return 0, false
	}
	return positions[i], true
}

func (t *bracketTable) ensure() {
	if t.pairs.closeAt != nil {
		return
	}
	t.pairs = delimiterTable{
		data: t.data, open: '[', close: ']',
		honorEscapes: true, trackNested: true,
	}
	t.pairs.ensure()
	for i, c := range t.data {
		if slot := emphSlot(c); slot >= 0 {
			t.emph[slot] = append(t.emph[slot], i)
		}
	}
}

// emphSlot returns the index in bracketTable.emph of the positions of
// emphasis delimiter c, or -1 if c is not one.
func emphSlot(c byte) int {
	switch c {
	case '*':
		return 0
	case '_':
		return 1
	case '~':
		return 2
	}
	return -1
}
