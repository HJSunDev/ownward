//go:build windows

package boundedstore

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestReplaceFileDurableSurvivesConcurrentWindowsReaders(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "descriptor.json")
	if err := os.WriteFile(target, []byte(`{"gen":0}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			_, _ = os.ReadFile(target)
		}
	}()
	defer func() {
		stop.Store(true)
		<-done
	}()

	time.Sleep(5 * time.Millisecond)
	for i := 1; i <= 100; i++ {
		tmp := filepath.Join(dir, fmt.Sprintf(".tmp-%d", i))
		if err := os.WriteFile(tmp, []byte(fmt.Sprintf(`{"gen":%d}`, i)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ReplaceFileDurable(tmp, target); err != nil {
			t.Fatalf("ReplaceFileDurable failed under concurrent os.ReadFile at iteration %d: %v", i, err)
		}
	}
}

func TestReplaceFileDurableFailsClosedOnPersistentLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "locked.json")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	ptr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	tmp := filepath.Join(dir, "next.tmp")
	if err := os.WriteFile(tmp, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFileDurable(tmp, target); err == nil {
		t.Fatal("expected ReplaceFileDurable to fail closed while target is persistently locked")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "original" {
		t.Fatalf("locked target was unexpectedly altered: got=%q err=%v", string(got), err)
	}
}
