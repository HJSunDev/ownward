package informationcontrol_test

import (
	"errors"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

func TestPurgeIdempotencyConflictAndRevisionFence(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()

	a, err := p.Create(ctx, contract.CreateInput{Content: "first purge target"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Create(ctx, contract.CreateInput{Content: "second purge target"})
	if err != nil {
		t.Fatal(err)
	}

	beforeDelRev := c.State().InformationControl.DeletionRevision

	// Stale expected_revision MUST fail with ErrPurgeScopeChanged without bumping DeletionRevision!
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "stale-rev-purge",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 99}},
	}); !errors.Is(err, contract.ErrPurgeScopeChanged) {
		t.Fatalf("expected ErrPurgeScopeChanged on stale revision, got %v", err)
	}
	if gotDelRev := c.State().InformationControl.DeletionRevision; gotDelRev != beforeDelRev {
		t.Fatalf("failed Purge bumped DeletionRevision from %d to %d", beforeDelRev, gotDelRev)
	}

	// Execute valid Purge on A -> bumps DeletionRevision once; exact replay returns idempotent receipt;
	// reusing same OperationID with different target B fails with ErrPurgeConflict!
	rec1, err := p.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "idempotent-purge-op",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recReplay, err := p.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "idempotent-purge-op",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 1}},
	})
	if err != nil || recReplay.OperationID != rec1.OperationID || recReplay.BarrierDeletionEpoch != rec1.BarrierDeletionEpoch {
		t.Fatalf("expected idempotent replay receipt, got %+v vs %+v (err=%v)", recReplay, rec1, err)
	}
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "idempotent-purge-op",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: b.Information.ID, ExpectedRevision: 1}},
	}); !errors.Is(err, contract.ErrPurgeConflict) {
		t.Fatalf("expected ErrPurgeConflict on mismatched target reuse of operation_id, got %v", err)
	}
}
