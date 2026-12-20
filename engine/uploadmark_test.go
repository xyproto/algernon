package engine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xyproto/algernon/lua/luastate"
	"github.com/xyproto/algernon/utils"
	"github.com/xyproto/datablock"
	"github.com/xyproto/mime"
)

func writeUploaded(t *testing.T, filename, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := utils.MarkUploaded(f); err != nil {
		t.Skipf("upload marks are not supported here: %s", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func TestUploadedFilesAreNotExecuted(t *testing.T) {
	root := t.TempDir()
	writeUploaded(t, filepath.Join(root, "incoming", "pwn.lua"), `print("LUA-EXECUTED")`)
	writeUploaded(t, filepath.Join(root, "incoming", "page.html"), `<script>alert(1)</script>`)
	writeUploaded(t, filepath.Join(root, "incoming", "readme.md"), "# UPLOADED-MD")
	writeUploaded(t, filepath.Join(root, "tpl", "data.lua"), `function secret() return "DATA-LUA-EXECUTED" end`)
	if err := os.WriteFile(filepath.Join(root, "tpl", "index.po2"), []byte("page:{{ secret() }}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "own.lua"), []byte(`print("OWN-LUA")`), 0o644); err != nil {
		t.Fatal(err)
	}

	ac := &Config{
		disableRateLimiting: true,
		noHeaders:           true,
		fs:                  datablock.NewFileStat(false, time.Minute),
		cache:               datablock.NewFileCache(1024*1024, false, 64*1024, true, 0),
		largeFileSize:       1024 * 1024,
		mimereader:          mime.New("/etc/mime.types", false),
		luapool:             luastate.New(),
	}
	defer ac.luapool.Shutdown()
	mux := http.NewServeMux()
	ac.RegisterHandlers(mux, "/", root, false)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}

	w := get("/incoming/pwn.lua")
	if body := w.Body.String(); w.Code != http.StatusOK || body != `print("LUA-EXECUTED")` {
		t.Errorf("GET /incoming/pwn.lua = %d %q, want the raw source", w.Code, body)
	}
	if csp := w.Header().Values("Content-Security-Policy"); len(csp) == 0 || csp[len(csp)-1] != "sandbox" {
		t.Errorf("missing sandbox CSP: %v", csp)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}

	w = get("/incoming/page.html")
	if body := w.Body.String(); body != `<script>alert(1)</script>` || !strings.Contains(strings.Join(w.Header().Values("Content-Security-Policy"), ","), "sandbox") {
		t.Errorf("GET /incoming/page.html = %q, CSP %v", body, w.Header().Values("Content-Security-Policy"))
	}

	if body := get("/incoming/readme.md").Body.String(); body != "# UPLOADED-MD" {
		t.Errorf("GET /incoming/readme.md = %q, want the raw Markdown", body)
	}

	if body := get("/tpl/index.po2").Body.String(); strings.Contains(body, "DATA-LUA-EXECUTED") {
		t.Errorf("an uploaded data.lua was executed: %q", body)
	}

	if body := get("/own.lua").Body.String(); !strings.Contains(body, "OWN-LUA") || strings.Contains(body, "print(") {
		t.Errorf("GET /own.lua = %q, want the Lua output", body)
	}
}
