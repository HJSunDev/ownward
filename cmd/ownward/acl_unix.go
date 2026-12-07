//go:build !windows

package main

import "os"

func protectDirectoryACL(path string) error {
	return os.Chmod(path, 0o700)
}

func protectFileACL(path string) error {
	return os.Chmod(path, 0o600)
}
