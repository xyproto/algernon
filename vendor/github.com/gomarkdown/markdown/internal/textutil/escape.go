package textutil

// IsEscapable reports whether a backslash before c is a Markdown escape. Only
// ASCII punctuation can be escaped: before any other character the backslash
// is literal.
func IsEscapable(c byte) bool {
	switch c {
	case '!', '"', '#', '$', '%', '&', '\'', '(', ')', '*', '+', ',', '.', '/', ':',
		';', '<', '=', '>', '?', '@', '[', '\\', ']', '^', '_', '`', '{', '|', '}', '~', '-':
		return true
	default:
		return false
	}
}
