//go:build windows

package main

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

type processLiveness int

const (
	processLivenessUnknown processLiveness = iota
	processLivenessAlive
	processLivenessDead
)

// checkProcessLiveness uses OS process queries to distinguish a definitively
// exited/non-existent PID from an alive or inaccessible process.
func checkProcessLiveness(pid int) processLiveness {
	if pid <= 0 {
		return processLivenessDead
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return processLivenessDead
		}
		return processLivenessUnknown
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return processLivenessUnknown
	}
	const stillActive = 259
	if code == stillActive {
		return processLivenessAlive
	}
	return processLivenessDead
}

// processExecutablePath resolves the actual executable image path of a live
// local process by PID using QueryFullProcessImageNameW, allowing reliable
// old-service recovery for unmodified legacy binaries and CLI/MCP services
// without any desktop installation state.
func processExecutablePath(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("无效进程标识")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size); err != nil {
		return "", err
	}
	path := strings.TrimSpace(windows.UTF16ToString(buf[:size]))
	if strings.HasPrefix(path, `\\?\UNC\`) {
		path = `\\` + strings.TrimPrefix(path, `\\?\UNC\`)
	} else {
		path = strings.TrimPrefix(path, `\\?\`)
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("进程可执行路径不是绝对路径")
	}
	return filepath.Clean(path), nil
}
