package parser

import (
	"bytes"
	"strconv"
)

// IsCallout detects a callout in the following format: <<N>>, where N is an integer > 0.
func IsCallout(data []byte) (id []byte, consumed int) {
	if !bytes.HasPrefix(data, []byte("<<")) {
		return nil, 0
	}
	start := 2
	// Only spaces around a number can be in it, so stop at anything else
	// instead of searching the rest of the buffer for ">>" from every "<<".
	// Bytes outside ASCII can be spaces that TrimSpace removes.
	end := 0
	for start+end < len(data) {
		c := data[start+end]
		if !(c >= '0' && c <= '9' || c == '+' || c == ' ' || c >= '\t' && c <= '\r' || c >= 0x80) {
			break
		}
		end++
	}
	if !bytes.HasPrefix(data[start+end:], []byte(">>")) {
		return nil, 0
	}

	b := data[start : start+end]
	b = bytes.TrimSpace(b)
	i, err := strconv.Atoi(string(b))
	if err != nil {
		return nil, 0
	}
	if i <= 0 {
		return nil, 0
	}
	return b, start + end + 2 // 2 for >>
}
