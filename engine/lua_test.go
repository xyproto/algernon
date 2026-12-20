package engine

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyproto/algernon/lua/luastate"
	"github.com/xyproto/algernon/utils"
	"github.com/xyproto/datablock"
	lua "github.com/xyproto/gopher-lua"
)

// Nested Lua tables should be available to Pongo2 templates, see issue #119
func TestLuaFunctionMapNestedTables(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()

	filename := "testdata/issue119/index.po2"
	luafilename := "testdata/issue119/data.lua"
	pongodata, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("Failed reading file: %s", err)
	}
	luadata, err := os.ReadFile(luafilename)
	if err != nil {
		t.Fatalf("Failed reading file: %s", err)
	}

	ac := &Config{versionString: "test"}
	ac.SetFileStatCache(datablock.NewFileStat(true, time.Minute*1))
	ac.cache = datablock.NewFileCache(20000000, true, 64*utils.KiB, true, 0)
	ac.luapool = luastate.New()
	defer ac.luapool.Shutdown()

	funcs, err := ac.LuaFunctionMap(w, req, luadata, luafilename)
	if err != nil {
		t.Fatalf("Error with LuaFunctionMap: %s", err)
	}

	// A table that refers to itself must not cause endless recursion
	sl, ok := funcs["cyclic"].([]any)
	if !ok {
		t.Fatalf("cyclic = %T, want []any", funcs["cyclic"])
	}
	if len(sl) != 1 || sl[0] != nil {
		t.Errorf("cyclic = %v, want [<nil>]", sl)
	}

	ac.PongoPage(w, req, filename, pongodata, funcs)

	got := strings.TrimSpace(w.Body.String())
	const want = "numbers:1,2,3| objects:1,2,3| dicts:a=1,b=2| config:localhost:5432| matrix:3| cyclic:"
	if got != want {
		t.Errorf("rendered page = %q, want %q", got, want)
	}
}

func TestLuaFunctionMapStateIsPrivate(t *testing.T) {
	ac := &Config{versionString: "test"}
	ac.SetFileStatCache(datablock.NewFileStat(true, time.Minute*1))
	ac.cache = datablock.NewFileCache(20000000, true, 64*utils.KiB, true, 0)
	ac.luapool = luastate.New()
	defer ac.luapool.Shutdown()

	luadata := []byte(`
local n = 0
function bump()
  n = n + 1
  return tostring(n)
end
marker = "data.lua"
`)
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 16 {
		wg.Go(func() {
			funcs, err := ac.LuaFunctionMap(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), luadata, "data.lua")
			if err != nil {
				errs <- err.Error()
				return
			}
			bump := funcs["bump"].(func(...string) (any, error))
			var got any
			for range 25 {
				got, _ = bump()
			}
			if got != "25" {
				errs <- fmt.Sprintf("counter = %v, want 25", got)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	for range 4 {
		L := ac.luapool.Borrow()
		if L.GetGlobal("marker") != lua.LNil {
			t.Error("a data.lua state was returned to the Lua pool")
		}
		defer ac.luapool.Return(L)
	}

	if _, err := ac.LuaFunctionMap(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), []byte("error("), "data.lua"); err == nil {
		t.Error("expected a Lua syntax error")
	}
	L := ac.luapool.Borrow()
	defer ac.luapool.Return(L)
	if err := L.DoString("x = 1"); err != nil {
		t.Errorf("the Lua pool handed out an unusable state: %s", err)
	}
}

func TestPooledLuaFunctionMap(t *testing.T) {
	ac := &Config{versionString: "test"}
	ac.SetFileStatCache(datablock.NewFileStat(true, time.Minute*1))
	ac.cache = datablock.NewFileCache(20000000, true, 64*utils.KiB, true, 0)
	ac.luapool = luastate.New()
	defer ac.luapool.Shutdown()

	luadata := []byte(`
local n = 0
function bump()
  n = n + 1
  return tostring(n)
end
function two()
  return "first", "second"
end
function num()
  return 42
end
function tbl()
  return {a = "b"}
end
function fail()
  error("boom")
end
function greet(name)
  return "hello " .. name
end
`)
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for range 16 {
		wg.Go(func() {
			funcs, release, err := ac.pooledLuaFunctionMap(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), luadata, "data.lua")
			defer release()
			if err != nil {
				errs <- err.Error()
				return
			}
			call := func(name string, args ...string) (any, error) {
				return funcs[name].(func(...string) (any, error))(args...)
			}
			var got any
			for range 25 {
				got, _ = call("bump")
			}
			if got != "25" {
				errs <- fmt.Sprintf("bump = %v, want 25", got)
			}
			if _, err := call("fail"); err == nil {
				errs <- "fail did not return an error"
			}
			if got, _ := call("two"); got != "first" {
				errs <- fmt.Sprintf("two = %v, want first", got)
			}
			if got, _ := call("num"); got != lua.LNumber(42) {
				errs <- fmt.Sprintf("num = %v (%T), want 42", got, got)
			}
			if got, _ := call("tbl"); fmt.Sprint(got) != "map[a:b]" {
				errs <- fmt.Sprintf("tbl = %v, want map[a:b]", got)
			}
			if got, _ := call("greet", "world"); got != "hello world" {
				errs <- fmt.Sprintf("greet = %v, want hello world", got)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	if _, release, err := ac.pooledLuaFunctionMap(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), []byte("error("), "data.lua"); err == nil {
		t.Error("expected a Lua syntax error")
	} else {
		release()
	}
	L := ac.luapool.Borrow()
	defer ac.luapool.Return(L)
	if err := L.DoString("x = 1"); err != nil {
		t.Errorf("the Lua pool handed out an unusable state: %s", err)
	}
}

func BenchmarkPongoWithDataLua(b *testing.B) {
	dir := b.TempDir()
	luafile := filepath.Join(dir, "data.lua")
	pongofile := filepath.Join(dir, "index.po2")
	if err := os.WriteFile(luafile, []byte(`
function a() return "a" end
function b() return "b" end
function c() return "c" end
function d() return "d" end
function e() return "e" end
title = "bench"
`), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(pongofile, []byte("<html><body>{{ title }} {{ a() }} {{ b() }} {{ c() }} {{ d() }} {{ e() }}</body></html>"), 0o644); err != nil {
		b.Fatal(err)
	}
	ac := &Config{versionString: "test"}
	ac.SetFileStatCache(datablock.NewFileStat(true, time.Minute*1))
	ac.cache = datablock.NewFileCache(20000000, true, 64*utils.KiB, true, 0)
	ac.luapool = luastate.New()
	defer ac.luapool.Shutdown()

	req := httptest.NewRequest("GET", "/index.po2", nil)
	w := httptest.NewRecorder()
	ac.PongoHandler(w, req, pongofile, ".po2")
	if !strings.Contains(w.Body.String(), "bench a b c d e") {
		b.Fatalf("unexpected output: %q", w.Body.String())
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ac.PongoHandler(httptest.NewRecorder(), req, pongofile, ".po2")
	}
}
