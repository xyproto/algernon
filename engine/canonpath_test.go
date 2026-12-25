package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xyproto/algernon/platformdep"
	"github.com/xyproto/pinterface/v2"
)

// prefixPerm rejects requests to paths that start with the given prefixes,
// the same way the permission packages do.
type prefixPerm struct {
	rejectPrefixes []string
}

func (p *prefixPerm) Rejected(_ http.ResponseWriter, req *http.Request) bool {
	lowerPath := strings.ToLower(req.URL.Path)
	for _, prefix := range p.rejectPrefixes {
		if strings.HasPrefix(lowerPath, prefix) {
			return true
		}
	}
	return false
}

func (p *prefixPerm) DenyFunction() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Permission denied.", http.StatusForbidden)
	}
}

func (p *prefixPerm) AddAdminPath(string)                                            {}
func (p *prefixPerm) AddPublicPath(string)                                           {}
func (p *prefixPerm) AddUserPath(string)                                             {}
func (p *prefixPerm) Clear()                                                         {}
func (p *prefixPerm) ServeHTTP(http.ResponseWriter, *http.Request, http.HandlerFunc) {}
func (p *prefixPerm) SetAdminPath([]string)                                          {}
func (p *prefixPerm) SetDenyFunction(http.HandlerFunc)                               {}
func (p *prefixPerm) SetPublicPath([]string)                                         {}
func (p *prefixPerm) SetUserPath([]string)                                           {}
func (p *prefixPerm) UserState() pinterface.IUserState                               { return nil }

// serveWithGuards wraps a mux that records the path that the handlers saw
// with the middleware chain that every server uses.
func serveWithGuards(ac *Config, seen *string) http.Handler {
	mux := http.NewServeMux()
	record := func(w http.ResponseWriter, req *http.Request) {
		*seen = req.URL.Path
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("/", record)
	mux.HandleFunc(hmrUpdatePrefix, record)
	return ac.guardHandler(mux)
}

// A percent-encoded slash must not be able to sneak past the permission check.
func TestCanonicalPathMiddlewareEncodedSlash(t *testing.T) {
	ac := &Config{perm: &prefixPerm{rejectPrefixes: []string{"/admin"}}}

	tests := []struct {
		target string
		status int
		seen   string
	}{
		{"/admin/secret.lua", http.StatusForbidden, ""},
		{"/%2fadmin/secret.lua", http.StatusForbidden, ""},
		{"/%2e%2e/admin/secret.lua", http.StatusForbidden, ""},
		{"/%2f%2fadmin/secret.lua", http.StatusForbidden, ""},
		{"/ADMIN/secret.lua", http.StatusForbidden, ""},
		{"/index.html", http.StatusOK, "/index.html"},
	}
	for _, tt := range tests {
		var seen string
		w := httptest.NewRecorder()
		serveWithGuards(ac, &seen).ServeHTTP(w, httptest.NewRequest("GET", tt.target, nil))
		if w.Code != tt.status {
			t.Errorf("GET %s gave status %d, want %d", tt.target, w.Code, tt.status)
		}
		if seen != tt.seen {
			t.Errorf("GET %s reached the handler as %q, want %q", tt.target, seen, tt.seen)
		}
	}
}

// Routes registered outside of RegisterHandlers must be guarded as well.
func TestPermissionMiddlewareGuardsHMR(t *testing.T) {
	ac := &Config{perm: &prefixPerm{rejectPrefixes: []string{"/"}}}

	var seen string
	w := httptest.NewRecorder()
	serveWithGuards(ac, &seen).ServeHTTP(w, httptest.NewRequest("GET", hmrUpdatePrefix+"app.js", nil))

	if w.Code != http.StatusForbidden {
		t.Errorf("GET %sapp.js gave status %d, want %d", hmrUpdatePrefix, w.Code, http.StatusForbidden)
	}
	if seen != "" {
		t.Errorf("GET %sapp.js reached the handler as %q", hmrUpdatePrefix, seen)
	}
}

// Requests with control characters in the path are refused
func TestCanonicalPathMiddlewareControlCharacters(t *testing.T) {
	var seen string
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.URL.Path = "/a\x00b"
	serveWithGuards(&Config{}, &seen).ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Path with a NUL byte gave status %d, want %d", w.Code, http.StatusBadRequest)
	}
}

// A Lua DenyHandler that only writes a body must still send 403 Forbidden.
func TestForbiddenWriterDefaultsTo403(t *testing.T) {
	rec := httptest.NewRecorder()
	fw := &forbiddenWriter{ResponseWriter: rec}
	fw.Write([]byte("denied"))
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	rec = httptest.NewRecorder()
	fw = &forbiddenWriter{ResponseWriter: rec}
	fw.WriteHeader(http.StatusUnauthorized)
	fw.Write([]byte("log in first"))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
	fw.finish()
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status after finish = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

// A Lua DenyHandler that writes nothing must still send 403 Forbidden.
func TestForbiddenWriterEmptyBody(t *testing.T) {
	rec := httptest.NewRecorder()
	fw := &forbiddenWriter{ResponseWriter: rec}
	fw.finish()
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestPermissionPath(t *testing.T) {
	tests := []struct {
		path    string
		windows bool
		want    string
		ok      bool
	}{
		{"/admin/secret.lua", false, "/admin/secret.lua", true},
		{"/admın/secret.lua", false, "/admin/secret.lua", true},
		{"/ſecret/x", false, "/secret/x", true},
		{"/Keys/x", false, "/keys/x", true},
		{"/résumé.html", false, "/résumé.html", true},
		{"/admin./secret.lua", false, "/admin./secret.lua", true},
		{"/admin./secret.lua", true, "/admin/secret.lua", true},
		{"/admin .../secret.lua", true, "/admin/secret.lua", true},
		{"/admin::$INDEX_ALLOCATION/secret.lua", true, "/admin/secret.lua", true},
		{"/PROTEC~1/secret.lua", true, "", false},
		{"/PROTEC~1/secret.lua", false, "/PROTEC~1/secret.lua", true},
		{"/backup~/file.txt", true, "/backup~/file.txt", true},
		{"/a-very-long~1/file.txt", true, "/a-very-long~1/file.txt", true},
	}
	for _, tt := range tests {
		got, ok := permissionPath(tt.path, tt.windows)
		if got != tt.want || ok != tt.ok {
			t.Errorf("permissionPath(%q, %v) = %q, %v, want %q, %v", tt.path, tt.windows, got, ok, tt.want, tt.ok)
		}
	}
}

func TestPermissionMiddlewareFoldedPath(t *testing.T) {
	ac := &Config{perm: &prefixPerm{rejectPrefixes: []string{"/admin", "/data"}}}
	for _, p := range []string{"/adm%C4%B1n/secret.lua", "/ADM%C4%B1N/secret.lua", "/%5cadmin%5csecret.lua"} {
		if strings.Contains(p, "%5c") && !platformdep.IsWindows {
			continue
		}
		var seen string
		w := httptest.NewRecorder()
		serveWithGuards(ac, &seen).ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		if w.Code != http.StatusForbidden || seen != "" {
			t.Errorf("GET %s gave status %d and reached the handler as %q", p, w.Code, seen)
		}
	}
	var seen string
	w := httptest.NewRecorder()
	serveWithGuards(ac, &seen).ServeHTTP(w, httptest.NewRequest("GET", "/public.txt", nil))
	if w.Code == http.StatusForbidden || seen != "/public.txt" {
		t.Errorf("GET /public.txt gave status %d", w.Code)
	}
}

func TestFoldPath(t *testing.T) {
	for _, tt := range [][2]string{
		{"/staff", "/ﬆaff"},
		{"/staff", "/staﬀ"},
		{"/password", "/paßword"},
		{"/password", "/PAẞWORD"},
		{"/files", "/ﬁles"},
		{"/office", "/oﬃce"},
		{"/büro", "/bu\u0308ro"},
		{"/büro", "/BU\u0308RO"},
		{"/bu\u0308ro", "/BÜRO"},
		{"/admin", "/adm\u0130n"},
		{"/admin", "/adm\u0131n"},
		{"/adm\u0130n", "/admi\u0307n"},
		{"/admin", "/ad\u200cmin"},
		{"/data", "/da\u00adta"},
	} {
		if a, b := strings.ToLower(foldPath(tt[0])), strings.ToLower(foldPath(tt[1])); a != b {
			t.Errorf("%q and %q fold to %q and %q", tt[0], tt[1], a, b)
		}
	}
	for _, tt := range [][2]string{{"/resume", "/résumé"}, {"/buro", "/büro"}} {
		if foldPath(tt[0]) == foldPath(tt[1]) {
			t.Errorf("%q and %q fold to the same path", tt[0], tt[1])
		}
	}
	if got := foldPath("/\xff\xfeadmin"); !strings.HasSuffix(got, "admin") {
		t.Errorf("a path with invalid UTF-8 was cut short: %q", got)
	}
}
