//go:build windows

package boundedstore

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

var windowsReplaceBackoff = []time.Duration{
	1 * time.Millisecond,
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	15 * time.Millisecond,
	25 * time.Millisecond,
	40 * time.Millisecond,
	50 * time.Millisecond,
	50 * time.Millisecond,
	50 * time.Millisecond,
	50 * time.Millisecond,
	50 * time.Millisecond,
	50 * time.Millisecond,
}

func replaceDurable(from, to string) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	err = windows.MoveFileEx(a, b, flags)
	for i := 0; err != nil && i < len(windowsReplaceBackoff); i++ {
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		time.Sleep(windowsReplaceBackoff[i])
		err = windows.MoveFileEx(a, b, flags)
	}
	return err
}

// publishNoOverwrite publishes from -> to atomically on the same volume without
// overwriting an existing target. It uses os.Link on NTFS/ReFS and falls back to
// MoveFileEx without MOVEFILE_REPLACE_EXISTING on volumes without hard links.
func publishNoOverwrite(from, to string) error {
	if err := os.Link(from, to); err == nil {
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return err
	}
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH)
	if err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return os.ErrExist
		}
		return fmt.Errorf("当前卷不支持同卷原子防覆盖发布，请先导出至本地卷再拷贝: %w", err)
	}
	return nil
}
