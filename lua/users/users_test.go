package users

import "testing"

func TestRandomLetters(t *testing.T) {
	seen := make(map[string]bool)
	for range 1000 {
		s := randomLetters(20)
		if len(s) != 20 {
			t.Fatalf("got length %d, want 20", len(s))
		}
		for _, r := range s {
			if r < 'a' || r > 'z' {
				t.Fatalf("unexpected character %q in %q", r, s)
			}
		}
		if seen[s] {
			t.Fatalf("repeated code %q", s)
		}
		seen[s] = true
	}
}
