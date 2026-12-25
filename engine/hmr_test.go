package engine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func servingConfig(ac *Config, root string, addDomain bool) *Config {
	ac.disableRateLimiting = true
	ac.RegisterHandlers(http.NewServeMux(), "/", root, addDomain)
	return ac
}

// Path components of ".." must not escape the server root (CWE-22).
func TestHMRUpdateHandlerRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	ac := servingConfig(&Config{}, root, false)

	req := httptest.NewRequest("GET", hmrUpdatePrefix+"../../etc/passwd", nil)
	w := httptest.NewRecorder()
	ac.HMRUpdateHandler(w, req)

	if w.Code != 403 {
		t.Errorf("Expected 403 for traversal attempt, got %d", w.Code)
	}
}

// A symlink in the server root pointing outside it must not be served.
func TestHMRUpdateHandlerRejectsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Symlink creation typically requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.js")
	if err := os.WriteFile(secretPath, []byte("export const secret = 42;\n"), 0o600); err != nil {
		t.Fatalf("Failed writing secret file: %s", err)
	}

	root := t.TempDir()
	linkPath := filepath.Join(root, "leak.js")
	if err := os.Symlink(secretPath, linkPath); err != nil {
		t.Fatalf("Failed creating symlink: %s", err)
	}

	ac := servingConfig(&Config{}, root, false)

	req := httptest.NewRequest("GET", hmrUpdatePrefix+"leak.js", nil)
	w := httptest.NewRecorder()
	ac.HMRUpdateHandler(w, req)

	if w.Code != 403 {
		t.Errorf("Expected 403 for symlink escape, got %d (body: %s)", w.Code, w.Body.String())
	}
}

// A request with no path after the HMR prefix must return 400.
func TestHMRUpdateHandlerMissingPath(t *testing.T) {
	ac := servingConfig(&Config{}, t.TempDir(), false)

	req := httptest.NewRequest("GET", hmrUpdatePrefix, nil)
	w := httptest.NewRecorder()
	ac.HMRUpdateHandler(w, req)

	if w.Code != 400 {
		t.Errorf("Expected 400 for missing path, got %d", w.Code)
	}
}

// An absolute path supplied by the client must be refused.
func TestHMRUpdateHandlerRejectsAbsolutePath(t *testing.T) {
	ac := servingConfig(&Config{}, t.TempDir(), false)

	req := httptest.NewRequest("GET", hmrUpdatePrefix+"/etc/passwd", nil)
	w := httptest.NewRecorder()
	ac.HMRUpdateHandler(w, req)

	if w.Code != 403 {
		t.Errorf("Expected 403 for absolute path, got %d", w.Code)
	}
}

// Files that can not be hot-swapped must not be readable through this endpoint.
func TestHMRUpdateHandlerRejectsNonScriptFiles(t *testing.T) {
	root := t.TempDir()
	ac := servingConfig(&Config{}, root, false)

	for _, filename := range []string{".env", "secret.lua", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(root, filename), []byte("SECRET=1"), 0o644); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", hmrUpdatePrefix+filename, nil)
		w := httptest.NewRecorder()
		ac.HMRUpdateHandler(w, req)

		if w.Code != 403 {
			t.Errorf("Expected 403 for %s, got %d", filename, w.Code)
		}
		if strings.Contains(w.Body.String(), "SECRET") {
			t.Errorf("The contents of %s were served", filename)
		}
	}
}

func TestHMRUpdateHandlerRespectsPermissions(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"public.js":       "window.publicValue = 1;\n",
		"admin/config.js": "window.adminSecret = 'hunter2';\n",
		"data/user.js":    "window.userSecret = 'hunter3';\n",
		".hidden.js":      "window.hiddenSecret = 'hunter4';\n",
		".git/hooks.js":   "window.gitSecret = 'hunter5';\n",
	} {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(root, "admin", "config.js"), filepath.Join(root, "alias.js")); err != nil {
			t.Fatal(err)
		}
	}
	ac := servingConfig(&Config{
		hideDotfiles: true,
		perm:         &prefixPerm{rejectPrefixes: []string{"/admin", "/data"}},
	}, root, false)
	for _, p := range []string{"admin/config.js", "Admin/config.js", "data/user.js", ".hidden.js", ".git/hooks.js", "alias.js"} {
		if p == "alias.js" && runtime.GOOS == "windows" {
			continue
		}
		w := httptest.NewRecorder()
		ac.HMRUpdateHandler(w, httptest.NewRequest("GET", hmrUpdatePrefix+p, nil))
		if w.Code == 200 || strings.Contains(w.Body.String(), "Secret") {
			t.Errorf("GET %s%s gave status %d: %s", hmrUpdatePrefix, p, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	ac.HMRUpdateHandler(w, httptest.NewRequest("GET", hmrUpdatePrefix+"public.js", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "publicValue") {
		t.Errorf("GET %spublic.js gave status %d: %s", hmrUpdatePrefix, w.Code, w.Body.String())
	}
}

func TestHMRUpdateHandlerDomainMode(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"example.com/public.js":       "window.publicValue = 1;\n",
		"example.com/admin/config.js": "window.adminSecret = 'hunter2';\n",
		"other.org/admin/config.js":   "window.otherSecret = 'hunter3';\n",
	} {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ac := servingConfig(&Config{
		perm: &prefixPerm{rejectPrefixes: []string{"/admin"}},
	}, root, true)
	for _, tt := range []struct {
		host, path string
		ok         bool
	}{
		{"example.com", "public.js", true},
		{"example.com", "admin/config.js", false},
		{"example.com", "Admin/config.js", false},
		{"localhost", "example.com/admin/config.js", false},
		{"example.com", "example.com/admin/config.js", false},
		{"example.com", "../other.org/admin/config.js", false},
		{".", "example.com/admin/config.js", false},
		{"other.org", "admin/config.js", false},
	} {
		req := httptest.NewRequest("GET", hmrUpdatePrefix+tt.path, nil)
		req.Host = tt.host
		w := httptest.NewRecorder()
		ac.HMRUpdateHandler(w, req)
		body := w.Body.String()
		if tt.ok && (w.Code != 200 || !strings.Contains(body, "publicValue")) {
			t.Errorf("Host %s GET %s%s gave status %d: %s", tt.host, hmrUpdatePrefix, tt.path, w.Code, body)
		}
		if !tt.ok && (w.Code == 200 || strings.Contains(body, "Secret")) {
			t.Errorf("Host %s GET %s%s gave status %d: %s", tt.host, hmrUpdatePrefix, tt.path, w.Code, body)
		}
	}
}

func TestHMRUpdateHandlerServedir(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"public/app.js":          "window.publicValue = 1;\n",
		"public/admin/config.js": "window.adminSecret = 1;\n",
		"public/api/x.js":        "window.shadowedSecret = 1;\n",
		"public/assets/a.js":     "window.wrongRootSecret = 1;\n",
		"other/assets/a.js":      "window.publicValue = 2;\n",
		"backend/db.js":          "window.dbSecret = 1;\n",
	} {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ac := &Config{
		serverDirOrFilename: root,
		disableRateLimiting: true,
		perm:                &prefixPerm{rejectPrefixes: []string{"/admin"}},
	}
	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		ac.HMRUpdateHandler(w, httptest.NewRequest("GET", hmrUpdatePrefix+p, nil))
		return w
	}
	if w := get("backend/db.js"); w.Code != 404 {
		t.Errorf("without a served directory, got status %d", w.Code)
	}
	mux := http.NewServeMux()
	ac.RegisterHandlers(mux, "/", filepath.Join(root, "public"), false)
	ac.RegisterHandlers(mux, "/assets/", filepath.Join(root, "other"), false)
	mux.HandleFunc("/api/", func(http.ResponseWriter, *http.Request) {})
	for p, status := range map[string]int{
		"app.js":                 200,
		"assets/a.js":            200,
		"admin/config.js":        403,
		"public/admin/config.js": 404,
		"public/app.js":          404,
		"backend/db.js":          404,
		"api/x.js":               404,
	} {
		w := get(p)
		if w.Code != status || strings.Contains(w.Body.String(), "Secret") {
			t.Errorf("GET %s%s gave status %d, want %d: %s", hmrUpdatePrefix, p, w.Code, status, w.Body.String())
		}
	}
}
