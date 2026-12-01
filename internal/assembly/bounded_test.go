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
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func approveForgetRuntime(t *testing.T, r *Runtime, ctx context.Context, opID string, targets []contract.AssetVersion) contract.ForgetReceipt {
	t.Helper()
	rec, err := r.Management().ProposeForget(ctx, contract.ForgetRequest{ID: opID, Targets: targets})
	if err != nil {
		t.Fatalf("ProposeForget(%s): %v", opID, err)
	}
	if rec.Status == "stopping" || rec.Status == "cleaning" || rec.Status == "completed" {
		return rec
	}
	detail, err := r.Streaming().InspectForgetProposal(ctx, opID, targets)
	if err != nil {
		t.Fatalf("InspectForgetProposal(%s): %v", opID, err)
	}
	decided, err := r.Management().DecideForgetTargets(ctx, opID, true, detail.ConfirmCode, targets)
	if err != nil {
		t.Fatalf("DecideForgetTargets(%s): %v", opID, err)
	}
	return decided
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
	op := approveForgetRuntime(t, r, ctx, "forget", []contract.AssetVersion{{ID: id, Revision: 2}})
	if op.Status != "stopping" && op.Status != "cleaning" && op.Status != "completed" {
		t.Fatal(op)
	}
	if _, e = r.Product().Read(ctx, id); e == nil {
		t.Fatal("forgotten source still readable")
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
