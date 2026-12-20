package engine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"strings"
	"testing"
	"time"

	"github.com/xyproto/algernon/platformdep"
	"github.com/xyproto/datablock"
)

func TestFileServingRechecksSymlinkTarget(t *testing.T) {
	if platformdep.IsWindows {
		t.Skip("symlink creation typically requires elevated privileges on Windows")
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "admin"), 0o755); err != nil {
		t.Fatal(err)
	}
	adminFile := filepath.Join(root, "admin", "config.txt")
	if err := os.WriteFile(adminFile, []byte("ADMIN-SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hiddenFile := filepath.Join(root, ".hidden.txt")
	if err := os.WriteFile(hiddenFile, []byte("HIDDEN-SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	publicFile := filepath.Join(root, "public.txt")
	if err := os.WriteFile(publicFile, []byte("PUBLIC\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(adminFile, filepath.Join(root, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hiddenFile, filepath.Join(root, "visible.txt")); err != nil {
		t.Fatal(err)
	}
	adminIndexDir := filepath.Join(root, "publicdir")
	if err := os.Mkdir(adminIndexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(adminFile, filepath.Join(adminIndexDir, "index.txt")); err != nil {
		t.Fatal(err)
	}
	hiddenIndexDir := filepath.Join(root, "hiddendir")
	if err := os.Mkdir(hiddenIndexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hiddenFile, filepath.Join(hiddenIndexDir, "index.txt")); err != nil {
		t.Fatal(err)
	}

	ac := &Config{
		perm:                &prefixPerm{rejectPrefixes: []string{"/admin"}},
		hideDotfiles:        true,
		strictSymlinks:      true,
		disableRateLimiting: true,
		noHeaders:           true,
		fs:                  datablock.NewFileStat(false, time.Minute),
		cache:               datablock.NewFileCache(1024*1024, false, 64*1024, true, 0),
		largeFileSize:       1024 * 1024,
	}
	mux := http.NewServeMux()
	ac.RegisterHandlers(mux, "/", root, false)
	handler := ac.guardHandler(mux)

	for _, tt := range []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{"/admin/config.txt", http.StatusForbidden, ""},
		{"/alias.txt", http.StatusForbidden, ""},
		{"/.hidden.txt", http.StatusNotFound, ""},
		{"/visible.txt", http.StatusNotFound, ""},
		{"/publicdir/", http.StatusForbidden, ""},
		{"/hiddendir/", http.StatusNotFound, ""},
		{"/public.txt", http.StatusOK, "PUBLIC\n"},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))
		body := w.Body.String()
		if w.Code != tt.wantStatus {
			t.Errorf("GET %s status = %d, want %d, body %q", tt.path, w.Code, tt.wantStatus, body)
		}
		if tt.wantBody != "" && body != tt.wantBody {
			t.Errorf("GET %s body = %q, want %q", tt.path, body, tt.wantBody)
		}
		if tt.wantStatus != http.StatusOK && strings.Contains(body, "SECRET") {
			t.Errorf("GET %s disclosed a protected or hidden secret: %q", tt.path, body)
		}
	}
}
