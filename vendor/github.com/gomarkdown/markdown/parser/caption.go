package parser

import (
	"bytes"
)

// caption checks for a caption. It returns the caption data and a potential "headingID".
func parseCaption(data, prefix []byte) ([]byte, string, int) {
	if !bytes.HasPrefix(data, prefix) {
		return nil, "", 0
	}
	j := len(prefix)
	data = data[j:]
	end := LinesUntilEmpty(data)

	data = data[:end]

	id, start := captionID(data)
	if id != "" {
		data = data[:start]
	}

	// as in a paragraph, the newline at the end is not a line break
	return bytes.TrimRight(data, " \t\n"), id, end + j
}

// LinesUntilEmpty scans lines up to the first empty line.
func LinesUntilEmpty(data []byte) int {
	line, i := 0, 0

	for line < len(data) {
		i++

		// find the end of this line
		i = lineEnd(data, i)

		if IsEmpty(data[line:i]) == 0 {
			line = i
			continue
		}

		break
	}
	return i
}

// captionID checks if the caption *ends* in {#....}. If so the text after {# is taken to be
// the ID/anchor of the entire figure block.
func captionID(data []byte) (string, int) {
	end := len(data)

	j, k := findBraceID(data, 0, end)
	// the rest must be whitespace.
	for l := k + 1; l < end; l++ {
		if !IsSpace(data[l]) {
			return "", 0
		}
	}

	if j > 0 && k < end && j+2 < k {
		return string(data[j+2 : k]), j
	}
	return "", 0
}
