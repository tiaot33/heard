//go:build !windows

package config

import (
	"os"
	"syscall"
)

func openTokenFileNoFollow(path string, flags int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
}

func enforceTokenFileMode(f *os.File, fi os.FileInfo) error {
	if fi.Mode().Perm() != 0o600 {
		return f.Chmod(0o600)
	}
	return nil
}

func publishTokenFile(tmpPath, tokenPath string) error {
	return os.Link(tmpPath, tokenPath)
}

func replaceTokenFile(tmpPath, tokenPath string) error {
	return os.Rename(tmpPath, tokenPath)
}
