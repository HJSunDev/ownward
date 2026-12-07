package boundedstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

func TestControlAuthorityAutoInitializesSystemSecretAndInstanceID(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(ctx, dbPath, deploymentOptions().Options)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	a, e := s.OpenControlAuthority(ctx, contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      "composition",
		ActiveKernelGeneration: "kernel",
	})
	if e != nil {
		t.Fatal(e)
	}
	c := informationcontrol.New(a)
	if c.SystemID() == "" {
		t.Fatal("expected auto-initialized SystemID")
	}
	st := c.State()
	if len(st.ConfirmSecret) != 64 {
		t.Fatalf("expected 64-hex confirm_secret, got %d", len(st.ConfirmSecret))
	}
	instID, err := s.InstanceID(ctx)
	if err != nil || len(instID) == 0 {
		t.Fatalf("expected non-empty instance_id, got %q (%v)", instID, err)
	}

	var buf bytes.Buffer
	if e = a.ExportControl(ctx, &buf); e != nil {
		t.Fatal(e)
	}
	var exported contract.ControlState
	if e = json.Unmarshal(buf.Bytes(), &exported); e != nil {
		t.Fatal(e)
	}
	if e = exported.Validate(); e != nil {
		t.Fatal(e)
	}
	if exported.InformationControl == nil || exported.InformationControl.SystemID != c.SystemID() {
		t.Fatalf("unexpected exported system ID: %+v", exported)
	}
}

func TestControlPurgeAndTargetRevisionGuard(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, e := OpenDeployment(ctx, root, deploymentOptions())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	a, e := s.OpenControlAuthority(ctx, contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "c", ActiveKernelGeneration: "k"})
	if e != nil {
		t.Fatal(e)
	}
	c := informationcontrol.New(a)
	for rev := uint64(1); rev <= 4; rev++ {
		op := operation(fmt.Sprintf("seed-asset-%d", rev))
		w := stageTest(t, s, op, "asset", fmt.Sprintf("revision %d", rev), rev)
		if rev > 1 {
			w.ExpectedRevision = rev - 1
		}
		if e = s.Publish(ctx, receipt(op, w), []AssetWrite{w}); e != nil {
			t.Fatal(e)
		}
	}

	bound, finish, e := c.Begin(ctx, contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	bound, e = s.BeginAccess(bound, "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}

	// Stale revision 3 must be rejected without hiding revision 4.
	if _, e = s.Purge(bound, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "asset", ExpectedRevision: 3}},
	}); !errors.Is(e, contract.ErrPurgeScopeChanged) {
		t.Fatalf("expected ErrPurgeScopeChanged on stale target revision 3, got %v", e)
	}
	if _, e = s.ReadAssetMeta(ctx, "asset", 0); e != nil {
		t.Fatal("stale purge altered live asset:", e)
	}

	// Current revision 4 direct purge commits barrier immediately and hides asset.
	rec, e := s.Purge(bound, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "asset", ExpectedRevision: 4}},
	})
	if e != nil || (rec.State != "cleaning" && rec.State != "completed") {
		t.Fatalf("purge execute failed: %+v %v", rec, e)
	}
	if fErr := finish(); fErr != nil {
		t.Fatalf("finish after purge failed: %v", fErr)
	}
	if _, e = s.ReadAssetMeta(ctx, "asset", 0); !errors.Is(e, ErrNotFound) {
		t.Fatal("purge left asset visible:", e)
	}
}
