//go:build !(linux || darwin || freebsd || netbsd || windows)

package utils

import (
	"os"
	"path/filepath"
)

func uploadMarkFilename(filename string) string {
	return filepath.Join(filepath.Dir(filename), "."+filepath.Base(filename))
}

func MarkUploaded(f *os.File) error {
	mark, err := os.OpenFile(uploadMarkFilename(f.Name()), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	return mark.Close()
}

func IsUploaded(filename string) bool {
	_, err := os.Stat(uploadMarkFilename(filename))
	return err == nil
}
