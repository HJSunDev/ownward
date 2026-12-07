package informationcontrol_test

import (
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

func TestInformationBasisReflectsCurateAndPurgeBarriers(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()
	created, err := p.Create(ctx, contract.CreateInput{Content: "可核对的信息"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.ReadInformation(ctx, created.Information.ID)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status != "unchanged" {
		t.Fatal(checks, err)
	}

	// Curate(quiet) only changes retrieval tier; authoritative basis remains unchanged!
	if _, err := p.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionQuiet,
		Targets: []contract.CurateTarget{{ID: created.Information.ID, ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	checks, err = p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status != "unchanged" {
		t.Fatalf("Curate(quiet) invalidated basis unexpectedly: %+v %v", checks, err)
	}

	// Curate(remove) archives the asset -> active basis is no longer usable as unchanged!
	remRes, err := p.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: created.Information.ID, ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	checks, err = p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status == "unchanged" {
		t.Fatalf("archived asset basis still reported unchanged: %+v %v", checks, err)
	}

	// Restore and then Purge(asset) -> basis immediately turns unavailable with empty SourceID!
	if _, err := p.Curate(ctx, contract.CurateRequest{
		Action:    contract.CurateActionRestore,
		ArchiveOp: remRes.ArchiveOp,
	}); err != nil {
		t.Fatal(err)
	}
	_ = executePurgeAssetForTest(t, p, ctx, "purge-source", []contract.PurgeTarget{{ID: created.Information.ID, ExpectedRevision: 1}})
	checks, err = p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status != "unavailable" || checks[0].SourceID != "" {
		t.Fatal(checks, err)
	}
}
