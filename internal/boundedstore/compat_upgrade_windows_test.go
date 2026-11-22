//go:build windows

package boundedstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRollbackFailedSessionStartPreservesJournalOnLockedCopy(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	s, err := OpenDeployment(ctx, root, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	candID := strings.Repeat("a", 48)
	candDir := filepath.Join(root, "stores", candID)
	if err := os.MkdirAll(candDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedPath := filepath.Join(candDir, "locked-session-copy")
	if err := os.WriteFile(lockedPath, []byte("candidate copy bytes"), 0o600); err != nil {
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
	defer windows.CloseHandle(handle)

	j := UpgradeJournal{
		Schema:    UpgradeJournalSchema,
		ID:        strings.Repeat("b", 48),
		SourceID:  s.StoreID(),
		TargetID:  candID,
		SessionID: strings.Repeat("c", 48),
		Phase:     UpgradePhaseCopying,
		Copies: []UpgradeCopy{
			{ID: s.StoreID(), Role: CopyRoleSourceRetained, State: CopyStateActive},
			{ID: candID, Role: CopyRoleCandidate, State: CopyStateAllocated},
		},
	}
	if err := WriteUpgradeJournal(root, j); err != nil {
		t.Fatal(err)
	}
	s.rollbackFailedSessionStart(candID, j.SessionID, false)

	jAfter, err := ReadUpgradeJournal(root)
	if err != nil {
		t.Fatalf("R8-3 rollbackFailedSessionStart removed upgrade.json while locked copy remained: %v", err)
	}
	foundDeleting := false
	for _, c := range jAfter.Copies {
		if c.ID == candID && c.State == CopyStateDeleting {
			foundDeleting = true
		}
	}
	if !foundDeleting {
		t.Fatalf("expected CopyStateDeleting preserved in upgrade.json, got %+v", jAfter.Copies)
	}
	if _, err := os.Stat(lockedPath); errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected locked file to still exist")
	}
}
