package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestUnit1InauguralFormat1SchemaInventoryAndOriginalsSeam(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	o := deploymentOptions()
	o.Initialize = func(ctx context.Context, s *Store, _ string) error {
		if _, err := s.OpenControlAuthority(ctx, contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      "unit1-comp",
			ActiveKernelGeneration: "unit1-kern",
		}); err != nil {
			return err
		}
		return s.InitializeDeploymentSpace(ctx, "space-unit1")
	}
	s, err := OpenDeployment(ctx, root, o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.leaseObservationReadyAt = time.Time{}

	var fmtVal int
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&fmtVal)
	}); err != nil || fmtVal != 1 {
		t.Fatalf("expected inaugural sqlite_format=1, got %d (%v)", fmtVal, err)
	}

	var persistentTables []string
	var views []string
	if err := s.view(ctx, func(q queryer) error {
		rows, qErr := q.QueryContext(ctx, "SELECT type, name FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name")
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var typ, name string
			if sErr := rows.Scan(&typ, &name); sErr != nil {
				return sErr
			}
			switch typ {
			case "table":
				persistentTables = append(persistentTables, name)
			case "view":
				views = append(views, name)
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}

	if len(views) != 2 || views[0] != "live_assets" || views[1] != "searchable_assets" {
		t.Fatalf("expected exact 2 views [live_assets searchable_assets], got %v", views)
	}
	for _, retired := range []string{
		"owner_drafts", "owner_draft_grants", "owner_draft_invitations", "owner_draft_delegations", "owner_draft_requests",
		"owner_events", "owner_event_access", "owner_event_relation_changes", "owner_operation_times",
		"access_principals", "authority_items", "control_records", "upgrade_sessions", "upgrade_progress", "precomputed_vectors",
		"forget_operations", "forget_targets", "navigation_cursors",
	} {
		for _, got := range persistentTables {
			if got == retired {
				t.Fatalf("retired table %q still present in inaugural sqlite_format=1 schema", retired)
			}
		}
	}

	// Verify originals.go KeepOriginal seam + complete physical byte erasure on Purge(asset)!
	const secretV1 = "ORIGINAL_SECRET_V1_MARKER_99182"
	const updatedV2 = "UPDATED_PUBLIC_V2_TEXT"
	authCtx, err := s.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	op1 := operation("orig-v1")
	w1 := stageTest(t, s, op1, "doc-orig", secretV1, 1)
	if err := s.Publish(authCtx, receipt(op1, w1), []AssetWrite{w1}); err != nil {
		t.Fatal(err)
	}
	op2 := operation("orig-v2")
	w2 := stageTest(t, s, op2, "doc-orig", updatedV2, 2)
	w2.KeepOriginal = true
	if err := s.Publish(authCtx, receipt(op2, w2), []AssetWrite{w2}); err != nil {
		t.Fatal(err)
	}
	origRev, err := s.OriginalRevision(authCtx, "doc-orig")
	if err != nil || origRev != 1 {
		t.Fatalf("expected saved original revision 1, got rev=%d err=%v", origRev, err)
	}
	_, rc, err := s.OpenOriginal(authCtx, "doc-orig", false)
	if err != nil {
		t.Fatal(err)
	}
	origBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(origBytes) != secretV1 {
		t.Fatalf("OpenOriginal mismatch: got %q err=%v", string(origBytes), err)
	}

	// Purge doc-orig@2 -> must erase BOTH current revision AND saved original bytes from SQLite & WAL!
	purgeRec, err := s.Purge(authCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "doc-orig", ExpectedRevision: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	stRec, err := s.Purge(authCtx, contract.PurgeRequest{
		Action:      contract.PurgeActionStatus,
		OperationID: purgeRec.OperationID,
	})
	if err != nil || stRec.State != "completed" {
		t.Fatalf("expected completed purge, got %+v err=%v", stRec, err)
	}
	if n := countTest(t, s, "SELECT count(*) FROM asset_originals WHERE asset='doc-orig'"); n != 0 {
		t.Fatalf("asset_originals survived purge: %d", n)
	}
	dbPath := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal"} {
		b, rErr := os.ReadFile(dbPath + suffix)
		if rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			t.Fatal(rErr)
		}
		if bytes.Contains(b, []byte(secretV1)) || bytes.Contains(b, []byte(updatedV2)) {
			t.Fatalf("purged bytes remained in %s%s after completed purge", dbPath, suffix)
		}
	}
}

func publishQualifiesAsset(t *testing.T, s *Store, id, content, targetID string) {
	t.Helper()
	ctx := context.Background()
	op := operation("qual-" + id)
	details, err := json.Marshal(struct {
		Relations []domain.ExplicitRelation `json:"explicit_relations"`
	}{
		Relations: []domain.ExplicitRelation{{Type: "qualifies", TargetID: targetID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.StageForAsset(ctx, operationKey(op), id, 0, StringSource(content), StringSource(details))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, p, ExplicitLink{Ordinal: 0, Target: targetID, Type: "qualifies", Qualifies: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(200, 0).UTC()
	w := AssetWrite{
		Meta:             contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral},
		Payload:          p,
		ExpectedRevision: 0,
	}
	if err := s.Publish(ctx, receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
}

func stageAndPublishOrgWithDep(t *testing.T, s *Store, gen, assetID string, assetRev uint64, summary string, dep semantics.CandidateReference) OrganizationVersion {
	t.Helper()
	ctx := context.Background()
	rec := derived.Record{
		AssetID:       assetID,
		AssetRevision: assetRev,
		Status:        "ready",
		InputsKnown:   true,
		InputAssets:   []semantics.CandidateReference{dep},
		Analysis: semantics.Analysis{
			Summary: summary,
			Organization: &semantics.Organization{
				Snapshot: "snap-" + assetID,
			},
		},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := s.StageOrganization(ctx, gen, StringSource(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, staged); err != nil {
		t.Fatalf("PublishOrganization(%s) failed: %v", assetID, err)
	}
	return staged
}

func TestUnit1PersistentSourceEpochBarriersD1D2D3(t *testing.T) {
	ctx := context.Background()

	t.Run("D1_PreSubmitQualifiesRejectsStaleCandidateAndPublication", func(t *testing.T) {
		s := retrievalStore(t)
		stopMaintenance(s)
		gen, err := s.InitializeGeneration(ctx, "space-d1")
		if err != nil {
			t.Fatal(err)
		}
		putRetrievalAsset(t, s, domain.Information{ID: "B", Revision: 1, Content: "target B initial"})
		putRetrievalAsset(t, s, domain.Information{ID: "A", Revision: 1, Content: "owner A referencing B"})

		bEpoch1, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpoch1 != 1 {
			t.Fatalf("expected B source_epoch=1, got %d err=%v", bEpoch1, err)
		}
		refB := semantics.CandidateReference{ID: "B", Revision: 1, SourceEpoch: bEpoch1}
		if err := s.ReferencesCurrent(ctx, gen, []semantics.CandidateReference{refB}); err != nil {
			t.Fatalf("expected ReferencesCurrent valid before C qualifies B: %v", err)
		}

		raw, _ := json.Marshal(derived.Record{
			AssetID:       "A",
			AssetRevision: 1,
			Status:        "ready",
			InputsKnown:   true,
			InputAssets:   []semantics.CandidateReference{refB},
			Analysis:      semantics.Analysis{Summary: "stale summary based on pre-qualified B"},
		})
		stagedA, err := s.StageOrganization(ctx, gen, StringSource(raw))
		if err != nil {
			t.Fatal(err)
		}

		publishQualifiesAsset(t, s, "C", "correction C qualifies B", "B")
		bEpoch2, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpoch2 != 2 {
			t.Fatalf("expected B source_epoch=2 after C qualifies B, got %d err=%v", bEpoch2, err)
		}
		if err := s.ReferencesCurrent(ctx, gen, []semantics.CandidateReference{refB}); err == nil {
			t.Fatal("D1 failed: ReferencesCurrent accepted stale SourceEpoch after C qualified B")
		}
		if err := s.PublishOrganization(ctx, stagedA); err == nil {
			t.Fatal("D1 failed: PublishOrganization accepted candidate with stale dependency source_epoch")
		}
	})

	t.Run("D2_PostPublishQualifiesWithEmptySnapshotImmediateReadHideAndInvalidateBatch", func(t *testing.T) {
		s := retrievalStore(t)
		stopMaintenance(s)
		gen, err := s.InitializeGeneration(ctx, "space-d2")
		if err != nil {
			t.Fatal(err)
		}
		putRetrievalAsset(t, s, domain.Information{ID: "B", Revision: 1, Content: "unorganized target B"})
		putRetrievalAsset(t, s, domain.Information{ID: "A", Revision: 1, Content: "organized owner A"})
		stageAndPublishOrgWithDep(t, s, gen, "A", 1, "summary A before C", semantics.CandidateReference{
			ID:                   "B",
			Revision:             1,
			SourceEpoch:          1,
			OrganizationSnapshot: "",
		})
		if _, err := s.CurrentOrganization(ctx, gen, "A"); err != nil {
			t.Fatalf("expected A active before C qualifies B: %v", err)
		}

		publishQualifiesAsset(t, s, "C", "correction C qualifies B", "B")

		if _, err := s.CurrentOrganization(ctx, gen, "A"); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("D2 failed: synchronous CurrentOrganization exposed stale org before maintenance ran: %v", err)
		}

		drainTest(t, s)
		if n := countTest(t, s, "SELECT count(*) FROM organizations WHERE asset='A' AND state='active'"); n != 0 {
			t.Fatalf("D2 failed: invalidateBatch did not retire org_A (d.snapshot==''): active=%d", n)
		}
		if n := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='A'"); n != 1 {
			t.Fatalf("D2 failed: semantic_jobs not re-queued for A: %d", n)
		}
	})

	t.Run("D3_PurgeOnQualifyingAssetAdvancesTargetEpochImmediatelyInBarrierTx", func(t *testing.T) {
		s := retrievalStore(t)
		stopMaintenance(s)
		s.leaseObservationReadyAt = time.Time{}
		gen, err := s.InitializeGeneration(ctx, "space-d3")
		if err != nil {
			t.Fatal(err)
		}
		putRetrievalAsset(t, s, domain.Information{ID: "B", Revision: 1, Content: "target B"})
		publishQualifiesAsset(t, s, "C", "temporary correction C qualifies B", "B")
		bEpochBeforePurge, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpochBeforePurge != 2 {
			t.Fatalf("expected B source_epoch=2, got %d err=%v", bEpochBeforePurge, err)
		}

		putRetrievalAsset(t, s, domain.Information{ID: "A", Revision: 1, Content: "owner A organized while C qualified B"})
		stageAndPublishOrgWithDep(t, s, gen, "A", 1, "summary A assuming C", semantics.CandidateReference{
			ID:          "B",
			Revision:    1,
			SourceEpoch: bEpochBeforePurge,
		})
		if _, err := s.CurrentOrganization(ctx, gen, "A"); err != nil {
			t.Fatal(err)
		}

		if err := s.PublishAccess(ctx, AccessHeader{System: "sys-d3", Revision: 1}, 0); err != nil {
			t.Fatal(err)
		}
		authCtx, err := s.BeginAccess(contract.WithInformationSystem(ctx, "sys-d3"), "", contract.MaintainPermission)
		if err != nil {
			t.Fatal(err)
		}
		purgeRec, err := s.Purge(authCtx, contract.PurgeRequest{
			Action:  contract.PurgeActionExecute,
			Scope:   contract.PurgeScopeAsset,
			Targets: []contract.PurgeTarget{{ID: "C", ExpectedRevision: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if purgeRec.State != "cleaning" {
			t.Fatalf("expected purge still cleaning while maintenance paused, got %q", purgeRec.State)
		}

		bEpochAfterCommit, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpochAfterCommit != 3 {
			t.Fatalf("D3 failed: Purge(C) did not immediately increment source_epochs(B): got %d err=%v", bEpochAfterCommit, err)
		}
		if err := s.ReferencesCurrent(ctx, gen, []semantics.CandidateReference{{ID: "B", Revision: 1, SourceEpoch: bEpochBeforePurge}}); err == nil {
			t.Fatal("D3 failed: ReferencesCurrent accepted pre-purge SourceEpoch before scrub ran")
		}
		if _, err := s.CurrentOrganization(ctx, gen, "A"); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("D3 failed: synchronous read exposed A's C-contaminated org before scrub ran: %v", err)
		}

		drainTest(t, s)
		stRec, err := s.Purge(authCtx, contract.PurgeRequest{
			Action:      contract.PurgeActionStatus,
			OperationID: purgeRec.OperationID,
		})
		if err != nil || stRec.State != "completed" {
			t.Fatalf("expected purge completed after drain, got %+v err=%v", stRec, err)
		}
		if n := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='A'"); n != 1 {
			t.Fatalf("D3 failed: semantic_jobs not re-queued for A after purging C: %d", n)
		}
	})
}

func TestUnit1DualRestoreCrossInstanceIsolationAndTombstones(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)
	srcRoot := t.TempDir()
	o := deploymentOptions()
	o.Options.Budget = budget
	o.Initialize = func(ctx context.Context, s *Store, _ string) error {
		_, err := s.OpenControlAuthority(ctx, contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      "comp",
			ActiveKernelGeneration: "kern",
		})
		return err
	}
	src, err := OpenDeployment(ctx, srcRoot, o)
	if err != nil {
		t.Fatal(err)
	}
	src.leaseObservationReadyAt = time.Time{}
	authCtx, err := src.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, src, domain.Information{ID: "asset-keep", Revision: 1, Content: "surviving record"})
	putRetrievalAsset(t, src, domain.Information{ID: "asset-purged", Revision: 1, Content: "SECRET_BEFORE_BACKUP_ERASED"})

	if _, err := src.Purge(authCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "asset-purged", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	drainTest(t, src)

	origInst, _ := src.InstanceID(ctx)
	zipPath := filepath.Join(t.TempDir(), "dual-restore.zip")
	if err := src.ExportArchive(ctx, zipPath); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()

	r1Dir := filepath.Join(t.TempDir(), "restore-1")
	r2Dir := filepath.Join(t.TempDir(), "restore-2")
	cs1, err := RestoreArchive(ctx, zipPath, r1Dir, Options{Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	cs2, err := RestoreArchive(ctx, zipPath, r2Dir, Options{Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	if cs1.ConfirmSecret == "" || cs2.ConfirmSecret == "" || cs1.ConfirmSecret == cs2.ConfirmSecret {
		t.Fatal("dual restores generated empty or identical confirm_secret")
	}

	s1, err := OpenDeployment(ctx, r1Dir, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := OpenDeployment(ctx, r2Dir, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	inst1, _ := s1.InstanceID(ctx)
	inst2, _ := s2.InstanceID(ctx)
	if inst1 == "" || inst2 == "" || inst1 == origInst || inst2 == origInst || inst1 == inst2 {
		t.Fatalf("dual restores did not generate distinct instance_ids: orig=%q r1=%q r2=%q", origInst, inst1, inst2)
	}
	for _, st := range []*Store{s1, s2} {
		if _, err := st.ReadAssetMeta(ctx, "asset-keep", 0); err != nil {
			t.Fatalf("expected asset-keep readable after restore: %v", err)
		}
		if _, err := st.ReadAssetMetaScope(ctx, "asset-purged", 0, true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected asset-purged hidden by preserved tombstone, got %v", err)
		}
		if n := countTest(t, st, "SELECT count(*) FROM purge_targets WHERE asset='asset-purged'"); n != 1 {
			t.Fatalf("expected purge_targets tombstone preserved in backup/restore, got %d", n)
		}
	}
}
