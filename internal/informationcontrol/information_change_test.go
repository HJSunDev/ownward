package informationcontrol_test

import (
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

func TestInformationBasisReflectsForgetBarrier(t *testing.T) {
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
	// Pure proposal does NOT invalidate basis yet.
	if _, err := p.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "forget-source",
		Targets: []contract.AssetVersion{{ID: created.Information.ID, Revision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	checks, err = p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status != "unchanged" {
		t.Fatalf("pure proposal invalidated basis prematurely: %+v %v", checks, err)
	}
	// Approved forget immediately turns basis status to unavailable with empty SourceID!
	_ = approveForgetForTest(t, env, p, ctx, "forget-source", []contract.AssetVersion{{ID: created.Information.ID, Revision: 1}})
	checks, err = p.CheckInformation(ctx, []string{r.Basis})
	if err != nil || checks[0].Status != "unavailable" || checks[0].SourceID != "" {
		t.Fatal(checks, err)
	}
}
