//go:build windows

package boundedstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestR18_TemporarySnapshotCleanupFailureRetainsControlledCopyLedger(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dc := CurrentDataContract("test-cap", "emb_r18_snapshot_cleanup", 4)
	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: testCompatBudget(t), PauseMaintenance: true},
		Initialize: func(c context.Context, s *Store, _ string) error {
			_, e := s.OpenControlAuthority(c, testControlInitial("comp-old", "kernel-old"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return e
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const text = "SYNTHETIC_R18_FORGOTTEN_SNAPSHOT_PLAINTEXT"
	asset := publishTestAsset(t, s, "r18-snap-asset", text)

	var snapshotPath string
	var handle windows.Handle
	locked := false
	defer func() {
		if locked {
			_ = windows.CloseHandle(handle)
		}
	}()
	s.upgradeSessionBeforeCopyHook = func() {
		var id string
		if e := s.writer.QueryRowContext(ctx, "SELECT id FROM controlled_copies LIMIT 1").Scan(&id); e != nil {
			t.Fatal(e)
		}
		var e error
		snapshotPath, e = s.copyPath(id)
		if e != nil {
			t.Fatal(e)
		}
		ptr, e := windows.UTF16PtrFromString(snapshotPath)
		if e != nil {
			t.Fatal(e)
		}
		handle, e = windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
		if e != nil {
			t.Fatal(e)
		}
		locked = true
	}

	if _, err := s.StartUpgradeSession(ctx, UpgradeJournal{
		SourceComposition:      "comp-old",
		SourceKernelGeneration: "kernel-old",
		TargetComposition:      "comp-new",
		TargetKernelGeneration: "kernel-new",
		SourceContract:         dc,
		TargetContract:         dc,
	}); err != nil {
		t.Fatal(err)
	}

	var tracked int
	var trackedState string
	if err := s.writer.QueryRowContext(ctx, "SELECT count(*), coalesce(min(state),'') FROM controlled_copies").Scan(&tracked, &trackedState); err != nil {
		t.Fatal(err)
	}
	if tracked != 1 || trackedState != "building" {
		t.Fatalf("R17-4 violated: expected failed temp snapshot to remain tracked as building, got count=%d state=%q", tracked, trackedState)
	}

	if err := s.StageForget(ctx, "r18-forget-snap", []ForgetTarget{{ID: asset.ID, Revision: asset.Revision}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitForget(ctx, "r18-forget-snap"); err != nil {
		t.Fatal(err)
	}
	if drainErr := s.DrainMaintenance(ctx); drainErr == nil {
		t.Fatal("R17-4 violated: DrainMaintenance succeeded while locked snapshot copy remained on disk")
	}
	state, err := s.ForgetState(ctx, "r18-forget-snap")
	if err != nil {
		t.Fatal(err)
	}
	if state == "complete" {
		t.Fatal("R17-4 violated: forget marked complete while orphan snapshot copy still contained plaintext")
	}

	// Release lock -> DrainMaintenance must physically delete snapshot, clear ledger, and complete forget!
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	locked = false
	if err := s.DrainMaintenance(ctx); err != nil {
		t.Fatalf("DrainMaintenance failed after releasing snapshot lock: %v", err)
	}
	state, err = s.ForgetState(ctx, "r18-forget-snap")
	if err != nil || state != "complete" {
		t.Fatalf("expected forget complete after snapshot cleanup, got state=%q err=%v", state, err)
	}
	if raw, readErr := os.ReadFile(snapshotPath); !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("snapshot copy survived cleanup (contains=%v err=%v)", bytes.Contains(raw, []byte(text)), readErr)
	}
}
