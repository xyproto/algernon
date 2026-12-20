//go:build linux || darwin || freebsd || netbsd

package utils

import (
	"os"

	"golang.org/x/sys/unix"
)

const uploadMarkAttr = "user.algernon.uploaded"

func MarkUploaded(f *os.File) error {
	return unix.Fsetxattr(int(f.Fd()), uploadMarkAttr, []byte("1"), 0)
}

func IsUploaded(filename string) bool {
	_, err := unix.Getxattr(filename, uploadMarkAttr, nil)
	return err == nil
}
