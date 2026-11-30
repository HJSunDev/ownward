//go:build !windows

package main

import "os"

func protectDirectoryACL(path string) error {
	return os.Chmod(path, 0o700)
}

func protectFileACL(path string) error {
	return os.Chmod(path, 0o600)
}

func isInteractiveTerminal(file *os.File) bool {
	if file == nil {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}
