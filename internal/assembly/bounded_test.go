package assembly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func executePurgeRuntime(t *testing.T, r *Runtime, ctx context.Context, clientOpID string, targets []contract.PurgeTarget) contract.PurgeReceipt {
	t.Helper()
	rec, err := r.Management().Purge(ctx, contract.PurgeRequest{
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

func TestBoundedRuntimeControlChangesBackupAndReopen(t *testing.T) {
	manifest := testManifest(t, Basic)
	dir := t.TempDir()
	open := func() (*Runtime, error) {
		return openBoundedWith(Request{DataDir: dir, ProductSemantics: Basic}, manifest, productionResources)
	}
	r, e := open()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	ctx := context.Background()
	created, e := r.Product().Create(ctx, contract.CreateInput{Content: "Current original source"})
	if e != nil {
		t.Fatal(e)
	}
	id := created.Information.ID
	reader := r.UnderlyingKernel().(interface {
		ReadInformation(context.Context, string, ...contract.ReadOptions) (contract.InformationRead, error)
	})
	read, e := reader.ReadInformation(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	checker := r.UnderlyingKernel().(interface {
		CheckInformation(context.Context, []string) ([]contract.InformationCheck, error)
	})
	check, e := checker.CheckInformation(ctx, []string{read.Basis})
	if e != nil || len(check) != 1 || check[0].Status != "unchanged" {
		t.Fatal("unchanged basis", check, e)
	}
	content := "Updated original source"
	if _, e = r.Product().Update(ctx, contract.UpdateInput{ID: id, ExpectedRevision: 1, Content: &content, KeepOriginal: true}); e != nil {
		t.Fatal(e)
	}
	withOrig, e := reader.ReadInformation(ctx, id, contract.ReadOptions{IncludeOriginal: true})
	if e != nil || withOrig.Original == nil || withOrig.Original.Content == nil || *withOrig.Original.Content != "Current original source" {
		t.Fatalf("KeepOriginal seam failed: %+v %v", withOrig, e)
	}
	check, e = checker.CheckInformation(ctx, []string{read.Basis})
	if e != nil || check[0].Status != "changed" {
		t.Fatal("changed basis", check, e)
	}
	archive := filepath.Join(t.TempDir(), "backup.zip")
	if e = r.Backup(archive); e != nil {
		t.Fatal(e)
	}
	b, _ := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	restored := filepath.Join(t.TempDir(), "restored")
	if _, e = boundedstore.RestoreArchive(ctx, archive, restored, boundedstore.Options{Budget: b}); e != nil {
		t.Fatal(e)
	}
	if e = r.Close(); e != nil {
		t.Fatal(e)
	}
	r, e = open()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	got, e := r.Product().Read(ctx, id)
	if e != nil || got.Content != content {
		t.Fatal("reopen changed original", got, e)
	}
	op := executePurgeRuntime(t, r, ctx, "forget", []contract.PurgeTarget{{ID: id, ExpectedRevision: 2}})
	if op.State != "cleaning" && op.State != "completed" {
		t.Fatal(op)
	}
	if _, e = r.Product().Read(ctx, id); e == nil {
		t.Fatal("purged source still readable")
	}
}

func TestCrossDerivedSchemaOfflineBackupAndFromScratchRebuild(t *testing.T) {
	ctx := context.Background()
	vecCap := embedding.HashForTesting{Dimensions: 512}
	res := productionResources
	res.openVector = func(string, composition.Manifest) (contract.VectorCapability, error) {
		return vecCap, nil
	}
	manifest := testManifestWithCapabilities(t, Collaborative, nil, vecCap)

	dataDir := t.TempDir()
	vecDir := t.TempDir()
	r, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  vecDir,
	}, manifest, res)
	if err != nil {
		t.Fatal(err)
	}
	active, err := r.Product().Create(ctx, contract.CreateInput{Content: "active asset surviving cross-derived rebuild"})
	if err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	archived, err := r.Product().Create(ctx, contract.CreateInput{Content: "archived asset surviving cross-derived rebuild"})
	if err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	w, err := r.Streaming().SemanticWorkFor(ctx, []string{active.Information.ID, archived.Information.ID})
	if err != nil || len(w) != 2 {
		_ = r.Close()
		t.Fatalf("SemanticWorkFor: %v %+v", err, w)
	}
	for _, wk := range w {
		if _, err := r.Streaming().SubmitSemantic(ctx, semantics.Submission{
			Schema: semantics.SubmissionSchema, WorkID: wk.ID, AssetID: wk.Asset.ID, Revision: 1,
			Capability: semantics.Capability{ID: "fixture", Version: "1"}, Status: semantics.SubmissionComplete,
			Analysis: semantics.Analysis{Summary: "old summary that must not be reused across derived_schema bump"},
		}); err != nil {
			_ = r.Close()
			t.Fatal(err)
		}
	}
	if _, err := r.Management().Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: archived.Information.ID, ExpectedRevision: 1}},
	}); err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate an older derived_schema ('ownward.derived/v4') + corrupt old organization_headers bytes!
	rawPtr, err := os.ReadFile(filepath.Join(dataDir, "storage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ptr struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rawPtr, &ptr); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "stores", ptr.ID, "ownward.sqlite")
	rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("UPDATE store_compat SET value='ownward.derived/v4' WHERE key='derived_schema'; UPDATE organization_headers SET data=X'DEADBEEF';"); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// 1. Ordinary open MUST refuse with ErrUpgradeRequired!
	if rBad, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  vecDir,
	}, manifest, res); !errors.Is(err, ErrUpgradeRequired) {
		if rBad != nil {
			_ = rBad.Close()
		}
		t.Fatalf("expected ErrUpgradeRequired on mismatched derived_schema, got %v", err)
	}

	// 2. Offline Backup with AllowDerivedRebuild=true MUST succeed WITHOUT mutating store_compat on the un-rebuilt store!
	rBackup, err := openBoundedWith(Request{
		DataDir:             dataDir,
		AllowDerivedRebuild: true,
		ProductSemantics:    Collaborative,
		VectorBundleDir:     vecDir,
	}, manifest, res)
	if err != nil {
		t.Fatalf("offline AllowDerivedRebuild open for backup failed: %v", err)
	}
	backupZip := filepath.Join(t.TempDir(), "cross-derived-backup.zip")
	if err := rBackup.Backup(backupZip); err != nil {
		_ = rBackup.Close()
		t.Fatalf("offline cross-derived Backup failed: %v", err)
	}
	if err := rBackup.Close(); err != nil {
		t.Fatal(err)
	}
	if rStillBad, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  vecDir,
	}, manifest, res); !errors.Is(err, ErrUpgradeRequired) {
		if rStillBad != nil {
			_ = rStillBad.Close()
		}
		t.Fatalf("offline Backup falsely cleared ErrUpgradeRequired before rebuild ran: %v", err)
	}

	// 3. Pure authoritative from-scratch Rebuild MUST ignore corrupt old organization_headers,
	//    preserve archived lexical postings, queue ONLY active asset in semantic_jobs, and refresh store_compat!
	rRebuild, err := openBoundedWith(Request{
		DataDir:             dataDir,
		AllowDerivedRebuild: true,
		ProductSemantics:    Collaborative,
		VectorBundleDir:     vecDir,
	}, manifest, res)
	if err != nil {
		t.Fatalf("AllowDerivedRebuild open for rebuild failed: %v", err)
	}
	if _, err := rRebuild.Kernel().Maintain(ctx, true); err != nil {
		_ = rRebuild.Close()
		t.Fatalf("from-scratch Maintain(rebuild=true) across derived_schema failed: %v", err)
	}
	if err := rRebuild.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Ordinary open now succeeds without AllowDerivedRebuild!
	rClean, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  vecDir,
	}, manifest, res)
	if err != nil {
		t.Fatalf("normal open after from-scratch rebuild failed: %v", err)
	}
	defer rClean.Close()

	queue, err := rClean.Streaming().SemanticWork(ctx, 10)
	if err != nil || len(queue) != 1 || queue[0].Asset.ID != active.Information.ID {
		t.Fatalf("expected ONLY active asset in semantic_jobs after from-scratch rebuild, got %+v err=%v", queue, err)
	}
}

func TestParallelProductionVectorFailureDoesNotAdvanceRunEpoch(t *testing.T) {
	bundleDir := os.Getenv("OWNWARD_EMBEDDING_TEST_BUNDLE")
	if bundleDir == "" {
		bundleDir = filepath.FromSlash("../../dist/isolated-vector-bundle")
	}
	absBundle, err := filepath.Abs(bundleDir)
	if err != nil {
		t.Skip("cannot resolve isolated-vector-bundle")
	}
	if _, err := os.Stat(filepath.Join(absBundle, "manifest.json")); err != nil {
		t.Skip("no isolated-vector-bundle present")
	}
	manifest, err := currentManifest()
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	r, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  absBundle,
	}, manifest, productionResources)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	readRunEpoch := func() int64 {
		rawPtr, err := os.ReadFile(filepath.Join(dataDir, "storage.json"))
		if err != nil {
			t.Fatal(err)
		}
		var ptr struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rawPtr, &ptr); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(dataDir, "stores", ptr.ID, "ownward.sqlite")
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var epoch int64
		if err := db.QueryRow("SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&epoch); err != nil {
			t.Fatal(err)
		}
		return epoch
	}

	beforeEpoch := readRunEpoch()

	failingProdResources := resources{
		parallelVecOverride: true,
		openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
			return nil, errors.New("simulated corrupt model payload")
		},
	}
	if _, err := openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  absBundle,
	}, manifest, failingProdResources); err == nil {
		t.Fatal("expected corrupt vector bundle open to fail")
	}

	afterEpoch := readRunEpoch()
	if afterEpoch != beforeEpoch {
		t.Fatalf("failed vector verification mutated DataDir run_epoch: before=%d after=%d", beforeEpoch, afterEpoch)
	}
}
