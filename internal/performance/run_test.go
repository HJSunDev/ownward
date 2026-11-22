package performance

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semanticstream"
)

func TestPrepareReleaseFixtureUsesProductionSQLiteFormats(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	rawBytes, derivedBytes, storageBytes, err := prepareReleaseFixture(t.Context(), dataDir, 16, 512)
	if err != nil {
		t.Fatal(err)
	}
	if rawBytes <= 0 || derivedBytes <= 0 || storageBytes <= derivedBytes {
		t.Fatalf("fixture sizes are invalid: raw=%d derived=%d storage=%d", rawBytes, derivedBytes, storageBytes)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "storage.json")); err != nil {
		t.Fatalf("expected active SQLite storage.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "assets", "information.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy information.jsonl to be cleaned up, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "state", "generations", "gen-production", "organization.binlog")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy state/.../organization.binlog to be cleaned up, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "state")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy state/ directory to be cleaned up, err=%v", err)
	}

	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	store, err := boundedstore.OpenDeployment(t.Context(), dataDir, boundedstore.DeploymentOptions{
		Options: boundedstore.Options{Budget: budget},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	meta, err := store.ReadAssetMeta(t.Context(), "I000015", 0)
	if err != nil || meta.Revision != 1 {
		t.Fatalf("expected SQLite asset I000015, got %+v (%v)", meta, err)
	}
	gen, space, err := store.Generation(t.Context())
	if err != nil || space != "production-storage-space" {
		t.Fatalf("expected active vector space, got gen=%q space=%q err=%v", gen, space, err)
	}
	hits, stats, err := store.VectorSearch(t.Context(), gen, space, deterministicVector(15, 512), nil, 3)
	if err != nil || len(hits) == 0 || hits[0].ID != "I000015" {
		t.Fatalf("expected SQLite vector search hit I000015, got %+v (%v)", hits, err)
	}
	if stats.Blocks < 1 {
		t.Fatalf("expected vectors packed into active SQLite block, got stats=%+v", stats)
	}
	lexHits, err := store.LexicalSearch(t.Context(), "bucket15", nil, 5)
	if err != nil || len(lexHits) == 0 || lexHits[0].ID != "I000015" {
		t.Fatalf("expected SQLite lexical search hit I000015, got %+v (%v)", lexHits, err)
	}
}

func TestDirectSeedRealisticGraphAndSearchIntegrity(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "real")
	const spaceID = "production-storage-space"
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	initStore, err := boundedstore.OpenDeployment(t.Context(), dataDir, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: spaceID,
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			return s.InitializeDeploymentSpace(ctx, spaceID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = initStore.Close()

	if _, err := seedProductionSQLite(t.Context(), dataDir, 30, 512, spaceID, ProfileRealistic); err != nil {
		t.Fatal(err)
	}
	store, err := boundedstore.OpenDeployment(t.Context(), dataDir, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: spaceID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.PackAllVectors(t.Context()); err != nil {
		t.Fatal(err)
	}
	gen, _, err := store.Generation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var unitCount int
	if err := store.VisitUnits(t.Context(), gen, "I000025", func(u boundedstore.UnitProjection) error {
		unitCount++
		return store.WithUnit(t.Context(), u, func(_ semanticstream.Unit) error { return nil })
	}); err != nil || unitCount == 0 {
		t.Fatalf("expected valid units on I000025, count=%d err=%v", unitCount, err)
	}
	page, err := store.NavigatePage(t.Context(), gen, []string{"I000025"}, nil, 10, 1)
	if err != nil || len(page.Edges) == 0 {
		t.Fatalf("expected valid graph edges on I000025, page=%+v err=%v", page, err)
	}
}

func TestRunProductionStorageRejectsMissingInputs(t *testing.T) {
	if _, err := RunProductionStorage(t.Context(), ProductionStorageOptions{Scale: 3, Dimensions: 512}); err == nil {
		t.Fatal("expected missing binary/candidate/thresholds to fail")
	}
}

func TestFrozenShort100kAndRealistic20kDigestsAndCalibration(t *testing.T) {
	const space = "emb_3ea351940b656cd8366a5581c2758852"
	rawBytes, logicalSHA, importSHA, err := ComputeFrozenShortDigests(t.Context(), 100_000, 512, space)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("100k frozen-short: raw=%d logical_sha256=%s import_sha256=%s", rawBytes, logicalSHA, importSHA)
	if rawBytes != FrozenShort100kRawAssetBytes || logicalSHA != FrozenShort100kLogicalSHA256 {
		t.Fatalf("frozen-short 100k drift: raw=%d logical=%s", rawBytes, logicalSHA)
	}

	realRaw, realLogical, realImport, err := ComputeRealisticDigests(t.Context(), 20_000, 512, space)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("20k realistic: raw=%d logical_sha256=%s import_sha256=%s", realRaw, realLogical, realImport)
	if realRaw != Realistic20kRawAssetBytes || realLogical != Realistic20kLogicalSHA256 {
		t.Fatalf("realistic 20k drift: raw=%d logical=%s", realRaw, realLogical)
	}

	short20kRaw, short20kLogical, short20kImport, err := ComputeFrozenShortDigests(t.Context(), 20_000, 512, space)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("20k frozen-short: raw=%d logical_sha256=%s import_sha256=%s", short20kRaw, short20kLogical, short20kImport)

	const n = 200
	sizes := make([]int, 0, n)
	var units, groundedLinks, ungrounded int
	ts := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		a, r := realisticPerformanceValues(i, 512, "diagnostic", ts)
		sizes = append(sizes, len(a.Content))
		if r.Analysis.Organization == nil {
			t.Fatalf("item %d missing grounded organization", i)
		}
		units += len(r.Analysis.Organization.Units)
		groundedLinks += len(r.Analysis.Organization.Links)
		ungrounded += len(r.Analysis.Relations)
	}
	stats := computeDistributionStats(sizes, units, groundedLinks, ungrounded)
	t.Logf("realistic N=%d: min=%d p10=%d p50=%d mean=%.1f p90=%d p95=%d p99=%d max=%d mean_units=%.2f mean_grounded_links=%.2f ungrounded=%.2f",
		stats.Records, stats.MinBodyBytes, stats.P10BodyBytes, stats.P50BodyBytes, stats.MeanBodyBytes,
		stats.P90BodyBytes, stats.P95BodyBytes, stats.P99BodyBytes, stats.MaxBodyBytes,
		stats.MeanUnits, stats.MeanGroundedLinks, stats.MeanUngroundedRelations)
	if math.Abs(float64(stats.P10BodyBytes)-3393) > 350 ||
		math.Abs(float64(stats.P50BodyBytes)-10665) > 450 ||
		math.Abs(stats.MeanBodyBytes-10531) > 450 ||
		math.Abs(float64(stats.P90BodyBytes)-17244) > 550 {
		t.Fatalf("realistic length distribution drifted from empirical 4734-doc baseline: %+v", stats)
	}
	if math.Abs(stats.MeanUnits-1.82) > 0.08 || math.Abs(stats.MeanGroundedLinks-2.71) > 0.18 || stats.MeanUngroundedRelations != 0 {
		t.Fatalf("realistic organization/link density drifted from empirical baseline: %+v", stats)
	}
}

func TestDirectSeedingMatchesProductionWritePath(t *testing.T) {
	ctx := t.Context()
	const spaceID = "production-equivalence-space"
	const count = 8
	ts := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)

	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	openBlank := func(dir string) *boundedstore.Store {
		s, err := boundedstore.OpenDeployment(ctx, dir, boundedstore.DeploymentOptions{
			Options:     boundedstore.Options{Budget: budget, PauseMaintenance: true},
			VectorSpace: spaceID,
			Initialize: func(ctx context.Context, st *boundedstore.Store, _ string) error {
				return st.InitializeDeploymentSpace(ctx, spaceID)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Path A: Direct batch seeding via SeedProductionItems.
	dirA := filepath.Join(t.TempDir(), "direct")
	initA := openBlank(dirA)
	_ = initA.Close()
	if err := boundedstore.SeedProductionItems(ctx, dirA, spaceID, count, func(index int) (domain.Information, derived.Record) {
		return realisticPerformanceValues(index, 512, spaceID, ts)
	}); err != nil {
		t.Fatal(err)
	}
	storeA, err := boundedstore.OpenDeployment(ctx, dirA, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget, PauseMaintenance: true},
		VectorSpace: spaceID,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()
	if err := storeA.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}

	// Path B: Standard production Stage/Publish + StageOrganization/PublishOrganization.
	dirB := filepath.Join(t.TempDir(), "production")
	storeB := openBlank(dirB)
	defer storeB.Close()
	genB, _, err := storeB.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < count; i++ {
		asset, rec := realisticPerformanceValues(i, 512, spaceID, ts)
		op := contract.OperationIdentity{ID: "op-" + asset.ID, System: "eq", Principal: "owner", Generation: 1, Kind: "create", Digest: asset.ID}
		key, err := boundedstore.OperationKey(op)
		if err != nil {
			t.Fatal(err)
		}
		detBytes, err := json.Marshal(map[string]any{"contexts": asset.Contexts, "source": asset.Source})
		if err != nil {
			t.Fatal(err)
		}
		staged, err := storeB.Stage(ctx, key, boundedstore.StringSource(asset.Content), boundedstore.StringSource(string(detBytes)))
		if err != nil {
			t.Fatal(err)
		}
		w := boundedstore.AssetWrite{
			Meta:    contract.AssetMeta{ID: asset.ID, Revision: asset.Revision, CreatedAt: asset.CreatedAt, UpdatedAt: asset.UpdatedAt, Kind: asset.Kind},
			Payload: staged,
		}
		if err := storeB.Publish(ctx, contract.MutationReceipt{
			Operation: op,
			Results:   []contract.MutationOutcome{{Asset: contract.AssetVersion{ID: asset.ID, Revision: asset.Revision}}},
		}, []boundedstore.AssetWrite{w}); err != nil {
			t.Fatal(err)
		}
		rec.Schema = boundedstore.CurrentDerivedSchema
		recBytes, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		ver, err := storeB.StageOrganization(ctx, genB, boundedstore.StringSource(string(recBytes)))
		if err != nil {
			t.Fatal(err)
		}
		if err := storeB.PublishOrganization(ctx, ver); err != nil {
			t.Fatal(err)
		}
	}
	if err := storeB.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}

	genA, _, err := storeA.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Verify asset metadata, lexical search, vector search, organizations, units, and graph navigation match!
	for i := 0; i < count; i++ {
		asset, _ := realisticPerformanceValues(i, 512, spaceID, ts)
		mA, errA := storeA.ReadAssetMeta(ctx, asset.ID, 0)
		mB, errB := storeB.ReadAssetMeta(ctx, asset.ID, 0)
		if errA != nil || errB != nil || mA != mB {
			t.Fatalf("ReadAssetMeta mismatch on %s: A=%+v (%v) vs B=%+v (%v)", asset.ID, mA, errA, mB, errB)
		}
		vA, err := storeA.CurrentOrganization(ctx, genA, asset.ID)
		if err != nil {
			t.Fatal(err)
		}
		vB, err := storeB.CurrentOrganization(ctx, genB, asset.ID)
		if err != nil {
			t.Fatal(err)
		}
		rcA, _ := storeA.OpenOrganization(ctx, vA)
		rcB, _ := storeB.OpenOrganization(ctx, vB)
		rawA, _ := io.ReadAll(rcA)
		rawB, _ := io.ReadAll(rcB)
		_ = rcA.Close()
		_ = rcB.Close()
		var decA, decB derived.Record
		if err := json.Unmarshal(rawA, &decA); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawB, &decB); err != nil {
			t.Fatal(err)
		}
		normA, _ := json.Marshal(decA)
		normB, _ := json.Marshal(decB)
		if !bytes.Equal(normA, normB) {
			t.Fatalf("OpenOrganization semantic mismatch on %s:\nA=%s\nB=%s", asset.ID, string(normA), string(normB))
		}

		vecHitsA, _, err := storeA.VectorSearch(ctx, genA, spaceID, deterministicVector(i, 512), nil, 5)
		if err != nil {
			t.Fatal(err)
		}
		vecHitsB, _, err := storeB.VectorSearch(ctx, genB, spaceID, deterministicVector(i, 512), nil, 5)
		if err != nil {
			t.Fatal(err)
		}
		if len(vecHitsA) != len(vecHitsB) {
			t.Fatalf("VectorSearch count mismatch for %d: %d vs %d", i, len(vecHitsA), len(vecHitsB))
		}
		for k := range vecHitsA {
			if vecHitsA[k].ID != vecHitsB[k].ID || math.Abs(vecHitsA[k].Score-vecHitsB[k].Score) > 1e-6 {
				t.Fatalf("VectorSearch hit %d mismatch: %+v vs %+v", k, vecHitsA[k], vecHitsB[k])
			}
		}
	}

	lexA, err := storeA.LexicalSearch(ctx, "专题记录 工程决策", nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	lexB, err := storeB.LexicalSearch(ctx, "专题记录 工程决策", nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(lexA) == 0 || len(lexA) != len(lexB) {
		t.Fatalf("LexicalSearch mismatch: A=%+v vs B=%+v", lexA, lexB)
	}
	for k := range lexA {
		if lexA[k].ID != lexB[k].ID || math.Abs(lexA[k].Score-lexB[k].Score) > 1e-9 {
			t.Fatalf("LexicalSearch hit %d mismatch: %+v vs %+v", k, lexA[k], lexB[k])
		}
	}

	navA, err := storeA.NavigatePage(ctx, genA, []string{"I000006"}, nil, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	navB, err := storeB.NavigatePage(ctx, genB, []string{"I000006"}, nil, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(navA.Edges) == 0 || len(navA.Edges) != len(navB.Edges) {
		t.Fatalf("NavigatePage edge count mismatch: A=%d vs B=%d", len(navA.Edges), len(navB.Edges))
	}
}
