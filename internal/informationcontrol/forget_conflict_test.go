package informationcontrol_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

func TestForgetStaleAndConflictGuards(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()

	value, e := p.Create(ctx, contract.CreateInput{Content: "before edit"})
	if e != nil {
		t.Fatal(e)
	}
	other, e := p.Create(ctx, contract.CreateInput{Content: "other asset"})
	if e != nil {
		t.Fatal(e)
	}

	// Same op_id with mismatched targets MUST fail with ErrForgetConflict at both propose and decide!
	if _, e := p.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "same-op",
		Targets: []contract.AssetVersion{{ID: value.Information.ID, Revision: 1}},
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := p.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "same-op",
		Targets: []contract.AssetVersion{{ID: other.Information.ID, Revision: 1}},
	}); !errors.Is(e, contract.ErrForgetConflict) {
		t.Fatalf("expected ErrForgetConflict on mismatched propose targets, got %v", e)
	}
	if _, e := p.DecideForgetTargets(ctx, "same-op", false, "", []contract.AssetVersion{{ID: other.Information.ID, Revision: 1}}); !errors.Is(e, contract.ErrForgetConflict) {
		t.Fatalf("expected ErrForgetConflict on mismatched decide targets, got %v", e)
	}

	// Updating asset to revision 2 rejects stale revision 1 proposal without altering deletion_revision!
	newText := "after edit"
	if _, e = p.Update(ctx, contract.UpdateInput{ID: value.Information.ID, ExpectedRevision: 1, Content: &newText}); e != nil {
		t.Fatal(e)
	}
	before := c.State().InformationControl.DeletionRevision
	if _, e := p.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "stale-forget",
		Targets: []contract.AssetVersion{{ID: value.Information.ID, Revision: 1}},
	}); e == nil {
		t.Fatal("stale revision proposal was accepted")
	}
	got, e := p.Read(ctx, value.Information.ID)
	if e != nil || got.Content != newText || c.State().InformationControl.DeletionRevision != before {
		t.Fatal("failed scope altered current authority", got, e)
	}
}

func TestPermanentlyInvalidForgetRequestsAreNotQueued(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()

	var oversized []contract.AssetVersion
	for i := 0; i <= contract.MaxForgetTargets; i++ {
		oversized = append(oversized, contract.AssetVersion{ID: fmt.Sprintf("asset-%d", i), Revision: 1})
	}
	before := c.State().Revision
	for _, req := range []contract.ForgetRequest{
		{ID: "", Targets: []contract.AssetVersion{{ID: "a1", Revision: 1}}},
		{ID: "empty-targets", Targets: nil},
		{ID: "oversized-forget", Targets: oversized},
	} {
		if _, e := p.ProposeForget(ctx, req); e == nil {
			t.Fatal("invalid forget request accepted", req.ID)
		}
		if req.ID != "" {
			if _, e := p.ForgetStatus(ctx, req.ID); e == nil {
				t.Fatal("invalid request retained", req.ID)
			}
		}
	}
	if c.State().Revision != before {
		t.Fatal("invalid requests mutated authority")
	}
}
