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

func TestControlForgetProposalAndTargetRevisionGuard(t *testing.T) {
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

	// Stale revision 3 must be rejected at proposal time without hiding revision 4.
	if _, e = s.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "forget-stale",
		Targets: []contract.AssetVersion{{ID: "asset", Revision: 3}},
	}); e == nil {
		t.Fatal("accepted stale target revision 3")
	}
	if _, e = s.ReadAssetMeta(ctx, "asset", 0); e != nil {
		t.Fatal("stale proposal altered live asset:", e)
	}

	// Current revision 4 proposal + confirm_code approval commits barrier and hides asset.
	prop, e := s.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "forget-current",
		Targets: []contract.AssetVersion{{ID: "asset", Revision: 4}},
	})
	if e != nil || prop.Status != "awaiting_owner_confirmation" {
		t.Fatalf("propose failed: %+v %v", prop, e)
	}
	// Pure proposal MUST NOT hide live asset!
	if _, e = s.ReadAssetMeta(ctx, "asset", 0); e != nil {
		t.Fatalf("pure proposal prematurely hid live asset: %v", e)
	}

	bound, finish, e := c.Begin(ctx, contract.ManagePermission)
	if e != nil {
		t.Fatal(e)
	}
	bound, e = s.BeginAccess(bound, "", contract.ManagePermission)
	if e != nil {
		t.Fatal(e)
	}
	detail, e := s.InspectForgetProposal(bound, "forget-current", nil)
	if e != nil || detail.ConfirmCode == "" {
		t.Fatalf("inspect proposal failed: %+v %v", detail, e)
	}
	decided, e := s.DecideForget(bound, "forget-current", true, detail.ConfirmCode, nil)
	if e != nil || (decided.Status != "stopping" && decided.Status != "cleaning") {
		t.Fatalf("decide forget failed: %+v %v", decided, e)
	}
	_ = finish()
	if _, e = s.ReadAssetMeta(ctx, "asset", 0); !errors.Is(e, ErrNotFound) {
		t.Fatal("approved forget left asset visible:", e)
	}
}
