package engine

// Middleware that runs before the mux, for all served handlers

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xyproto/algernon/platformdep"
	"github.com/xyproto/algernon/utils"
	"github.com/xyproto/sheepcounter"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// canonicalPathMiddleware canonicalizes the request path before the mux, the
// permission system and the filename lookup gets to see it, so that all three
// agree on what the path is.
func canonicalPathMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.ContainsAny(req.URL.Path, "\x00\r\n") {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if cleaned := utils.CanonicalURLPath(req.URL.Path); cleaned != req.URL.Path {
			req.URL.Path = cleaned
			// Let EscapedPath re-derive the escaped form
			req.URL.RawPath = ""
		}
		next.ServeHTTP(w, req)
	})
}

// permissionMiddleware rejects requests that the permission system does not
// allow. It wraps the entire mux, so that routes registered outside of
// RegisterHandlers are guarded as well.
func (ac *Config) permissionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The permission system requires a database backend, so perm can be nil
		if ac.perm != nil && ac.permissionRejected(w, req) {
			// Prepare to count bytes written
			sc := sheepcounter.New(w)
			// Get and call the Permission Denied function
			ac.perm.DenyFunction()(sc, req)
			// Log the response
			ac.LogAccess(req, http.StatusForbidden, sc.Counter())
			// Reject the request by not calling the next handler
			return
		}
		next.ServeHTTP(w, req)
	})
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func foldPath(p string) string {
	if isASCII(p) {
		return p
	}
	p = strings.Map(func(r rune) rune {
		switch {
		case r == 'ı':
			return 'i'
		case unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector):
			return -1
		}
		return r
	}, p)
	p = cases.Fold().String(norm.NFD.String(p))
	p = strings.ReplaceAll(norm.NFD.String(p), "i\u0307", "i")
	return norm.NFC.String(p)
}

func isShortFilename(segment string) bool {
	base, _, _ := strings.Cut(segment, ".")
	i := strings.LastIndexByte(base, '~')
	if i < 1 || i == len(base)-1 || len(base) > 8 {
		return false
	}
	for _, c := range base[i+1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func permissionPath(p string, windows bool) (string, bool) {
	folded := foldPath(p)
	if !windows {
		return folded, true
	}
	segments := strings.Split(folded, "/")
	for i, segment := range segments {
		segment, _, _ = strings.Cut(segment, ":")
		segment = strings.TrimRight(segment, ". ")
		if isShortFilename(segment) {
			return "", false
		}
		segments[i] = segment
	}
	return strings.Join(segments, "/"), true
}

func (ac *Config) permissionRejected(w http.ResponseWriter, req *http.Request) bool {
	if ac.perm.Rejected(w, req) {
		return true
	}
	alt, ok := permissionPath(req.URL.Path, platformdep.IsWindows)
	if !ok {
		return true
	}
	if alt == req.URL.Path {
		return false
	}
	return ac.perm.Rejected(w, requestWithPath(req, alt))
}
