package upload

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/xyproto/algernon/utils"
)

func TestWriteMarksUploadedFiles(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.lua")
	if err := os.WriteFile(plain, []byte("print(1)"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := utils.MarkUploaded(probe); err != nil {
		probe.Close()
		t.Skipf("upload marks are not supported here: %s", err)
	}
	probe.Close()

	ulf := &UploadedFile{buf: bytes.NewBufferString("print(2)")}
	uploaded := filepath.Join(dir, "pwn.lua")
	if err := ulf.write(uploaded, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(uploaded); string(data) != "print(2)" {
		t.Errorf("uploaded file contains %q", data)
	}
	if !utils.IsUploaded(uploaded) {
		t.Error("an uploaded file was not marked as uploaded")
	}
	if utils.IsUploaded(plain) {
		t.Error("a file that was not uploaded is marked as uploaded")
	}
	if err := ulf.write(uploaded, 0o600); err == nil {
		t.Error("an existing file was overwritten")
	}
}

func TestWriteDoesNotFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	ulf := &UploadedFile{buf: bytes.NewBufferString("uploaded")}
	if err := ulf.write(link, 0o600); err == nil {
		t.Error("write followed a symlink")
	}
	if data, _ := os.ReadFile(target); string(data) != "original" {
		t.Errorf("target was changed to %q", data)
	}
}
