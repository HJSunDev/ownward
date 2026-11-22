//go:build windows

package assembly

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"golang.org/x/sys/windows"
)

func TestRollbackBeforePublishPreservesLedgerOnWindowsLockedCopy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := strings.Repeat("1", 48)
	dst := strings.Repeat("2", 48)
	dir := filepath.Join(root, "stores", dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedPath := filepath.Join(dir, "locked-copy-file")
	if err := os.WriteFile(lockedPath, []byte("private copy content"), 0o600); err != nil {
		t.Fatal(err)
	}
	wp, err := windows.UTF16PtrFromString(lockedPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(wp, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
	}()

	j := boundedstore.UpgradeJournal{
		Schema:   boundedstore.UpgradeJournalSchema,
		ID:       strings.Repeat("3", 48),
		SourceID: src,
		TargetID: dst,
		Phase:    boundedstore.UpgradePhaseVerifying,
		Copies: []boundedstore.UpgradeCopy{
			{ID: src, Role: boundedstore.CopyRoleSourceRetained, State: boundedstore.CopyStateActive},
			{ID: dst, Role: boundedstore.CopyRoleCandidate, State: boundedstore.CopyStateReady},
		},
	}
	if err := boundedstore.WriteUpgradeJournal(root, j); err != nil {
		t.Fatal(err)
	}
	if err := boundedstore.WriteIsolationMarker(root, boundedstore.UpgradingMarkerFormat, dst); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 while file handle is locked -> MUST return error, KEEP upgrade.json (deleting), KEEP upgrading-v1!
	if err := rollbackBeforePublish(ctx, UpgradeRequest{DataDir: root}, j, nil); err == nil {
		t.Fatal("R8-3 expected rollbackBeforePublish error while copy file is locked")
	}
	jAfter, err := boundedstore.ReadUpgradeJournal(root)
	if err != nil {
		t.Fatalf("R8-3 upgrade.json erased while locked copy survived: %v", err)
	}
	if jAfter.Phase != boundedstore.UpgradePhaseRollingBack {
		t.Fatalf("expected Phase=rolling_back preserved, got %+v", jAfter)
	}
	foundDeleting := false
	for _, c := range jAfter.Copies {
		if c.ID == dst && c.State == boundedstore.CopyStateDeleting {
			foundDeleting = true
		}
	}
	if !foundDeleting {
		t.Fatalf("expected locked copy state=deleting preserved in journal: %+v", jAfter.Copies)
	}
	markerBytes, err := os.ReadFile(filepath.Join(root, "assets", "manifest.json"))
	if err != nil || !strings.Contains(string(markerBytes), boundedstore.UpgradingMarkerFormat) {
		t.Fatalf("R8-3 upgrading-v1 marker prematurely cleared while locked copy remained: %s err=%v", string(markerBytes), err)
	}

	// Release handle -> retry rollbackBeforePublish MUST finish cleanly, delete copy, restore retired-v1, remove upgrade.json!
	closed = true
	_ = windows.CloseHandle(handle)
	if err := rollbackBeforePublish(ctx, UpgradeRequest{DataDir: root}, jAfter, nil); err != nil {
		t.Fatalf("retry rollbackBeforePublish after unlocking failed: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy dir survived retry rollback: %v", err)
	}
	if _, err := os.Stat(boundedstore.UpgradeJournalPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade.json survived completed rollback: %v", err)
	}
	markerFinal, err := os.ReadFile(filepath.Join(root, "assets", "manifest.json"))
	if err != nil || !strings.Contains(string(markerFinal), boundedstore.ActiveMarkerFormat) {
		t.Fatalf("expected %s restored after clean rollback, got %s err=%v", boundedstore.ActiveMarkerFormat, string(markerFinal), err)
	}
}
