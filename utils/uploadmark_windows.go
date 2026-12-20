//go:build windows

package utils

import "os"

const uploadMarkStream = ":algernon.uploaded"

func MarkUploaded(f *os.File) error {
	return os.WriteFile(f.Name()+uploadMarkStream, []byte("1"), 0o600)
}

func IsUploaded(filename string) bool {
	_, err := os.Stat(filename + uploadMarkStream)
	return err == nil
}
