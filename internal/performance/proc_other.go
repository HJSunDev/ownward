//go:build !windows

package performance

import (
	"os/exec"
	"runtime"
	"runtime/debug"
)

func ApplyGentleResourcePolicy(maxProcs int, memLimitBytes int64) string {
	if maxProcs > 0 {
		runtime.GOMAXPROCS(maxProcs)
	}
	if memLimitBytes > 0 {
		debug.SetMemoryLimit(memLimitBytes)
	}
	return "NORMAL"
}

func currentProcessPeakWorkingSetBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}

func runGentleChildAndMeasurePeakRSS(cmd *exec.Cmd) (int64, error) {
	err := cmd.Run()
	return 0, err
}
