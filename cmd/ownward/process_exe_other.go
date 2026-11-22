//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

type processLiveness int

const (
	processLivenessUnknown processLiveness = iota
	processLivenessAlive
	processLivenessDead
)

// checkProcessLiveness uses kill(pid, 0) to distinguish a definitively absent
// PID (ESRCH) from an alive or permission-restricted process.
func checkProcessLiveness(pid int) processLiveness {
	if pid <= 0 {
		return processLivenessDead
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return processLivenessAlive
	}
	if errors.Is(err, syscall.ESRCH) {
		return processLivenessDead
	}
	return processLivenessUnknown
}

// processExecutablePath resolves the actual executable image path of a live
// local process by PID for reliable old-service recovery without desktop state.
func processExecutablePath(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("无效进程标识")
	}
	if runtime.GOOS == "linux" {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err != nil {
			return "", err
		}
		if strings.HasSuffix(target, " (deleted)") {
			return "", errors.New("原服务进程可执行文件已被删除")
		}
		if !filepath.IsAbs(target) {
			return "", errors.New("进程可执行路径不是绝对路径")
		}
		return filepath.Clean(target), nil
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return "", err
	}
	target := strings.TrimSpace(string(out))
	if !filepath.IsAbs(target) {
		return "", errors.New("无法解析进程绝对可执行路径")
	}
	return filepath.Clean(target), nil
}
