package informationcontrol_test

import (
	"errors"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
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
	b, err := p.Create(ctx, contract.CreateInput{Content: "second purge target alpha 1234 omega"})
	if err != nil {
		t.Fatal(err)
	}

	beforeDelRev := c.State().InformationControl.DeletionRevision

	// Passing status-only OperationID on execute MUST be rejected immediately!
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "query-only-field",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 1}},
	}); err == nil {
		t.Fatal("expected execute with operation_id to be rejected")
	}

	// Stale expected_revision MUST fail with ErrPurgeScopeChanged without bumping DeletionRevision!
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "stale-rev-purge",
		Scope:             contract.PurgeScopeAsset,
		Targets:           []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 99}},
	}); !errors.Is(err, contract.ErrPurgeScopeChanged) {
		t.Fatalf("expected ErrPurgeScopeChanged on stale revision, got %v", err)
	}
	if gotDelRev := c.State().InformationControl.DeletionRevision; gotDelRev != beforeDelRev {
		t.Fatalf("failed Purge bumped DeletionRevision from %d to %d", beforeDelRev, gotDelRev)
	}

	// Execute valid Purge on A with ClientOperationID -> bumps DeletionRevision once; exact replay returns idempotent receipt;
	// reusing same ClientOperationID with different target B or different spans fails with ErrPurgeConflict!
	rec1, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-purge-op",
		Scope:             contract.PurgeScopeAsset,
		Targets:           []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recReplay, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-purge-op",
		Scope:             contract.PurgeScopeAsset,
		Targets:           []contract.PurgeTarget{{ID: a.Information.ID, ExpectedRevision: 1}},
	})
	if err != nil || recReplay.OperationID != rec1.OperationID || recReplay.BarrierDeletionEpoch != rec1.BarrierDeletionEpoch {
		t.Fatalf("expected idempotent replay receipt, got %+v vs %+v (err=%v)", recReplay, rec1, err)
	}
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-purge-op",
		Scope:             contract.PurgeScopeAsset,
		Targets:           []contract.PurgeTarget{{ID: b.Information.ID, ExpectedRevision: 1}},
	}); !errors.Is(err, contract.ErrPurgeConflict) {
		t.Fatalf("expected ErrPurgeConflict on mismatched target reuse of client_operation_id, got %v", err)
	}

	// Span-level conflict check on ClientOperationID: changing spans/replacement MUST also conflict!
	span1, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               b.Information.ID,
			ExpectedRevision: 1,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[X]"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	spanReplay, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               b.Information.ID,
			ExpectedRevision: 1,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[X]"}},
		}},
	})
	if err != nil || spanReplay.OperationID != span1.OperationID {
		t.Fatalf("expected idempotent span_redact replay, got %+v vs %+v (err=%v)", spanReplay, span1, err)
	}
	if _, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "idempotent-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               b.Information.ID,
			ExpectedRevision: 2,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "omega"}, Replacement: "[X]"}},
		}},
	}); !errors.Is(err, contract.ErrPurgeConflict) {
		t.Fatalf("expected ErrPurgeConflict on mismatched spans reuse of client_operation_id, got %v", err)
	}
}
