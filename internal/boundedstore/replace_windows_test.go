//go:build windows

package boundedstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/domain"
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

func openWinReadLockHandle(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile(%s): %v", path, err)
	}
	return h
}

func TestB1R4WindowsRestoreCleanupFailurePreservesOwnershipAcrossAllExits(t *testing.T) {
	ctx := context.Background()
	opts := deploymentOptions()
	opts.Initialize = func(ctx context.Context, s *Store, _ string) error {
		_, e := s.OpenControlAuthority(ctx, testControlInitial("comp-win-r4", "kern-win-r4"))
		return e
	}
	src, err := OpenDeployment(ctx, t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	putRetrievalAsset(t, src, domain.Information{ID: "sample-item-01", Revision: 1, Content: "alpha omega"})
	archive := filepath.Join(t.TempDir(), "backup-win-r4.zip")
	if err := src.ExportArchive(ctx, archive); err != nil {
		t.Fatal(err)
	}
	meta, _, err := readArchiveManifest(archive)
	if err != nil {
		t.Fatal(err)
	}

	// Exit 1 (Initial failure) + Exit 2 (Resumed-journal failure):
	// Hold staged ownward.sqlite with FILE_SHARE_READ (no FILE_SHARE_DELETE) so removeOwnedStage fails on normal error exit.
	destination := t.TempDir()
	injected1 := errors.New("stage validation failure 1")
	var h1 windows.Handle
	var stage1 string
	_, err = RestoreArchiveWithOptions(ctx, archive, destination, RestoreOptions{
		Options: Options{Budget: testCompatBudget(t)},
		afterStagePrepared: func(stagePath, dbpath string) error {
			stage1 = stagePath
			h1 = openWinReadLockHandle(t, dbpath)
			return injected1
		},
	})
	if !errors.Is(err, injected1) {
		if h1 != 0 {
			_ = windows.CloseHandle(h1)
		}
		t.Fatalf("expected errors.Is(err, injected1), got: %v", err)
	}
	if e := windows.CloseHandle(h1); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(stage1); e != nil {
		t.Fatalf("expected locked stage1 to remain on disk: %v", e)
	}
	var j1 restoreJournal
	if e := readSmallJSON(filepath.Join(destination, "restore.json"), &j1); e != nil || j1.Archive != meta || j1.Stage != filepath.Base(stage1) {
		t.Fatalf("initial cleanup failure lost {Archive, Stage} ownership in restore.json: j=%+v err=%v", j1, e)
	}

	// Exit 2: Retry on existing restore.json cleans stage1, creates stage2, then fails while h2 holds stage2/ownward.sqlite!
	injected2 := errors.New("stage validation failure 2")
	var h2 windows.Handle
	var stage2 string
	_, err = RestoreArchiveWithOptions(ctx, archive, destination, RestoreOptions{
		Options: Options{Budget: testCompatBudget(t)},
		afterStagePrepared: func(stagePath, dbpath string) error {
			stage2 = stagePath
			h2 = openWinReadLockHandle(t, dbpath)
			return injected2
		},
	})
	if !errors.Is(err, injected2) {
		if h2 != 0 {
			_ = windows.CloseHandle(h2)
		}
		t.Fatalf("expected errors.Is(err, injected2), got: %v", err)
	}
	if e := windows.CloseHandle(h2); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(stage1); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("expected stage1 cleaned during resumed attempt, stat err=%v", e)
	}
	if _, e := os.Stat(stage2); e != nil {
		t.Fatalf("expected locked stage2 to remain on disk: %v", e)
	}
	var j2 restoreJournal
	if e := readSmallJSON(filepath.Join(destination, "restore.json"), &j2); e != nil || j2.Archive != meta || j2.Stage != filepath.Base(stage2) {
		t.Fatalf("resumed cleanup failure wiped Stage in restore.json: j=%+v err=%v", j2, e)
	}
	if _, e := RestoreArchive(ctx, archive, destination, Options{Budget: testCompatBudget(t)}); e != nil {
		t.Fatalf("same-backup retry after resumed cleanup failure failed: %v", e)
	}
	if _, e := os.Stat(filepath.Join(destination, "restore.json")); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("expected restore.json removed after successful retry, got %v", e)
	}

	// Exit 3 (Partial durable install failure: durableInstallStarted == true):
	destPartial := t.TempDir()
	if e := writeDurableJSON(filepath.Join(destPartial, "restore.json"), restoreJournal{Archive: meta}); e != nil {
		t.Fatal(e)
	}
	installedDB := filepath.Join(destPartial, "stores", meta.ID, "ownward.sqlite")
	if e := os.MkdirAll(filepath.Dir(installedDB), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(installedDB, []byte("partial prior install"), 0o600); e != nil {
		t.Fatal(e)
	}
	hDest := openWinReadLockHandle(t, installedDB)
	var hStageLock windows.Handle
	var stage3 string
	_, err = RestoreArchiveWithOptions(ctx, archive, destPartial, RestoreOptions{
		Options: Options{Budget: testCompatBudget(t)},
		afterStagePrepared: func(stagePath, _ string) error {
			stage3 = stagePath
			stageLockFile := filepath.Join(stagePath, ".ownward.lock")
			if e := os.WriteFile(stageLockFile, []byte("hold"), 0o600); e != nil {
				return e
			}
			hStageLock = openWinReadLockHandle(t, stageLockFile)
			return nil
		},
	})
	if err == nil {
		_ = windows.CloseHandle(hStageLock)
		_ = windows.CloseHandle(hDest)
		t.Fatal("expected partial durable install to fail while installedDB is locked")
	}
	_ = windows.CloseHandle(hStageLock)
	_ = windows.CloseHandle(hDest)
	var j3 restoreJournal
	if e := readSmallJSON(filepath.Join(destPartial, "restore.json"), &j3); e != nil || j3.Archive != meta || j3.Stage != filepath.Base(stage3) {
		t.Fatalf("partial durable install cleanup failure wiped Stage in restore.json: j=%+v err=%v", j3, e)
	}
	if _, e := RestoreArchive(ctx, archive, destPartial, Options{Budget: testCompatBudget(t)}); e != nil {
		t.Fatalf("same-backup retry after partial durable install cleanup failure failed: %v", e)
	}
	if matches, _ := filepath.Glob(filepath.Join(destPartial, ".restore-staging-*")); len(matches) != 0 {
		t.Fatalf("leftover staging dirs after partial-install recovery: %v", matches)
	}
}
