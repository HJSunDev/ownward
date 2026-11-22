//go:build windows

package performance

import (
	"os/exec"
	"runtime"
	"runtime/debug"
	"syscall"
	"unsafe"
)

const (
	belowNormalPriorityClass       = 0x00004000
	processQueryLimitedInformation = 0x1000
)

var (
	modkernel32              = syscall.NewLazyDLL("kernel32.dll")
	modpsapi                 = syscall.NewLazyDLL("psapi.dll")
	procGetCurrentProcess    = modkernel32.NewProc("GetCurrentProcess")
	procSetPriorityClass     = modkernel32.NewProc("SetPriorityClass")
	procGetProcessMemoryInfo = modpsapi.NewProc("GetProcessMemoryInfo")
)

type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// ApplyGentleResourcePolicy caps Go CPU parallelism, sets a soft memory limit,
// and lowers OS scheduling priority so capacity verification never starves user desktop apps.
func ApplyGentleResourcePolicy(maxProcs int, memLimitBytes int64) string {
	if maxProcs > 0 {
		runtime.GOMAXPROCS(maxProcs)
	}
	if memLimitBytes > 0 {
		debug.SetMemoryLimit(memLimitBytes)
	}
	h, _, _ := procGetCurrentProcess.Call()
	if h != 0 {
		_, _, _ = procSetPriorityClass.Call(h, uintptr(belowNormalPriorityClass))
	}
	return "BELOW_NORMAL"
}

func queryHandlePeakWorkingSet(h syscall.Handle) int64 {
	var pmc processMemoryCounters
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB))
	if r1 == 0 {
		return 0
	}
	return int64(pmc.PeakWorkingSetSize)
}

func currentProcessPeakWorkingSetBytes() int64 {
	h, _, _ := procGetCurrentProcess.Call()
	if h == 0 {
		return 0
	}
	return queryHandlePeakWorkingSet(syscall.Handle(h))
}

func runGentleChildAndMeasurePeakRSS(cmd *exec.Cmd) (int64, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: belowNormalPriorityClass,
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var monHandle syscall.Handle
	if cmd.Process != nil && cmd.Process.Pid > 0 {
		h, oErr := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(cmd.Process.Pid))
		if oErr == nil {
			monHandle = h
			defer syscall.CloseHandle(monHandle)
		}
	}
	waitErr := cmd.Wait()
	var peakBytes int64
	if monHandle != 0 {
		peakBytes = queryHandlePeakWorkingSet(monHandle)
	}
	return peakBytes, waitErr
}
