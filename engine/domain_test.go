package engine

import (
	"testing"

	"github.com/xyproto/algernon/platformdep"
)

func TestDomainDirectory(t *testing.T) {
	type testCase struct {
		domain string
		want   string
		ok     bool
	}
	tests := []testCase{
		{"example.com", "example.com", true},
		{"example.com.", "example.com", true},
		{"localhost", "localhost", true},
		{"sub_domain.example.com", "sub_domain.example.com", true},
		{"", "", false},
		{".", "", false},
		{"..", "", false},
		{"...", "", false},
		{".git", "", false},
		{".env", "", false},
		{".htpasswd", "", false},
		{"a..b", "", false},
		{"../etc", "", false},
		{"..\\windows", "", false},
		{"a/b", "", false},
		{"a\\b", "", false},
		{"/etc", "", false},
		{"example.com ", "", false},
		{"example.com\x00", "", false},
	}
	if platformdep.IsWindows {
		tests = append(tests,
			testCase{"C:", "", false},
			testCase{"NUL", "", false},
			testCase{"example.com:stream", "", false},
		)
	}
	for _, tt := range tests {
		got, ok := domainDirectory(tt.domain)
		if got != tt.want || ok != tt.ok {
			t.Errorf("domainDirectory(%q) = %q, %v, want %q, %v", tt.domain, got, ok, tt.want, tt.ok)
		}
	}
}
