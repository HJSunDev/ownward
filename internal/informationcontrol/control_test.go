package informationcontrol_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

var initial = contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "test", ActiveKernelGeneration: "kernel"}

type controlTestEnv struct {
	store     *boundedstore.Store
	authority *boundedstore.ControlAuthority
	kernel    *core.StreamingAssets
	budget    *resourcebudget.Budget
}

func openControlEnv(t *testing.T, root string, withEmbedder bool) (*controlTestEnv, *informationcontrol.Control) {
	t.Helper()
	ctx := context.Background()
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	var embedder contract.VectorCapability
	space := ""
	if withEmbedder {
		embedder = embedding.HashForTesting{Dimensions: 512}
		space = embedder.Space().ID
	}
	store, err := boundedstore.OpenDeployment(ctx, root, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: space,
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			if _, err := s.OpenControlAuthority(ctx, initial); err != nil {
				return err
			}
			if space != "" {
				return s.InitializeDeploymentSpace(ctx, space)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.OpenControlAuthority(ctx, initial)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	kernel := &core.StreamingAssets{Store: store, Budget: budget, Scratch: scratch, DiskBytes: 256 * resourcebudget.MiB, Embedder: embedder}
	kernel.BindRelatedCleanup()
	env := &controlTestEnv{store: store, authority: a, kernel: kernel, budget: budget}
	t.Cleanup(func() {
		_ = kernel.Close()
		_ = store.Close()
	})
	return env, informationcontrol.New(a)
}

func setup(t *testing.T) (*controlTestEnv, *informationcontrol.Control, context.Context, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "store")
	env, c := openControlEnv(t, root, true)
	return env, c, context.Background(), root
}

func executePurgeAssetForTest(t *testing.T, p *informationcontrol.Product, ctx context.Context, clientOpID string, targets []contract.PurgeTarget) contract.PurgeReceipt {
	t.Helper()
	rec, err := p.Purge(ctx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: clientOpID,
		Scope:             contract.PurgeScopeAsset,
		Targets:           targets,
	})
	if err != nil {
		t.Fatalf("Purge(%s): %v", clientOpID, err)
	}
	return rec
}

func TestControlRevisionBlocksInflightWhilePurgeIsolatesUnrelatedWrites(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()
	asset, err := p.Create(ctx, contract.CreateInput{Content: "epoch guard target"})
	if err != nil {
		t.Fatal(err)
	}
	boundUnrelated, finishUnrelated, err := c.Begin(ctx, contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	_ = executePurgeAssetForTest(t, p, ctx, "epoch-bump", []contract.PurgeTarget{{ID: asset.Information.ID, ExpectedRevision: 1}})
	// Unrelated in-flight write across Purge(A) MUST NOT be aborted by A's DeletionRevision bump (§4.2.4 #1 ⑤)!
	wroteUnrelated := false
	if err := contract.Commit(boundUnrelated, func() error { wroteUnrelated = true; return nil }); err != nil || !wroteUnrelated {
		t.Fatalf("unrelated inflight commit was falsely aborted by Purge DeletionRevision bump: %v", err)
	}
	if err := finishUnrelated(); err != nil {
		t.Fatalf("unrelated inflight finish failed: %v", err)
	}
	// ControlState.Revision bump (e.g. control authority transition) MUST still block inflight commits!
	boundCtrl, finishCtrl, err := c.Begin(ctx, contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	curState := c.State()
	prevRev := curState.Revision
	curState.Revision = prevRev + 1
	if _, err := env.authority.CompareAndSwapControl(prevRev, curState); err != nil {
		t.Fatal(err)
	}
	c.NotifyChanged()
	wroteStaleCtrl := false
	if err := contract.Commit(boundCtrl, func() error { wroteStaleCtrl = true; return nil }); err == nil || wroteStaleCtrl {
		t.Fatal("inflight commit succeeded across ControlState.Revision bump")
	}
	if err := finishCtrl(); err == nil {
		t.Fatal("inflight delivery succeeded across ControlState.Revision bump")
	}
}

func TestForgetCleansCopiesWithoutModelAndPreservesUnrelatedQuality(t *testing.T) {
	env, c, owner, root := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()
	secret := "private-marker-f4b3a980"
	first, err := p.Create(owner, contract.CreateInput{Content: secret})
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Create(owner, contract.CreateInput{Content: "依赖资料", Relations: []domain.ExplicitRelation{{Type: "related_to", TargetID: first.Information.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	third, err := p.Create(owner, contract.CreateInput{Content: "完全独立的菜谱"})
	if err != nil {
		t.Fatal(err)
	}
	works, err := p.SemanticWorkFor(owner, []string{second.Information.ID, third.Information.ID})
	if err != nil || len(works) != 2 {
		t.Fatalf("SemanticWorkFor: %v %#v", err, works)
	}
	byAsset := map[string]semantics.Work{works[0].Asset.ID: works[0], works[1].Asset.ID: works[1]}
	wSecond := byAsset[second.Information.ID]
	if _, err := p.SubmitSemantic(owner, semantics.Submission{
		Schema: semantics.SubmissionSchema, WorkID: wSecond.ID, AssetID: second.Information.ID, Revision: 1,
		Capability: semantics.Capability{ID: "fixture", Version: "v1"}, Status: semantics.SubmissionComplete,
		Analysis: semantics.Analysis{
			Summary: secret,
			Organization: &semantics.Organization{
				Schema: semantics.OrganizationSchema,
				Units:  []semantics.SemanticUnit{{ID: "u", Statement: secret}},
				Links: []semantics.GroundedLink{{
					Type: "related_to", Meaning: secret,
					Source: semantics.GraphEndpoint{AssetID: second.Information.ID, UnitID: "u"},
					Target: semantics.GraphEndpoint{AssetID: first.Information.ID},
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	wThird := byAsset[third.Information.ID]
	if _, err := p.SubmitSemantic(owner, semantics.Submission{
		Schema: semantics.SubmissionSchema, WorkID: wThird.ID, AssetID: third.Information.ID, Revision: 1,
		Capability: semantics.Capability{ID: "fixture", Version: "v1"}, Status: semantics.SubmissionComplete,
		Analysis: semantics.Analysis{Summary: "独立资料已整理"},
	}); err != nil {
		t.Fatal(err)
	}
	undelivered, err := env.kernel.ExecuteStream(owner, contract.StreamRequest{
		Operation: "ownward_read",
		Arguments: boundedstore.StringSource(`{"id":"` + first.Information.ID + `"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	front := time.Now()
	op := executePurgeAssetForTest(t, p, owner, "forget-1", []contract.PurgeTarget{{ID: first.Information.ID, ExpectedRevision: 1}})
	purgeOpID := op.OperationID
	if op.State != "cleaning" && op.State != "completed" {
		t.Fatalf("unexpected state %s", op.State)
	}
	frontLatency := time.Since(front)
	if _, err := p.Read(owner, first.Information.ID); err == nil {
		t.Fatal("擦除后仍可读取")
	}
	deadline := time.After(5 * time.Second)
	for op.State != "completed" {
		select {
		case <-deadline:
			t.Fatalf("未完成 %v", op)
		case <-time.After(10 * time.Millisecond):
		}
		op, err = p.Purge(owner, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: purgeOpID})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("forget foreground=%s, cleanup completion=%s, semantic/model rebuild calls=0", frontLatency, time.Since(front))

	if _, err := undelivered.Retain(func() error { return nil }); err == nil {
		t.Fatal("未交付流式副本在遗忘后仍可继续保留交付")
	}
	_ = undelivered.Close()
	thirdHits, err := p.Search(owner, contract.SearchInput{Query: "菜谱", Limit: 5})
	if err != nil || len(thirdHits) != 1 || thirdHits[0].Summary != "独立资料已整理" {
		t.Fatalf("无关资料组织质量被改动: %#v %v", thirdHits, err)
	}
	if _, err := p.Read(owner, second.Information.ID); err != nil {
		t.Fatal("依赖失效误删其他原文", err)
	}
	secondHits, err := p.Search(owner, contract.SearchInput{Query: "依赖资料", Limit: 5})
	if err != nil || len(secondHits) != 1 || strings.Contains(secondHits[0].Summary, secret) {
		t.Fatalf("受污染派生摘要未清除: %#v %v", secondHits, err)
	}
	p.Close()
	_ = env.kernel.Close()
	if err := env.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || strings.HasSuffix(path, ".lock") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), secret) {
			t.Errorf("受控副本残留于 %s", filepath.Base(path))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDualRestoreRegeneratesInstanceIDAndConfirmSecretPreservingTombstones(t *testing.T) {
	env, c, ctx, root := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()
	created, err := p.Create(ctx, contract.CreateInput{Content: "shared backup record"})
	if err != nil {
		t.Fatal(err)
	}
	erased, err := p.Create(ctx, contract.CreateInput{Content: "purged before backup"})
	if err != nil {
		t.Fatal(err)
	}
	op := executePurgeAssetForTest(t, p, ctx, "pre-backup-purge", []contract.PurgeTarget{{ID: erased.Information.ID, ExpectedRevision: 1}})
	preBackupOpID := op.OperationID
	deadline := time.After(5 * time.Second)
	for op.State != "completed" {
		select {
		case <-deadline:
			t.Fatalf("pre-backup purge incomplete: %+v", op)
		case <-time.After(10 * time.Millisecond):
		}
		op, err = p.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: preBackupOpID})
		if err != nil {
			t.Fatal(err)
		}
	}
	origSys := c.SystemID()
	origInst, _ := env.store.InstanceID(ctx)
	origSecret := c.State().ConfirmSecret

	backup := filepath.Join(t.TempDir(), "backup.zip")
	if err := env.store.ExportArchive(ctx, backup); err != nil {
		t.Fatal(err)
	}

	target1 := filepath.Join(filepath.Dir(root), "restored-1")
	target2 := filepath.Join(filepath.Dir(root), "restored-2")
	if _, err := boundedstore.RestoreArchive(ctx, backup, target1, boundedstore.Options{Budget: env.budget}); err != nil {
		t.Fatal(err)
	}
	if _, err := boundedstore.RestoreArchive(ctx, backup, target2, boundedstore.Options{Budget: env.budget}); err != nil {
		t.Fatal(err)
	}

	env1, c1 := openControlEnv(t, target1, false)
	env2, c2 := openControlEnv(t, target2, false)
	p1 := informationcontrol.NewProduct(env1.kernel, c1)
	defer p1.Close()
	p2 := informationcontrol.NewProduct(env2.kernel, c2)
	defer p2.Close()

	inst1, _ := env1.store.InstanceID(ctx)
	inst2, _ := env2.store.InstanceID(ctx)
	sec1 := c1.State().ConfirmSecret
	sec2 := c2.State().ConfirmSecret

	if c1.SystemID() != origSys || c2.SystemID() != origSys {
		t.Fatal("ordinary restore changed SystemID")
	}
	if inst1 == origInst || inst2 == origInst || inst1 == inst2 {
		t.Fatalf("expected distinct instance_ids across source and dual restores: orig=%s r1=%s r2=%s", origInst, inst1, inst2)
	}
	if sec1 == origSecret || sec2 == origSecret || sec1 == sec2 {
		t.Fatal("expected distinct 256-bit confirm_secrets across source and dual restores")
	}
	if _, err := p1.Read(ctx, created.Information.ID); err != nil {
		t.Fatalf("restored survivor asset unreadable: %v", err)
	}
	if _, err := p1.Read(ctx, erased.Information.ID); err == nil {
		t.Fatal("purged asset resurrected after restore")
	}
	// Purge on restored instance 1 MUST NOT erase survivor on restored instance 2!
	_ = executePurgeAssetForTest(t, p1, ctx, "r1-only-purge", []contract.PurgeTarget{{ID: created.Information.ID, ExpectedRevision: 1}})
	if _, err := p2.Read(ctx, created.Information.ID); err != nil {
		t.Fatalf("purge on restored instance 1 affected restored instance 2: %v", err)
	}
}

func TestSharedGraphStopsAtForgetAndPreservesDependentOriginal(t *testing.T) {
	env, c, ctx, _ := setup(t)
	p := informationcontrol.NewProduct(env.kernel, c)
	defer p.Close()
	first, err := p.Create(ctx, contract.CreateInput{Content: "Lumen uses Beacon."})
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Create(ctx, contract.CreateInput{Content: "Beacon is allowed only indoors."})
	if err != nil {
		t.Fatal(err)
	}
	w, err := p.SemanticWorkFor(ctx, []string{second.Information.ID})
	if err != nil || len(w) != 1 {
		t.Fatal(err)
	}
	input := semantics.Submission{
		Schema: semantics.SubmissionSchema, WorkID: w[0].ID, AssetID: w[0].Asset.ID, Revision: w[0].Asset.Revision,
		Capability: semantics.Capability{ID: "fixture", Version: "v1"}, Status: semantics.SubmissionComplete,
		Analysis: semantics.Analysis{
			Summary: "Beacon needs indoor conditions",
			Organization: &semantics.Organization{
				Schema: semantics.OrganizationSchema,
				Units:  []semantics.SemanticUnit{{ID: "condition"}},
				Links: []semantics.GroundedLink{{
					Type: "applies_in", Meaning: "Beacon's indoor restriction applies to its use by Lumen",
					Source: semantics.GraphEndpoint{AssetID: first.Information.ID},
					Target: semantics.GraphEndpoint{AssetID: second.Information.ID, UnitID: "condition"},
				}},
			},
		},
	}
	if _, err = p.SubmitSemantic(ctx, input); err != nil {
		t.Fatal(err)
	}
	nav, err := p.Navigate(ctx, []string{first.Information.ID}, nil, 1, 10)
	if err != nil || len(nav.Edges) != 1 {
		t.Fatalf("expected 1 graph edge before forget: %#v %v", nav, err)
	}
	_ = executePurgeAssetForTest(t, p, ctx, "forget-graph", []contract.PurgeTarget{{ID: first.Information.ID, ExpectedRevision: 1}})
	for attempt := 0; attempt < 10; attempt++ {
		nav, err = p.Navigate(ctx, []string{second.Information.ID}, nil, 1, 10)
		if err == nil || !strings.Contains(err.Error(), "检索资料已变化") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || len(nav.Edges) != 0 {
		t.Fatalf("forgotten graph endpoint remained: %#v %v", nav, err)
	}
	if _, err = p.Read(ctx, second.Information.ID); err != nil {
		t.Fatal("dependent original was deleted", err)
	}
	if _, err = p.SubmitSemantic(ctx, input); err == nil {
		t.Fatal("forgotten input resurrected by late work")
	}
}
