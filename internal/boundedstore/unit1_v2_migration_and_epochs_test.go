package boundedstore

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestUnit1V2ExactSchemaInventoryAndOriginalsSeam(t *testing.T) {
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

	var persistentTables []string
	var views []string
	var triggers []string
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
			case "trigger":
				triggers = append(triggers, name)
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}

	if len(persistentTables) != 46 {
		t.Fatalf("expected exact 46 persistent non-sqlite tables, got %d: %v", len(persistentTables), persistentTables)
	}
	if len(views) != 1 || views[0] != "live_assets" {
		t.Fatalf("expected exact 1 view [live_assets], got %v", views)
	}
	if len(triggers) != 17 {
		t.Fatalf("expected exact 17 triggers, got %d: %v", len(triggers), triggers)
	}
	for _, retired := range []string{
		"owner_drafts", "owner_draft_grants", "owner_draft_invitations", "owner_draft_delegations", "owner_draft_requests",
		"owner_events", "owner_event_access", "owner_event_relation_changes", "owner_operation_times",
		"access_principals", "authority_items", "control_records", "upgrade_sessions", "upgrade_progress", "precomputed_vectors",
	} {
		for _, got := range persistentTables {
			if got == retired {
				t.Fatalf("retired table %q still present in v2 schema", retired)
			}
		}
	}

	// Verify originals.go KeepOriginal seam + complete erasure on forget!
	const secretV1 = "ORIGINAL_SECRET_V1_MARKER_99182"
	const updatedV2 = "UPDATED_PUBLIC_V2_TEXT"
	op1 := operation("orig-v1")
	w1 := stageTest(t, s, op1, "doc-orig", secretV1, 1)
	if err := s.Publish(ctx, receipt(op1, w1), []AssetWrite{w1}); err != nil {
		t.Fatal(err)
	}
	op2 := operation("orig-v2")
	w2 := stageTest(t, s, op2, "doc-orig", updatedV2, 2)
	w2.KeepOriginal = true
	if err := s.Publish(ctx, receipt(op2, w2), []AssetWrite{w2}); err != nil {
		t.Fatal(err)
	}
	origRev, err := s.OriginalRevision(ctx, "doc-orig")
	if err != nil || origRev != 1 {
		t.Fatalf("expected saved original revision 1, got rev=%d err=%v", origRev, err)
	}
	_, rc, err := s.OpenOriginal(ctx, "doc-orig", false)
	if err != nil {
		t.Fatal(err)
	}
	origBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(origBytes) != secretV1 {
		t.Fatalf("OpenOriginal mismatch: got %q err=%v", string(origBytes), err)
	}

	// Forget doc-orig@2 -> must erase BOTH current revision AND saved original from disk!
	if err := s.StageForget(ctx, "forget-orig", []ForgetTarget{{ID: "doc-orig", Revision: 2}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitForget(ctx, "forget-orig"); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	if n := countTest(t, s, "SELECT count(*) FROM asset_originals WHERE asset='doc-orig'"); n != 0 {
		t.Fatalf("asset_originals survived forget: %d", n)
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
		if bytes.Contains(b, []byte(secretV1)) {
			t.Fatalf("saved original bytes remained in %s%s after forget", dbPath, suffix)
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
	p, err := s.Stage(ctx, operationKey(op), StringSource(content), StringSource(details))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, p, ExplicitLink{Ordinal: 0, Target: targetID, Qualifies: true}); err != nil {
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

		// Stage candidate organization for A BEFORE C qualifies B.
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

		// C qualifies B -> bumps source_epochs(B) from 1 to 2!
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
		// B has NO organization (so d.snapshot == ''!).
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

		// Maintenance remains PAUSED while C qualifies B!
		publishQualifiesAsset(t, s, "C", "correction C qualifies B", "B")

		// 0 ms synchronous read path MUST immediately hide A's stale organization before maintenance runs!
		if _, err := s.CurrentOrganization(ctx, gen, "A"); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("D2 failed: synchronous CurrentOrganization exposed stale org before maintenance ran: %v", err)
		}

		// Now run maintenance: invalidateBatch must match d.snapshot=='' via source_epoch mismatch, retire org_A, and enqueue semantic_jobs(A)!
		drainTest(t, s)
		if n := countTest(t, s, "SELECT count(*) FROM organizations WHERE asset='A' AND state='active'"); n != 0 {
			t.Fatalf("D2 failed: invalidateBatch did not retire org_A (d.snapshot==''): active=%d", n)
		}
		if n := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='A'"); n != 1 {
			t.Fatalf("D2 failed: semantic_jobs not re-queued for A: %d", n)
		}
	})

	t.Run("D3_CommitForgetOnQualifyingAssetAdvancesTargetEpochBeforeForgetBatch", func(t *testing.T) {
		s := retrievalStore(t)
		stopMaintenance(s)
		gen, err := s.InitializeGeneration(ctx, "space-d3")
		if err != nil {
			t.Fatal(err)
		}
		putRetrievalAsset(t, s, domain.Information{ID: "B", Revision: 1, Content: "target B"})
		publishQualifiesAsset(t, s, "C", "temporary correction C qualifies B", "B")
		bEpochBeforeForget, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpochBeforeForget != 2 {
			t.Fatalf("expected B source_epoch=2, got %d err=%v", bEpochBeforeForget, err)
		}

		putRetrievalAsset(t, s, domain.Information{ID: "A", Revision: 1, Content: "owner A organized while C qualified B"})
		stageAndPublishOrgWithDep(t, s, gen, "A", 1, "summary A assuming C", semantics.CandidateReference{
			ID:          "B",
			Revision:    1,
			SourceEpoch: bEpochBeforeForget,
		})
		if _, err := s.CurrentOrganization(ctx, gen, "A"); err != nil {
			t.Fatal(err)
		}

		// Maintenance is STILL PAUSED (forgetBatch will NOT run!). CommitForget(C) must bump source_epochs(B) in the barrier tx!
		if err := s.PublishAccess(ctx, AccessHeader{System: "sys-d3", Revision: 1}, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.StageForget(ctx, "forget-C", []ForgetTarget{{ID: "C", Revision: 1}}); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitForget(ctx, "forget-C"); err != nil {
			t.Fatal(err)
		}
		if st, _ := s.ForgetState(ctx, "forget-C"); st != "cleaning" {
			t.Fatalf("expected forget-C still cleaning while maintenance paused, got %q", st)
		}

		bEpochAfterCommit, err := s.SourceEpoch(ctx, "B")
		if err != nil || bEpochAfterCommit != 3 {
			t.Fatalf("D3 failed: CommitForget(C) did not immediately increment source_epochs(B): got %d err=%v", bEpochAfterCommit, err)
		}
		if err := s.ReferencesCurrent(ctx, gen, []semantics.CandidateReference{{ID: "B", Revision: 1, SourceEpoch: bEpochBeforeForget}}); err == nil {
			t.Fatal("D3 failed: ReferencesCurrent accepted pre-forget SourceEpoch before forgetBatch ran")
		}
		if _, err := s.CurrentOrganization(ctx, gen, "A"); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("D3 failed: synchronous read exposed A's C-contaminated org before forgetBatch ran: %v", err)
		}

		drainTest(t, s)
		if st, _ := s.ForgetState(ctx, "forget-C"); st != "complete" {
			t.Fatalf("expected forget-C complete after drain, got %q", st)
		}
		if n := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='A'"); n != 1 {
			t.Fatalf("D3 failed: semantic_jobs not re-queued for A after forgetting C: %d", n)
		}
	})
}

type v1FixtureConfig struct {
	systemID       string
	storeID        string
	frozen         bool
	retired        bool
	withDraft      bool
	withPendingFgt bool
}

func buildAuthenticV1DeploymentFixture(t *testing.T, root string, cfg v1FixtureConfig) string {
	t.Helper()
	ctx := context.Background()
	if cfg.systemID == "" {
		cfg.systemID = "ow_v1_fixture_system"
	}
	if cfg.storeID == "" {
		cfg.storeID = "222222222222222222222222222222222222222222222222"
	}

	// Step 1: Create a real store via boundedstore so all physical pragmas, chunks, postings, and organizations use authentic encoding!
	o := deploymentOptions()
	o.PauseMaintenance = true
	s, err := Open(ctx, filepath.Join(t.TempDir(), "seed.sqlite"), o.Options)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishAccess(ctx, AccessHeader{System: cfg.systemID, Revision: 1, DeletionEpoch: 0}, 0); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	gen, err := s.InitializeGeneration(ctx, "space-v1")
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}

	// 1) proven-clean: published WITH operation_receipts under cfg.systemID, zero qualifies.
	writeWithSysReceipt := func(id, text string, rev uint64, links ...ExplicitLink) {
		op := contract.OperationIdentity{ID: "op-" + id, System: cfg.systemID, Principal: "owner-v1", Generation: 1, Kind: "ownward_create", Digest: "dig-" + id}
		var detailSrc contract.ContentSource
		if len(links) > 0 {
			var rels []domain.ExplicitRelation
			for _, l := range links {
				rels = append(rels, domain.ExplicitRelation{Type: "qualifies", TargetID: l.Target})
			}
			details, _ := json.Marshal(struct {
				Relations []domain.ExplicitRelation `json:"explicit_relations"`
			}{Relations: rels})
			detailSrc = StringSource(details)
		}
		p, sErr := s.Stage(ctx, operationKey(op), StringSource(text), detailSrc)
		if sErr != nil {
			t.Fatal(sErr)
		}
		for i, l := range links {
			l.Ordinal = int64(i)
			if lErr := s.StageLink(ctx, p, l); lErr != nil {
				t.Fatal(lErr)
			}
		}
		now := time.Unix(300, 0).UTC()
		w := AssetWrite{
			Meta:             contract.AssetMeta{ID: id, Revision: rev, CreatedAt: now, UpdatedAt: now, Kind: domain.KindKnowledge},
			Payload:          p,
			ExpectedRevision: rev - 1,
		}
		rec := contract.MutationReceipt{
			Operation: op,
			Results:   []contract.MutationOutcome{{Asset: contract.AssetVersion{ID: id, Revision: rev}}},
		}
		if pErr := s.Publish(ctx, rec, []AssetWrite{w}); pErr != nil {
			t.Fatal(pErr)
		}
	}

	writeWithSysReceipt("proven-clean", "proven asset body v1", 1)
	writeWithSysReceipt("unproven-seeded", "seeded asset without receipt body v1", 1)
	writeWithSysReceipt("qualified-target", "qualified target body v1", 1)
	writeWithSysReceipt("qualifier-note", "note qualifying target", 1, ExplicitLink{Target: "qualified-target", Qualifies: true})
	if cfg.withPendingFgt {
		writeWithSysReceipt("forgotten-v1", "SENSITIVE_V1_INFLIGHT_FORGET_BODY", 1)
	}

	for _, id := range []string{"proven-clean", "unproven-seeded", "qualified-target"} {
		raw, _ := json.Marshal(derived.Record{
			AssetID:       id,
			AssetRevision: 1,
			Status:        "ready",
			InputsKnown:   true,
			Analysis: semantics.Analysis{
				Summary:      "v1 summary for " + id,
				Organization: &semantics.Organization{Snapshot: "snap-" + id},
			},
		})
		v, sErr := s.StageOrganization(ctx, gen, StringSource(raw))
		if sErr != nil {
			t.Fatal(sErr)
		}
		if pErr := s.PublishOrganization(ctx, v); pErr != nil {
			t.Fatal(pErr)
		}
	}

	var draftPayload string
	if cfg.withDraft {
		st, dErr := s.Stage(ctx, "draft-stage", StringSource("unpublished v1 draft text"), nil)
		if dErr != nil {
			t.Fatal(dErr)
		}
		draftPayload = st.ID
	}

	seedPath := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Step 2: Copy seed.sqlite into root/stores/<storeID>/ownward.sqlite and downgrade schema shape to authentic format=1!
	dbDir := filepath.Join(root, "stores", cfg.storeID)
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dbDir, "ownward.sqlite")
	if err := copyRegularFile(ctx, seedPath, dbPath); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	// Remove operation_receipts for unproven-seeded while keeping deletion_epoch=0 and zero qualifies edges!
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF;
		DELETE FROM operation_receipts WHERE id='op-unproven-seeded';
		DELETE FROM store_meta WHERE key='instance_id';
		UPDATE store_meta SET value=1 WHERE key='format';
		INSERT OR REPLACE INTO store_meta(key,value) VALUES('owner_work_epoch',3);
		DELETE FROM storage_migration;

		CREATE TABLE control_records(key TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
		CREATE TABLE authority_items(kind TEXT NOT NULL, id TEXT NOT NULL, sequence INTEGER NOT NULL, state TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(kind,id)) WITHOUT ROWID;
		CREATE TABLE access_principals(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, digest TEXT NOT NULL, permissions INTEGER NOT NULL) WITHOUT ROWID;
		CREATE TABLE owner_drafts(id TEXT PRIMARY KEY, revision INTEGER NOT NULL, target TEXT NOT NULL DEFAULT '', target_revision INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, payload TEXT NOT NULL) WITHOUT ROWID;
		CREATE TABLE upgrade_sessions(id TEXT PRIMARY KEY, target_store TEXT NOT NULL, phase TEXT NOT NULL) WITHOUT ROWID;
		CREATE TABLE precomputed_vectors(payload TEXT NOT NULL, space TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(payload,space)) WITHOUT ROWID;

		DROP VIEW IF EXISTS live_assets;
		DROP TABLE IF EXISTS forget_targets;
		DROP TABLE IF EXISTS forget_operations;
		CREATE TABLE forget_operations(id TEXT PRIMARY KEY, principal TEXT NOT NULL, digest TEXT NOT NULL, state TEXT NOT NULL, targets INTEGER NOT NULL DEFAULT 0, terms INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
		CREATE TABLE forget_targets(operation TEXT NOT NULL REFERENCES forget_operations(id), asset TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(operation,asset)) WITHOUT ROWID;
		CREATE VIEW live_assets AS SELECT a.* FROM assets a WHERE a.deleted=0 AND NOT EXISTS(SELECT 1 FROM forget_targets t JOIN forget_operations f ON f.id=t.operation WHERE t.asset=a.id AND f.state!='staging');

		DROP TABLE IF EXISTS access_header;
		CREATE TABLE access_header(singleton INTEGER PRIMARY KEY CHECK(singleton=1), system TEXT NOT NULL, revision INTEGER NOT NULL, deletion_epoch INTEGER NOT NULL, frozen INTEGER NOT NULL DEFAULT 0, retired INTEGER NOT NULL DEFAULT 0, stopping INTEGER NOT NULL DEFAULT 0);
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO storage_migration(id,activated) VALUES(?,1)", cfg.storeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO access_header VALUES(1,?,1,0,?,?,0)", cfg.systemID, cfg.frozen, cfg.retired); err != nil {
		t.Fatal(err)
	}

	// Rebuild organizations & dependencies WITHOUT source_epoch column to match true v1 table shape!
	if _, err := db.Exec(`
		CREATE TABLE org_v1_tmp(
			id INTEGER PRIMARY KEY AUTOINCREMENT, gen_id INTEGER NOT NULL, asset TEXT NOT NULL, revision INTEGER NOT NULL,
			snapshot TEXT NOT NULL DEFAULT '', state TEXT NOT NULL, status TEXT NOT NULL, work_id TEXT NOT NULL DEFAULT '',
			expected INTEGER NOT NULL DEFAULT 0, pub_seq INTEGER NOT NULL DEFAULT 0
		);
		INSERT INTO org_v1_tmp(id,gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq)
			SELECT id,gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq FROM organizations;
		DROP TABLE organizations;
		ALTER TABLE org_v1_tmp RENAME TO organizations;

		CREATE TABLE dep_v1_tmp(organization INTEGER NOT NULL, asset TEXT NOT NULL, revision INTEGER NOT NULL, snapshot TEXT NOT NULL DEFAULT '', PRIMARY KEY(organization,asset,revision,snapshot)) WITHOUT ROWID;
		INSERT INTO dep_v1_tmp(organization,asset,revision,snapshot) SELECT organization,asset,revision,snapshot FROM dependencies;
		DROP TABLE dependencies;
		ALTER TABLE dep_v1_tmp RENAME TO dependencies;
	`); err != nil {
		t.Fatal(err)
	}

	cs := contract.ControlState{
		Schema:                 contract.UserControlStateSchema,
		Revision:               1,
		ActiveComposition:      "v1-comp",
		ActiveKernelGeneration: "v1-kern",
		InformationControl: &contract.InformationControlState{
			SystemID:         cfg.systemID,
			OwnerID:          "owner-v1",
			DeletionRevision: 0,
		},
	}
	if cfg.frozen || cfg.retired {
		phase := "frozen"
		if cfg.retired {
			phase = "retired"
		}
		cs.Schema = contract.LegacyAccessControlStateSchema
		cs.Access = &contract.LegacyAccessState{Handoff: &contract.LegacyHandoffState{Phase: phase}}
	}
	csBytes, _ := json.Marshal(cs)
	if _, err := db.Exec("DELETE FROM authority_header; INSERT INTO authority_header VALUES(1,?)", csBytes); err != nil {
		t.Fatal(err)
	}

	if cfg.withDraft {
		if _, err := db.Exec("UPDATE payloads SET state='published' WHERE id=?", draftPayload); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO owner_drafts(id,revision,target,target_revision,kind,created,updated,payload)
			VALUES('draft-1',1,'',0,'general','2026-11-29T00:00:00Z','2026-11-29T00:00:00Z',?)`, draftPayload); err != nil {
			t.Fatal(err)
		}
	}

	if cfg.withPendingFgt {
		opData, _ := json.Marshal(map[string]any{
			"request": map[string]any{
				"id":        "op-v1-cleaning",
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: "forgotten-v1", Revision: 1}},
			},
			"status": "cleaning",
		})
		if _, err := db.Exec("INSERT INTO authority_items VALUES('operations','op-v1-cleaning',1,'cleaning',?)", opData); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`
			UPDATE access_header SET deletion_epoch=1 WHERE singleton=1;
			INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES('op-v1-cleaning','owner-v1','v1-digest','cleaning',1,1);
			INSERT INTO forget_targets(operation,asset,revision) VALUES('op-v1-cleaning','forgotten-v1',1);
			UPDATE lexical_stats SET documents=max(0,documents-1) WHERE singleton=1;
		`); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := db.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(filepath.Join(root, "assets", "manifest.json"), storagePointer{Format: ActiveMarkerFormat, ID: cfg.storeID}); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(filepath.Join(root, "storage.json"), storagePointer{Format: StorageFormatV1, ID: cfg.storeID}); err != nil {
		t.Fatal(err)
	}

	ins, err := InspectDeployment(ctx, root)
	if err != nil || !ins.StructureValid || ins.SQLiteFormat != 1 {
		t.Fatalf("constructed v1 fixture failed InspectDeployment: err=%v ins=%+v", err, ins)
	}
	return dbPath
}

func cloneDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		return copyRegularFile(context.Background(), path, target)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestUnit1MigrateV1CutpointsProvenanceDraftsAndLegacyStates(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)
	baseV1 := t.TempDir()
	buildAuthenticV1DeploymentFixture(t, baseV1, v1FixtureConfig{withPendingFgt: true})

	// 1. Cutpoints M0-a, M0-b (before & after copy), M1, M2, M3-a, M3-b, M3-c, M4!
	t.Run("Cutpoints_M0a_M0b_M1_M2_Abort_And_M3abc_M4_Recovery", func(t *testing.T) {
		// M0-a: still active-v1, NO candidate dir, orphan migrate.json cleaned on OpenDeployment/MigrateDeployment!
		rootM0a := cloneDir(t, baseV1)
		stopErr := errors.New("injected-cutpoint-stop")
		_, err := MigrateDeployment(ctx, rootM0a, MigrateOptions{
			Budget: budget,
			AfterStep: func(step string) error {
				if step == "M0-a" {
					return stopErr
				}
				return nil
			},
		})
		if !errors.Is(err, stopErr) {
			t.Fatalf("expected stop at M0-a, got %v", err)
		}
		assertActiveMarkerFormat(t, rootM0a, ActiveMarkerFormat)
		jM0a, err := ReadMigrationJournal(rootM0a)
		if err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(filepath.Join(rootM0a, "stores", jM0a.TargetID)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("M0-a created candidate target directory prematurely: %v", statErr)
		}
		// Abort from M0-a leaves source intact and active-v1!
		if err := AbortMigration(ctx, rootM0a); err != nil {
			t.Fatalf("AbortMigration at M0-a failed: %v", err)
		}
		assertActiveMarkerFormat(t, rootM0a, ActiveMarkerFormat)

		// M0-b (before candidate copy) AND M2 (after candidate copy/convert): manifest is migrating-v2 (blocks v1), Abort deletes <target_id> first!
		for _, cutpoint := range []string{"M0-b-before-copy", "M1-after-copy", "M2-after-convert", "M3-a"} {
			rootCut := cloneDir(t, baseV1)
			srcBefore, _ := os.ReadFile(filepath.Join(rootCut, "stores", "222222222222222222222222222222222222222222222222", "ownward.sqlite"))
			_, mErr := MigrateDeployment(ctx, rootCut, MigrateOptions{
				Budget: budget,
				AfterStep: func(step string) error {
					if step == cutpoint {
						return stopErr
					}
					return nil
				},
			})
			if !errors.Is(mErr, stopErr) {
				t.Fatalf("expected stop at %s, got %v", cutpoint, mErr)
			}
			// Verify v1 isolation marker migrating-v2 is on disk BEFORE and DURING candidate existence!
			assertActiveMarkerFormat(t, rootCut, MigratingMarkerFormat)
			jCut, jErr := ReadMigrationJournal(rootCut)
			if jErr != nil {
				t.Fatal(jErr)
			}
			if cutpoint == "M0-b-before-copy" {
				if _, statErr := os.Stat(filepath.Join(rootCut, "stores", jCut.TargetID)); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("M0-b-before-copy already created target dir")
				}
			} else {
				if _, statErr := os.Stat(filepath.Join(rootCut, "stores", jCut.TargetID)); statErr != nil {
					t.Fatalf("expected candidate target dir at %s: %v", cutpoint, statErr)
				}
			}
			// v2 OpenDeployment must refuse with ErrMigrationIncomplete!
			if sOpen, oErr := OpenDeployment(ctx, rootCut, DeploymentOptions{Options: Options{Budget: budget}}); !errors.Is(oErr, ErrMigrationIncomplete) {
				if sOpen != nil {
					_ = sOpen.Close()
				}
				t.Fatalf("expected ErrMigrationIncomplete at %s, got %v", cutpoint, oErr)
			}
			// AbortMigration must physically delete <target_id> and restore active-v1(source_id) with zero mutation to source!
			if aErr := AbortMigration(ctx, rootCut); aErr != nil {
				t.Fatalf("AbortMigration at %s failed: %v", cutpoint, aErr)
			}
			if _, statErr := os.Lstat(filepath.Join(rootCut, "stores", jCut.TargetID)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("AbortMigration at %s left candidate target directory", cutpoint)
			}
			assertActiveMarkerFormat(t, rootCut, ActiveMarkerFormat)
			srcAfter, _ := os.ReadFile(filepath.Join(rootCut, "stores", jCut.SourceID, "ownward.sqlite"))
			if !bytes.Equal(srcBefore, srcAfter) {
				t.Fatalf("source SQLite bytes mutated during %s + abort", cutpoint)
			}
		}

		// M3-b (irreversible commit point) & M3-c (finishForget blocked while source copy exists -> reconciled to M4):
		for _, postCommitStep := range []string{"M3-b", "M3-c"} {
			rootPost := cloneDir(t, baseV1)
			resPart, mErr := MigrateDeployment(ctx, rootPost, MigrateOptions{
				Budget: budget,
				AfterStep: func(step string) error {
					if step == postCommitStep {
						return stopErr
					}
					return nil
				},
			})
			if !errors.Is(mErr, stopErr) {
				t.Fatalf("expected stop at %s, got %v", postCommitStep, mErr)
			}
			// Once storage.json points to target_id (M3-b / M3-c), AbortMigration MUST be rejected!
			if aErr := AbortMigration(ctx, rootPost); aErr == nil {
				t.Fatalf("AbortMigration succeeded after irreversible commit point %s", postCommitStep)
			}
			// While stores/<source_id> and migrate.json still exist on disk, finishForget MUST NOT advance op-v1-cleaning to complete!
			targetDBPath := filepath.Join(rootPost, "stores", resPart.TargetID, "ownward.sqlite")
			rawStore, oErr := Open(ctx, targetDBPath, Options{Budget: budget, PauseMaintenance: true})
			if oErr != nil {
				t.Fatal(oErr)
			}
			rawStore.root = rootPost
			rawStore.storeID = resPart.TargetID
			for i := 0; i < 16; i++ {
				_, _ = rawStore.Maintain(ctx)
			}
			fgtStateBeforeM4, fErr := rawStore.ForgetState(ctx, "op-v1-cleaning")
			_ = rawStore.Close()
			if fErr != nil || fgtStateBeforeM4 != "cleaning" {
				t.Fatalf("finishForget prematurely marked forget complete at %s while source copy still existed: state=%q err=%v", postCommitStep, fgtStateBeforeM4, fErr)
			}

			// Now OpenDeployment reconciles M3-b/M3-c -> M4 (deletes stores/<source_id> & migrate.json), and DrainMaintenance completes forget!
			liveV2, oErr := OpenDeployment(ctx, rootPost, DeploymentOptions{Options: Options{Budget: budget}})
			if oErr != nil {
				t.Fatalf("OpenDeployment reconcile from %s failed: %v", postCommitStep, oErr)
			}
			if _, statErr := os.Lstat(filepath.Join(rootPost, "stores", resPart.SourceID)); !errors.Is(statErr, os.ErrNotExist) {
				_ = liveV2.Close()
				t.Fatalf("source directory survived M4 reconciliation from %s", postCommitStep)
			}
			if _, statErr := os.Lstat(filepath.Join(rootPost, "migrate.json")); !errors.Is(statErr, os.ErrNotExist) {
				_ = liveV2.Close()
				t.Fatalf("migrate.json survived M4 reconciliation from %s", postCommitStep)
			}
			drainTest(t, liveV2)
			fgtStateAfterM4, fErr := liveV2.ForgetState(ctx, "op-v1-cleaning")
			if fErr != nil || fgtStateAfterM4 != "complete" {
				_ = liveV2.Close()
				t.Fatalf("expected op-v1-cleaning complete after M4 source removal, got %q err=%v", fgtStateAfterM4, fErr)
			}
			recAfter, rErr := liveV2.ForgetStatus(ctx, "op-v1-cleaning")
			if rErr != nil || recAfter.Status != "completed" {
				_ = liveV2.Close()
				t.Fatalf("expected ForgetStatus completed, got %+v err=%v", recAfter, rErr)
			}
			_ = liveV2.Close()
		}
	})

	// 2. Full M4 migration: verify 3-step operation_receipts provenance check!
	t.Run("ProvenanceCheck_RetiresMissingReceiptOrgEvenWithDeletionEpochZeroAndZeroQualifies", func(t *testing.T) {
		rootProv := t.TempDir()
		// deletion_epoch == 0 (withPendingFgt = false)!
		buildAuthenticV1DeploymentFixture(t, rootProv, v1FixtureConfig{withPendingFgt: false})
		res, err := MigrateDeployment(ctx, rootProv, MigrateOptions{Budget: budget})
		if err != nil {
			t.Fatalf("MigrateDeployment failed: %v", err)
		}
		if res.LiveAssets != 4 || res.PreservedOrgs != 1 || res.RetiredOrgs != 2 {
			t.Fatalf("unexpected provenance migration stats: %+v (want LiveAssets=4, PreservedOrgs=1, RetiredOrgs=2)", res)
		}
		s, err := OpenDeployment(ctx, rootProv, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		gen, _, err := s.Generation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// All 4 authoritative assets MUST remain 100% readable!
		for _, id := range []string{"proven-clean", "unproven-seeded", "qualified-target", "qualifier-note"} {
			if _, rErr := s.ReadAssetMeta(ctx, id, 0); rErr != nil {
				t.Fatalf("authoritative asset %s lost during migration: %v", id, rErr)
			}
		}
		// ONLY proven-clean retains its v1 organization (with source_epoch=1); unproven-seeded & qualified-target are retired and queued in semantic_jobs!
		if _, err := s.CurrentOrganization(ctx, gen, "proven-clean"); err != nil {
			t.Fatalf("proven-clean organization lost: %v", err)
		}
		for _, retiredID := range []string{"unproven-seeded", "qualified-target"} {
			if _, err := s.CurrentOrganization(ctx, gen, retiredID); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected %s organization retired due to missing receipt / qualifies, got %v", retiredID, err)
			}
			if n := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset=? AND reason='migration_qualifies_recheck'", retiredID); n != 1 {
				t.Fatalf("expected semantic_jobs(migration_qualifies_recheck) for %s, got %d", retiredID, n)
			}
		}
	})

	// 3. Draft export + post-export edit lock!
	t.Run("DraftExportAndPostExportEditInterlock", func(t *testing.T) {
		rootDraft := t.TempDir()
		dbPath := buildAuthenticV1DeploymentFixture(t, rootDraft, v1FixtureConfig{withDraft: true})

		if _, err := MigrateDeployment(ctx, rootDraft, MigrateOptions{Budget: budget}); err == nil {
			t.Fatal("MigrateDeployment succeeded without exporting drafts")
		}
		exportDir1 := filepath.Join(t.TempDir(), "exported-1")
		manifest1, err := ExportDraftsFromDeployment(ctx, rootDraft, exportDir1)
		if err != nil || manifest1.DraftCount != 1 {
			t.Fatalf("ExportDraftsFromDeployment failed: %v %+v", err, manifest1)
		}
		manifestPath1 := filepath.Join(exportDir1, "export-manifest.json")

		// Simulate user editing drafts (bumping owner_work_epoch) AFTER export!
		rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec("UPDATE store_meta SET value=value+1 WHERE key='owner_work_epoch'; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		_ = rawDB.Close()

		if _, err := MigrateDeployment(ctx, rootDraft, MigrateOptions{
			Budget:              budget,
			DropDrafts:          true,
			DraftExportManifest: manifestPath1,
		}); err == nil || !strings.Contains(err.Error(), "草稿已发生") {
			t.Fatalf("expected post-export draft edit to block --drop-drafts, got: %v", err)
		}

		// Re-export fresh manifest -> migration succeeds cleanly!
		exportDir2 := filepath.Join(t.TempDir(), "exported-2")
		if _, err := ExportDraftsFromDeployment(ctx, rootDraft, exportDir2); err != nil {
			t.Fatal(err)
		}
		res, err := MigrateDeployment(ctx, rootDraft, MigrateOptions{
			Budget:              budget,
			DropDrafts:          true,
			DraftExportManifest: filepath.Join(exportDir2, "export-manifest.json"),
		})
		if err != nil || res.DroppedDrafts != 1 {
			t.Fatalf("MigrateDeployment after fresh draft export failed: %v %+v", err, res)
		}
	})

	// 4. Frozen / Retired v1 backup requires --new-system-id and invalidates old identity/receipts!
	t.Run("FrozenV1BackupRequiresNewSystemIDFork", func(t *testing.T) {
		rootFrozen := t.TempDir()
		frozenDB := buildAuthenticV1DeploymentFixture(t, rootFrozen, v1FixtureConfig{systemID: "ow_frozen_old", frozen: true})
		if _, err := MigrateDeployment(ctx, rootFrozen, MigrateOptions{Budget: budget}); err == nil {
			t.Fatal("in-place MigrateDeployment accepted frozen v1 store")
		}

		// Package frozenDB into a valid v1 backup .zip archive.
		shaHex, err := sourceDigest(ctx, frozenDB)
		if err != nil {
			t.Fatal(err)
		}
		zipPath := filepath.Join(t.TempDir(), "frozen-v1.zip")
		zf, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(zf)
		mw, _ := zw.Create("storage.json")
		_ = json.NewEncoder(mw).Encode(deploymentArchive{
			Format: archiveFormat,
			ID:     "222222222222222222222222222222222222222222222222",
			SHA256: shaHex,
		})
		dw, _ := zw.CreateHeader(&zip.FileHeader{Name: "ownward.sqlite", Method: zip.Store})
		rawBytes, _ := os.ReadFile(frozenDB)
		_, _ = dw.Write(rawBytes)
		_ = zw.Close()
		_ = zf.Close()

		if _, err := RestoreArchiveWithOptions(ctx, zipPath, filepath.Join(t.TempDir(), "no-fork"), RestoreOptions{Options: Options{Budget: budget}, NewSystemID: false}); err == nil {
			t.Fatal("RestoreArchive accepted frozen archive without --new-system-id")
		}
		forkDest := filepath.Join(t.TempDir(), "forked")
		forkedCS, err := RestoreArchiveWithOptions(ctx, zipPath, forkDest, RestoreOptions{Options: Options{Budget: budget}, NewSystemID: true})
		if err != nil {
			t.Fatalf("RestoreArchiveWithOptions(--new-system-id) failed: %v", err)
		}
		if forkedCS.InformationControl == nil || forkedCS.InformationControl.SystemID == "" || forkedCS.InformationControl.SystemID == "ow_frozen_old" || forkedCS.Access != nil {
			t.Fatalf("forked control state did not rotate system_id / clear legacy handoff: %+v", forkedCS)
		}
		forkedStore, err := OpenDeployment(ctx, forkDest, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer forkedStore.Close()
		if n := countTest(t, forkedStore, "SELECT count(*) FROM operation_receipts"); n != 0 {
			t.Fatalf("old system operation_receipts survived --new-system-id fork: %d", n)
		}
	})

	// 5. Five directory states: .init.json zero-mutation inspect, protected/ block, runtime/service.lock allow!
	t.Run("DirectoryAdmission_InitReadOnly_ProtectedBlock_RuntimeShellAllow", func(t *testing.T) {
		// (a) .init.json read-only InspectDeployment zero mutation
		initRoot := t.TempDir()
		initPath := filepath.Join(initRoot, ".init.json")
		if err := writeDurableJSON(initPath, deploymentInitState{ID: "333333333333333333333333333333333333333333333333"}); err != nil {
			t.Fatal(err)
		}
		insInit, err := InspectDeployment(ctx, initRoot)
		if err != nil || !insInit.HasUnfinishedInit || insInit.Kind != DeploymentUnsupported {
			t.Fatalf("unexpected InspectDeployment on .init.json: err=%v ins=%+v", err, insInit)
		}
		if _, statErr := os.Stat(initPath); statErr != nil {
			t.Fatalf("read-only InspectDeployment deleted .init.json: %v", statErr)
		}
		// OpenDeployment under lock cleans stale .init.json and opens fresh v2!
		sCleaned, err := OpenDeployment(ctx, initRoot, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
		if err != nil {
			t.Fatalf("OpenDeployment failed to clean stale .init.json: %v", err)
		}
		_ = sCleaned.Close()
		if _, statErr := os.Stat(initPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("OpenDeployment left stale .init.json")
		}

		// (b) protected/ (including prepared receiver without transfers/) blocks InspectDeployment & OpenDeployment!
		for _, blockedRel := range []string{
			filepath.Join("protected", "service-config.json"),
			filepath.Join("protected", "service-upgrade.json"),
			filepath.Join("runtime", "service-probing.flag"),
			filepath.Join("runtime", "handover.json"),
			filepath.Join("runtime", "mcp-service.probing.json"),
			"upgrade.json",
		} {
			bRoot := t.TempDir()
			full := filepath.Join(bRoot, blockedRel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(`{"receiver":"prepared"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			insB, iErr := InspectDeployment(ctx, bRoot)
			if iErr != nil || insB.Kind != DeploymentUnsupported || !insB.HasLegacyManagedRoot {
				t.Fatalf("expected %s blocked as legacy managed root, got err=%v ins=%+v", blockedRel, iErr, insB)
			}
			if sB, oErr := OpenDeployment(ctx, bRoot, DeploymentOptions{Options: Options{Budget: budget}}); oErr == nil {
				_ = sB.Close()
				t.Fatalf("OpenDeployment accepted blocked legacy artifact %s", blockedRel)
			}
		}

		// (c) Blank shell with ONLY runtime/{service.lock, mcp-service.lock, mcp-service.log} is allowed!
		shellRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(shellRoot, "runtime"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, allowedName := range []string{"service.lock", "mcp-service.lock", "mcp-service.log"} {
			if err := os.WriteFile(filepath.Join(shellRoot, "runtime", allowedName), []byte{}, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		insShell, err := InspectDeployment(ctx, shellRoot)
		if err != nil || insShell.Kind != DeploymentFresh || !insShell.StructureValid {
			t.Fatalf("expected runtime startup shell recognized as DeploymentFresh, got err=%v ins=%+v", err, insShell)
		}
		sShell, err := OpenDeployment(ctx, shellRoot, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
		if err != nil {
			t.Fatalf("OpenDeployment rejected valid runtime startup shell: %v", err)
		}
		_ = sShell.Close()
	})
}

func TestUnit1DualRestoreCrossInstanceForgetIsolation(t *testing.T) {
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
	putRetrievalAsset(t, src, domain.Information{ID: "asset-iso", Revision: 1, Content: "cross instance isolation target"})
	// Propose before backup!
	propBefore, err := src.ProposeForget(ctx, contract.ForgetRequest{
		ID:      "op-before-backup",
		Targets: []contract.AssetVersion{{ID: "asset-iso", Revision: 1}},
	})
	if err != nil || propBefore.Status != "awaiting_owner_confirmation" {
		t.Fatalf("ProposeForget failed: %v %+v", err, propBefore)
	}
	detailBefore, err := src.InspectForgetProposal(ctx, "op-before-backup", nil)
	if err != nil || len(detailBefore.ConfirmCode) != 8 {
		t.Fatal(err)
	}
	zipPath := filepath.Join(t.TempDir(), "dual-restore.zip")
	if err := src.ExportArchive(ctx, zipPath); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()

	// Restore SAME .zip into two independent directories!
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
	if cs1.ConfirmSecret == cs2.ConfirmSecret {
		t.Fatal("dual restores generated identical confirm_secret")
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
	if inst1 == "" || inst2 == "" || inst1 == inst2 {
		t.Fatalf("dual restores did not generate distinct instance_ids: %q vs %q", inst1, inst2)
	}

	// Pre-backup uncommitted proposal MUST NOT exist or be approvable in either restore!
	for _, st := range []*Store{s1, s2} {
		authCtx, _ := st.BeginAccess(ctx, "", contract.ManagePermission)
		if _, dErr := st.DecideForget(authCtx, "op-before-backup", true, detailBefore.ConfirmCode, nil); dErr == nil {
			t.Fatal("pre-backup proposal/code succeeded in restored instance")
		}
	}

	// Proposal & confirm_code generated in restore-1 MUST fail deterministically against restore-2 (even under same op_id)!
	if _, err := s1.ProposeForget(ctx, contract.ForgetRequest{ID: "op-shared-name", Targets: []contract.AssetVersion{{ID: "asset-iso", Revision: 1}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ProposeForget(ctx, contract.ForgetRequest{ID: "op-shared-name", Targets: []contract.AssetVersion{{ID: "asset-iso", Revision: 1}}}); err != nil {
		t.Fatal(err)
	}
	d1, err := s1.InspectForgetProposal(ctx, "op-shared-name", nil)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s2.InspectForgetProposal(ctx, "op-shared-name", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d1.ConfirmCode == d2.ConfirmCode {
		// 1 in 2^32 collision check; verify distinct target_hash as well.
		var h1, h2 string
		_ = s1.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT target_hash FROM forget_operations WHERE id='op-shared-name'").Scan(&h1)
		})
		_ = s2.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT target_hash FROM forget_operations WHERE id='op-shared-name'").Scan(&h2)
		})
		if h1 == h2 {
			t.Fatalf("dual restores produced identical target_hash %q despite distinct instance_ids", h1)
		}
	} else {
		auth2, _ := s2.BeginAccess(ctx, "", contract.ManagePermission)
		if _, err := s2.DecideForget(auth2, "op-shared-name", true, d1.ConfirmCode, nil); err == nil {
			t.Fatal("restore-2 accepted confirm_code from restore-1")
		}
	}
	// Verify sort helper unused-import cleanliness.
	_ = sort.Strings
	_ = sha256.New
	_ = hex.EncodeToString
}

func TestUnit1R1ReviewRegressions(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)
	targetContract := CurrentDataContract("local-embedding", "space-v1", SupportedVectorDimensions)

	t.Run("Blocker1_UnifiedAdmission_UpgradingMarker_UnknownContract_ParentLayout_StateTable", func(t *testing.T) {
		baseV1 := t.TempDir()
		buildAuthenticV1DeploymentFixture(t, baseV1, v1FixtureConfig{})
		const storeID = "222222222222222222222222222222222222222222222222"

		// (a) Legacy upgrading-v1 marker in assets/manifest.json MUST be rejected by Inspect, Open, AND Migrate, preserving source!
		upgRoot := cloneDir(t, baseV1)
		srcPath := filepath.Join(upgRoot, "stores", storeID, "ownward.sqlite")
		origBytes, err := os.ReadFile(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(filepath.Join(upgRoot, "assets", "manifest.json"), storagePointer{
			Format: "ownward.deployment-marker/upgrading-v1",
			ID:     storeID,
		}); err != nil {
			t.Fatal(err)
		}
		insUpg, err := InspectDeployment(ctx, upgRoot)
		if err != nil || insUpg.StructureValid || !insUpg.HasLegacyManagedRoot {
			t.Fatalf("expected InspectDeployment to flag upgrading-v1 as invalid legacy managed root, got err=%v ins=%+v", err, insUpg)
		}
		if sOpen, oErr := OpenDeployment(ctx, upgRoot, DeploymentOptions{Options: Options{Budget: budget}, DataContract: &targetContract}); oErr == nil {
			_ = sOpen.Close()
			t.Fatal("OpenDeployment accepted upgrading-v1 marker")
		}
		if _, mErr := MigrateDeployment(ctx, upgRoot, MigrateOptions{Budget: budget, DataContract: targetContract}); mErr == nil {
			t.Fatal("MigrateDeployment accepted upgrading-v1 marker")
		}
		afterUpgBytes, err := os.ReadFile(srcPath)
		if err != nil || !bytes.Equal(origBytes, afterUpgBytes) {
			t.Fatalf("source v1 store deleted or mutated after upgrading-v1 rejection: err=%v", err)
		}

		// (b) Unknown authoritative/derived contracts in store_compat MUST be rejected on BOTH clean and WAL-recovery paths!
		for _, kv := range []struct{ key, val string }{
			{"asset_schema", "ownward.information/v99"},
			{"storage_format", "ownward.sqlite-storage/v99"},
			{"derived_schema", "ownward.derived/v99"},
			{"derived_layout", "999"},
		} {
			badContractRoot := cloneDir(t, baseV1)
			badDBPath := filepath.Join(badContractRoot, "stores", storeID, "ownward.sqlite")
			rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(badDBPath))
			if oErr != nil {
				t.Fatal(oErr)
			}
			if _, eErr := rawDB.Exec(`CREATE TABLE IF NOT EXISTS store_compat(key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
				INSERT OR REPLACE INTO store_compat(key,value) VALUES(?,?);
				PRAGMA wal_checkpoint(TRUNCATE);`, kv.key, kv.val); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
			_ = rawDB.Close()

			if sOpen, err := OpenDeployment(ctx, badContractRoot, DeploymentOptions{
				Options:      Options{Budget: budget},
				DataContract: &targetContract,
				Assess:       func(ins DeploymentInspection) error { return ValidateSourceForV2Migration(ins, targetContract) },
			}); err == nil {
				_ = sOpen.Close()
				t.Fatalf("OpenDeployment accepted unknown %s=%s", kv.key, kv.val)
			}
			if _, mErr := MigrateDeployment(ctx, badContractRoot, MigrateOptions{Budget: budget, DataContract: targetContract}); mErr == nil {
				t.Fatalf("MigrateDeployment accepted unknown %s=%s", kv.key, kv.val)
			}
			if _, statErr := os.Stat(badDBPath); statErr != nil {
				t.Fatalf("source v1 DB deleted when rejecting %s=%s: %v", kv.key, kv.val, statErr)
			}
		}

		// Also test uncheckpointed WAL recovery path on unknown asset_schema: must roll back target copy and restore active-v1(source_id)!
		walRoot := cloneDir(t, baseV1)
		walDBPath := filepath.Join(walRoot, "stores", storeID, "ownward.sqlite")
		rawWAL, err := sql.Open("sqlite", filepath.ToSlash(walDBPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawWAL.Exec(`PRAGMA journal_mode=WAL;
			CREATE TABLE IF NOT EXISTS store_compat(key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
			INSERT OR REPLACE INTO store_compat(key,value) VALUES('asset_schema','ownward.information/v99');`); err != nil {
			_ = rawWAL.Close()
			t.Fatal(err)
		}
		// Copy raw files while WAL exists (without checkpointing) into an isolated dir so -wal triggers recovery if needed.
		walTestRoot := cloneDir(t, walRoot)
		_ = rawWAL.Close()
		if _, mErr := MigrateDeployment(ctx, walTestRoot, MigrateOptions{Budget: budget, DataContract: targetContract}); mErr == nil {
			t.Fatal("MigrateDeployment accepted unknown asset_schema on WAL store")
		}
		assertActiveMarkerFormat(t, walTestRoot, ActiveMarkerFormat)
		if _, statErr := os.Stat(filepath.Join(walTestRoot, "stores", storeID, "ownward.sqlite")); statErr != nil {
			t.Fatalf("source v1 DB lost after WAL precheck rollback: %v", statErr)
		}
		entries, _ := os.ReadDir(filepath.Join(walTestRoot, "stores"))
		if len(entries) != 1 || entries[0].Name() != storeID {
			t.Fatalf("expected only untouched source store directory after rollback, got %d entries", len(entries))
		}

		// (c) Legacy installer parent layout (<ManagedRoot>/{protected,transfers,upgrade.json} + <ManagedRoot>/data) MUST block!
		for _, parentRel := range []string{"protected", "transfers", "upgrade.json"} {
			managedParent := t.TempDir()
			childData := filepath.Join(managedParent, "data")
			buildAuthenticV1DeploymentFixture(t, childData, v1FixtureConfig{})
			markerTarget := filepath.Join(managedParent, parentRel)
			if strings.HasSuffix(parentRel, ".json") {
				if err := os.WriteFile(markerTarget, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.MkdirAll(markerTarget, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			insChild, iErr := InspectDeployment(ctx, childData)
			if iErr != nil || insChild.Kind != DeploymentUnsupported || !insChild.HasLegacyManagedRoot {
				t.Fatalf("InspectDeployment(<Root>/data) did not detect parent %s: err=%v ins=%+v", parentRel, iErr, insChild)
			}
			if sChild, oErr := OpenDeployment(ctx, childData, DeploymentOptions{Options: Options{Budget: budget}}); oErr == nil {
				_ = sChild.Close()
				t.Fatalf("OpenDeployment(<Root>/data) accepted parent %s", parentRel)
			}
			if _, mErr := MigrateDeployment(ctx, childData, MigrateOptions{Budget: budget, DataContract: targetContract}); mErr == nil {
				t.Fatalf("MigrateDeployment(<Root>/data) accepted parent %s", parentRel)
			}
			if _, statErr := os.Stat(filepath.Join(childData, "stores", storeID, "ownward.sqlite")); statErr != nil {
				t.Fatalf("source DB in <Root>/data deleted after parent %s block: %v", parentRel, statErr)
			}
		}

		// (d) Contradictory migrate.json combinations & M3 target contract mismatch MUST preserve source!
		const fakeTarget = "555555555555555555555555555555555555555555555555"
		for _, tc := range []struct {
			name  string
			ptrID string
			mFmt  string
			mID   string
			phase string
			verif bool
		}{
			{"preparing_with_target_pointer", fakeTarget, MigratingMarkerFormat, storeID, "preparing", false},
			{"switching_unverified", storeID, MigratingMarkerFormat, storeID, "switching", false},
			{"switching_active_v1_source_marker", storeID, ActiveMarkerFormat, storeID, "switching", true},
		} {
			badStateRoot := cloneDir(t, baseV1)
			_ = writeDurableJSON(filepath.Join(badStateRoot, "storage.json"), storagePointer{Format: StorageFormatV1, ID: tc.ptrID})
			_ = writeDurableJSON(filepath.Join(badStateRoot, "assets", "manifest.json"), storagePointer{Format: tc.mFmt, ID: tc.mID})
			_ = writeDurableJSON(filepath.Join(badStateRoot, "migrate.json"), MigrationJournal{
				Schema: MigrationJournalSchema, SourceID: storeID, TargetID: fakeTarget, Phase: tc.phase, Verified: tc.verif, StartedAt: "2026-11-30T00:00:00Z",
			})
			insBad, _ := InspectDeployment(ctx, badStateRoot)
			if insBad.StructureValid {
				t.Fatalf("case %s: InspectDeployment marked contradictory state valid", tc.name)
			}
			if sBad, oErr := OpenDeployment(ctx, badStateRoot, DeploymentOptions{Options: Options{Budget: budget}}); oErr == nil {
				_ = sBad.Close()
				t.Fatalf("case %s: OpenDeployment accepted contradictory state", tc.name)
			}
			if _, mErr := MigrateDeployment(ctx, badStateRoot, MigrateOptions{Budget: budget, DataContract: targetContract}); mErr == nil {
				t.Fatalf("case %s: MigrateDeployment accepted contradictory state", tc.name)
			}
			if _, statErr := os.Stat(filepath.Join(badStateRoot, "stores", storeID, "ownward.sqlite")); statErr != nil {
				t.Fatalf("case %s: source DB deleted on contradictory state", tc.name)
			}
		}

		// Positive control: clean baseV1 still migrates cleanly and preserves all 4 live assets!
		cleanCopy := cloneDir(t, baseV1)
		posRes, err := MigrateDeployment(ctx, cleanCopy, MigrateOptions{Budget: budget, DataContract: targetContract})
		if err != nil || posRes.LiveAssets != 4 {
			t.Fatalf("positive v1 migration failed: err=%v res=%+v", err, posRes)
		}
	})

	t.Run("Blocker2_And_Major6_DisjointBoundedDrafts_ManifestOver1MiB_And_LargeStorePagination", func(t *testing.T) {
		const storeID = "222222222222222222222222222222222222222222222222"
		rootBig := t.TempDir()
		dbPath := buildAuthenticV1DeploymentFixture(t, rootBig, v1FixtureConfig{withDraft: false})

		// 1. Verify ExportDraftsFromDeployment rejects ANY output path inside rootBig (including stores/<source_id>/...)!
		for _, badOut := range []string{
			rootBig,
			filepath.Join(rootBig, "draft-export"),
			filepath.Join(rootBig, "stores", storeID, "draft-export"),
		} {
			if _, err := ExportDraftsFromDeployment(ctx, rootBig, badOut); err == nil {
				t.Fatalf("ExportDraftsFromDeployment accepted output inside dataRoot: %s", badOut)
			}
		}

		// 2. Populate rootBig with:
		//    - 620 additional live assets + operation_receipts + proven organizations (> 256/512 pagination boundaries!)
		//    - 1 large multi-chunk draft ("draft-0000", 6 MiB across 64 KiB chunks) + 2,399 drafts with metadata so export-manifest.json > 1.1 MiB!
		const largeDraftBytes = 6 * 1024 * 1024 // 6 MiB (> 4 MiB single stream workspace, testing O(1) streaming!)
		largePattern := bytes.Repeat([]byte("LargeDraftStreamingVerificationBlock_0123456789ABCDEF\n"), largeDraftBytes/54+1)[:largeDraftBytes]
		wantLargeSHA := sha256.Sum256(largePattern)
		wantLargeHex := hex.EncodeToString(wantLargeSHA[:])

		rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		defer rawDB.Close()
		tx, err := rawDB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		var genSeq int64
		if err := tx.QueryRow("SELECT seq FROM generations LIMIT 1").Scan(&genSeq); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}

		// Seed 620 live assets + receipts + organizations in SQLite v1 shape.
		for i := 0; i < 620; i++ {
			aid := fmt.Sprintf("bulk-asset-%04d", i)
			pid := fmt.Sprintf("bulk-payload-%04d", i)
			body := []byte(fmt.Sprintf("bulk authoritative body #%04d", i))
			bSum := sha256.Sum256(body)
			bHex := hex.EncodeToString(bSum[:])
			if _, err := tx.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES(?,?,'published',?,2,?)",
				pid, "op-"+aid, len(body), bHex); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,0,0,?)", pid, body); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,1,0,?)", pid, []byte(`{}`)); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO assets(id,revision,created,updated,kind,payload,deleted) VALUES(?,1,'2026-11-29T00:00:00Z','2026-11-29T00:00:00Z','knowledge',?,0)", aid, pid); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO source_epochs(id,revision) VALUES(?,1)", aid); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			outcomes, _ := json.Marshal([]contract.MutationOutcome{{Asset: contract.AssetVersion{ID: aid, Revision: 1}}})
			if _, err := tx.Exec("INSERT INTO operation_receipts(principal,id,system,generation,kind,digest,results) VALUES('owner-v1',?,'ow_v1_fixture_system',1,'ownward_create',?,?)",
				"op-"+aid, "dig-"+aid, outcomes); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if i < 320 {
				resRes, oErr := tx.Exec("INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,1,?,'active','ready','',0,?)",
					genSeq, aid, "snap-"+aid, i+10)
				if oErr != nil {
					_ = tx.Rollback()
					t.Fatal(oErr)
				}
				orgID, _ := resRes.LastInsertId()
				recJSON, _ := json.Marshal(derived.Record{
					AssetID: aid, AssetRevision: 1, Status: "ready", InputsKnown: true,
					Analysis: semantics.Analysis{Summary: "summary " + aid, Organization: &semantics.Organization{Snapshot: "snap-" + aid}},
				})
				if _, oErr := tx.Exec("INSERT INTO organization_chunks(organization,ordinal,bytes) VALUES(?,0,?)", orgID, recJSON); oErr != nil {
					_ = tx.Rollback()
					t.Fatal(oErr)
				}
			}
		}

		// Seed 300 drafts (> 2 pages of 128; draft-0000 is 6 MiB multi-chunk; draft-0001..0299 carry ~4.2 KiB contexts so export-manifest.json > 1.2 MiB!).
		detPadding := strings.Repeat("context-metadata-segment-value-", 10)
		var richContexts []domain.Context
		for cIdx := 0; cIdx < 12; cIdx++ {
			richContexts = append(richContexts, domain.Context{
				Key:   fmt.Sprintf("ctx_dimension_%02d", cIdx),
				Value: fmt.Sprintf("val_%02d_%s", cIdx, detPadding),
			})
		}
		detBytes, _ := json.Marshal(map[string]any{
			"contexts": richContexts,
		})

		for i := 0; i < 300; i++ {
			did := fmt.Sprintf("draft-%04d", i)
			pid := fmt.Sprintf("draft-payload-%04d", i)
			if i == 0 {
				if _, err := tx.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES(?,?,'published',?,?,?)",
					pid, "draft-op-0", len(largePattern), len(detBytes), wantLargeHex); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				const chunkStep = 64 * 1024
				ord := 0
				for off := 0; off < len(largePattern); off += chunkStep {
					end := min(len(largePattern), off+chunkStep)
					if _, err := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,0,?,?)", pid, ord, largePattern[off:end]); err != nil {
						_ = tx.Rollback()
						t.Fatal(err)
					}
					ord++
				}
			} else {
				smallBody := []byte(fmt.Sprintf("draft small body #%04d", i))
				sSum := sha256.Sum256(smallBody)
				if _, err := tx.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES(?,?,'published',?,?,?)",
					pid, "draft-op-"+did, len(smallBody), len(detBytes), hex.EncodeToString(sSum[:])); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				if _, err := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,0,0,?)", pid, smallBody); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
			}
			if _, err := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,1,0,?)", pid, detBytes); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO owner_drafts(id,revision,target,target_revision,kind,created,updated,payload) VALUES(?,1,'',0,'general','2026-11-29T00:00:00Z','2026-11-29T00:00:00Z',?)",
				did, pid); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		_, _ = rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
		_ = rawDB.Close()

		// Export all 300 drafts (including 6 MiB draft-0000) to an external sibling directory!
		externalExport := filepath.Join(t.TempDir(), "external-drafts")
		expManifest, err := ExportDraftsFromDeployment(ctx, rootBig, externalExport)
		if err != nil {
			t.Fatalf("ExportDraftsFromDeployment failed on 6 MiB + 300 drafts: %v", err)
		}
		if expManifest.DraftCount != 300 {
			t.Fatalf("expected 300 exported drafts, got %d", expManifest.DraftCount)
		}
		manifestFile := filepath.Join(externalExport, "export-manifest.json")
		mStat, err := os.Stat(manifestFile)
		if err != nil {
			t.Fatal(err)
		}
		if mStat.Size() <= 1<<20 {
			t.Fatalf("expected export-manifest.json > 1 MiB to test streaming manifest reader, got %d bytes", mStat.Size())
		}

		// Verify MigrateDeployment rejects a manifest path located inside rootBig/stores/<source_id>/...!
		sneakyDir := filepath.Join(rootBig, "stores", storeID, "sneaky-inside-source")
		if err := os.MkdirAll(filepath.Join(sneakyDir, "drafts"), 0o700); err != nil {
			t.Fatal(err)
		}
		sneakyManifest := filepath.Join(sneakyDir, "export-manifest.json")
		if err := os.WriteFile(sneakyManifest, []byte(`{"schema":"ownward.draft-export/v1"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, rootBig, MigrateOptions{
			Budget:              budget,
			DataContract:        targetContract,
			DropDrafts:          true,
			DraftExportManifest: sneakyManifest,
		}); err == nil {
			t.Fatal("MigrateDeployment accepted draft export manifest inside dataRoot/stores/<source_id>")
		}
		_ = os.RemoveAll(sneakyDir)

		// Verify subset manifest (missing 299 drafts even with recomputed subset digest!) is rejected by 1:1 full-set lock check!
		subsetDir := filepath.Join(t.TempDir(), "subset-tamper")
		if err := os.MkdirAll(filepath.Join(subsetDir, "drafts"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := copyRegularFile(ctx, filepath.Join(externalExport, "drafts", "draft-0000.txt"), filepath.Join(subsetDir, "drafts", "draft-0000.txt")); err != nil {
			t.Fatal(err)
		}
		subHasher := initDraftsDigestHasher("ow_v1_fixture_system", 3)
		feedDraftDigestItem(subHasher, expManifest.Items[0])
		subManifestBytes, _ := json.Marshal(DraftExportManifest{
			Schema:         DraftExportManifestSchema,
			SystemID:       "ow_v1_fixture_system",
			OwnerWorkEpoch: 3,
			DraftCount:     1,
			DraftsDigest:   hex.EncodeToString(subHasher.(interface{ Sum([]byte) []byte }).Sum(nil)),
			ExportedAt:     "2026-11-30T00:00:00Z",
			Items:          []DraftExportItem{expManifest.Items[0]},
		})
		subManifestPath := filepath.Join(subsetDir, "export-manifest.json")
		_ = os.WriteFile(subManifestPath, subManifestBytes, 0o600)
		if _, err := MigrateDeployment(ctx, rootBig, MigrateOptions{
			Budget:              budget,
			DataContract:        targetContract,
			DropDrafts:          true,
			DraftExportManifest: subManifestPath,
		}); err == nil {
			t.Fatal("MigrateDeployment accepted subset manifest omitting 299 live drafts!")
		}

		// Now run real MigrateDeployment with externalExport (> 1 MiB manifest + 6 MiB draft) under strict 20 MiB budget!
		migRes, err := MigrateDeployment(ctx, rootBig, MigrateOptions{
			Budget:              budget,
			DataContract:        targetContract,
			DropDrafts:          true,
			DraftExportManifest: manifestFile,
		})
		if err != nil {
			t.Fatalf("MigrateDeployment failed on >1 MiB manifest + 6 MiB draft + 624 assets: %v", err)
		}
		if migRes.LiveAssets != 624 || migRes.PreservedOrgs != 321 || migRes.RetiredOrgs != 2 || migRes.DroppedDrafts != 300 {
			t.Fatalf("unexpected large migration stats: %+v", migRes)
		}
		if _, statErr := os.Stat(filepath.Join(rootBig, "stores", storeID)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected old source store deleted at M4, got %v", statErr)
		}

		// CRITICAL: After M4 deleted stores/<source_id>, verify EVERY exported draft (including 6 MiB draft-0000) is STILL 100% intact & readable!
		gotLargeBytes, gotLargeHex, err := streamFileDigestAndSize(ctx, filepath.Join(externalExport, "drafts", "draft-0000.txt"))
		if err != nil || gotLargeBytes != largeDraftBytes || gotLargeHex != wantLargeHex {
			t.Fatalf("6 MiB exported draft corrupted or missing after M4: bytes=%d sha=%s err=%v", gotLargeBytes, gotLargeHex, err)
		}
		for _, probeIdx := range []int{1, 128, 256, 299} {
			pFile := filepath.Join(externalExport, "drafts", fmt.Sprintf("draft-%04d.txt", probeIdx))
			b, rErr := os.ReadFile(pFile)
			if rErr != nil || string(b) != fmt.Sprintf("draft small body #%04d", probeIdx) {
				t.Fatalf("exported draft-%04d missing or mismatched after M4: err=%v got=%q", probeIdx, rErr, string(b))
			}
		}
	})

	t.Run("Major4_LegacyForgetWithEmptyDigestPreservesVisibleTargetsAndSameParamReplay", func(t *testing.T) {
		rootFgt := t.TempDir()
		dbPath := buildAuthenticV1DeploymentFixture(t, rootFgt, v1FixtureConfig{withPendingFgt: true})

		// Reproduce authentic baseline v1 control_forget.go:21 where forget_operations.digest == '' (empty string)!
		rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec("UPDATE forget_operations SET digest='' WHERE id='op-v1-cleaning'; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		_ = rawDB.Close()

		res, err := MigrateDeployment(ctx, rootFgt, MigrateOptions{Budget: budget, DataContract: targetContract})
		if err != nil || res.ContinuedForgets != 1 {
			t.Fatalf("MigrateDeployment failed: err=%v res=%+v", err, res)
		}

		s, err := OpenDeployment(ctx, rootFgt, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}, DataContract: &targetContract})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		// 1. ForgetStatus MUST report status="cleaning" AND visible Targets=[{ID:"forgotten-v1", Revision:1}]!
		stBefore, err := s.ForgetStatus(ctx, "op-v1-cleaning")
		if err != nil {
			t.Fatalf("ForgetStatus failed: %v", err)
		}
		if stBefore.Status != "cleaning" || len(stBefore.Targets) != 1 || stBefore.Targets[0].ID != "forgotten-v1" || stBefore.Targets[0].Revision != 1 {
			t.Fatalf("Major4 failed: migrated ForgetStatus lost visible targets: %+v", stBefore)
		}

		// 2. Re-proposing same (id, targets) MUST return cleaning + visible targets WITHOUT ErrForgetConflict!
		replaySame, err := s.ProposeForget(ctx, contract.ForgetRequest{
			ID:      "op-v1-cleaning",
			Targets: []contract.AssetVersion{{ID: "forgotten-v1", Revision: 1}},
		})
		if err != nil {
			t.Fatalf("Major4 failed: same-param ProposeForget returned error: %v", err)
		}
		if replaySame.Status != "cleaning" || len(replaySame.Targets) != 1 || replaySame.Targets[0].ID != "forgotten-v1" {
			t.Fatalf("Major4 failed: same-param ProposeForget returned unexpected receipt: %+v", replaySame)
		}

		// 3. Re-proposing same ID with DIFFERENT target or revision MUST still fail with ErrForgetConflict!
		if _, err := s.ProposeForget(ctx, contract.ForgetRequest{
			ID:      "op-v1-cleaning",
			Targets: []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
		}); !errors.Is(err, contract.ErrForgetConflict) {
			t.Fatalf("expected ErrForgetConflict on mismatched target, got %v", err)
		}
		if _, err := s.ProposeForget(ctx, contract.ForgetRequest{
			ID:      "op-v1-cleaning",
			Targets: []contract.AssetVersion{{ID: "forgotten-v1", Revision: 2}},
		}); !errors.Is(err, contract.ErrForgetConflict) {
			t.Fatalf("expected ErrForgetConflict on mismatched revision, got %v", err)
		}

		// 4. Drain maintenance -> completes erasure and keeps visible targets in completed receipt!
		drainTest(t, s)
		stAfter, err := s.ForgetStatus(ctx, "op-v1-cleaning")
		if err != nil || stAfter.Status != "completed" || len(stAfter.Targets) != 1 || stAfter.Targets[0].ID != "forgotten-v1" {
			t.Fatalf("expected completed receipt with visible targets after drain, got err=%v rec=%+v", err, stAfter)
		}
	})

	t.Run("Major5_SyntheticSentinelConfirmSecretNeverExposedInPublicJSONOrInspection", func(t *testing.T) {
		const sentinelSecret = "deadbeefcafebabe0123456789abcdefdeadbeefcafebabe0123456789abcdef"
		secRoot := t.TempDir()
		o := deploymentOptions()
		o.Options.Budget = budget
		o.Options.PauseMaintenance = true
		o.Initialize = func(ctx context.Context, s *Store, _ string) error {
			_, err := s.OpenControlAuthority(ctx, contract.ControlState{
				Schema:                 contract.ControlStateSchema,
				Revision:               1,
				ActiveComposition:      "comp-sec",
				ActiveKernelGeneration: "kern-sec",
			})
			return err
		}
		s, err := OpenDeployment(ctx, secRoot, o)
		if err != nil {
			t.Fatal(err)
		}
		// Inject synthetic sentinel confirm_secret into internal authority_header!
		auth := &ControlAuthority{s}
		cur := auth.ReadControl()
		cur.ConfirmSecret = sentinelSecret
		rawHdr, err := encodePersistedControlHeader(cur)
		if err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		if err := s.write(ctx, func(tx *sql.Tx) error {
			_, uErr := tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", rawHdr)
			return uErr
		}); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}

		// Internal ReadControl still sees sentinel for HMAC verification, while json.Marshal(cur) strips it!
		readBack := auth.ReadControl()
		if readBack.ConfirmSecret != sentinelSecret {
			_ = s.Close()
			t.Fatalf("internal ReadControl lost ConfirmSecret: got %q", readBack.ConfirmSecret)
		}
		marshaledCS, _ := json.Marshal(readBack)
		if bytes.Contains(marshaledCS, []byte(sentinelSecret)) || bytes.Contains(marshaledCS, []byte("confirm_secret")) {
			_ = s.Close()
			t.Fatalf("json.Marshal(ControlState) leaked confirm_secret: %s", marshaledCS)
		}

		var exportedBuf bytes.Buffer
		if err := auth.ExportControl(ctx, &exportedBuf); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		if bytes.Contains(exportedBuf.Bytes(), []byte(sentinelSecret)) || bytes.Contains(exportedBuf.Bytes(), []byte("confirm_secret")) {
			_ = s.Close()
			t.Fatalf("ExportControl leaked confirm_secret: %s", exportedBuf.Bytes())
		}

		liveIns, err := s.InspectLiveStore(ctx, secRoot)
		if err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		liveJSON, _ := json.Marshal(liveIns)
		if liveIns.ControlState.ConfirmSecret != "" || bytes.Contains(liveJSON, []byte(sentinelSecret)) || bytes.Contains(liveJSON, []byte("confirm_secret")) {
			_ = s.Close()
			t.Fatalf("InspectLiveStore leaked confirm_secret: %s", liveJSON)
		}
		if liveIns.ControlSummary == nil || liveIns.ControlSummary.SystemID == "" {
			_ = s.Close()
			t.Fatalf("InspectLiveStore missing public ControlSummary: %+v", liveIns.ControlSummary)
		}
		_ = s.Close()

		offIns, err := InspectDeployment(ctx, secRoot)
		if err != nil {
			t.Fatal(err)
		}
		offJSON, _ := json.Marshal(offIns)
		if offIns.ControlState.ConfirmSecret != "" || bytes.Contains(offJSON, []byte(sentinelSecret)) || bytes.Contains(offJSON, []byte("confirm_secret")) {
			t.Fatalf("InspectDeployment leaked confirm_secret: %s", offJSON)
		}
		_ = strconv.Itoa
	})
}

func TestUnit1R2ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("Blocker1_VectorSpaceMigration_CompatibleRelabel_And_M3bMissingControlIdentity", func(t *testing.T) {
		targetDC := CurrentDataContract("test-local-embedding", "emb_target_v2_space", SupportedVectorDimensions)
		initCtrl := contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      "comp-r2",
			ActiveKernelGeneration: "kern-r2",
		}

		// 1a) Non-equivalent v1 space ("space-v1" != "emb_target_v2_space", same 512 dims):
		// Migrate resets incompatible derived vectors/orgs in isolated candidate, activates emb_target_v2_space,
		// preserves 100% of live assets, lexical postings, and system_id, and opens directly!
		nonEqRoot := filepath.Join(t.TempDir(), "v1-noneq-space")
		buildAuthenticV1DeploymentFixture(t, nonEqRoot, v1FixtureConfig{systemID: "ow_sys_noneq"})
		resNonEq, err := MigrateDeployment(ctx, nonEqRoot, MigrateOptions{
			DataContract:   targetDC,
			InitialControl: initCtrl,
			CompatibleVectorSpace: func(src, dst string) bool {
				return src == dst
			},
		})
		if err != nil {
			t.Fatalf("MigrateDeployment non-equivalent space failed: %v", err)
		}
		if resNonEq.PreservedOrgs != 0 || resNonEq.LiveAssets < 2 {
			t.Fatalf("unexpected non-eq migrate result: %+v", resNonEq)
		}
		insNonEq, err := InspectDeployment(ctx, nonEqRoot)
		if err != nil || insNonEq.ActiveVectorSpace != "emb_target_v2_space" || !insNonEq.HasControl || insNonEq.AccessSystemID != "ow_sys_noneq" {
			t.Fatalf("migrated non-eq inspection mismatch: err=%v ins=%+v", err, insNonEq)
		}
		if err := ValidateV2StoreContract(insNonEq, targetDC); err != nil {
			t.Fatalf("ValidateV2StoreContract after non-eq migrate failed: %v", err)
		}
		depOpts := deploymentOptions()
		depOpts.DataContract = &targetDC
		depOpts.VectorSpace = targetDC.VectorSpace
		stOpen, err := OpenDeployment(ctx, nonEqRoot, depOpts)
		if err != nil {
			t.Fatalf("OpenDeployment after non-eq migrate failed: %v", err)
		}
		authOpen, err := stOpen.OpenControlAuthority(ctx, initCtrl, ControlOpenPolicy{AcceptCompatible: true, DataContract: &targetDC})
		if err != nil {
			_ = stOpen.Close()
			t.Fatalf("OpenControlAuthority after non-eq migrate failed: %v", err)
		}
		if gotSys := authOpen.ReadControl().InformationControl.SystemID; gotSys != "ow_sys_noneq" {
			_ = stOpen.Close()
			t.Fatalf("system_id changed after non-eq migrate: got %q", gotSys)
		}
		rc, err := stOpen.OpenContent(ctx, "proven-clean", 1)
		if err != nil {
			_ = stOpen.Close()
			t.Fatalf("OpenContent(proven-clean) after non-eq migrate failed: %v", err)
		}
		_ = rc.Close()
		_ = stOpen.Close()

		// 1b) Verified-equivalent v1 space ("space-v1" == equivalent to "emb_target_v2_space"):
		// Relabels generation/vector tables in place and keeps PreservedOrgs > 0!
		eqRoot := filepath.Join(t.TempDir(), "v1-equiv-space")
		buildAuthenticV1DeploymentFixture(t, eqRoot, v1FixtureConfig{systemID: "ow_sys_equiv"})
		resEq, err := MigrateDeployment(ctx, eqRoot, MigrateOptions{
			DataContract:   targetDC,
			InitialControl: initCtrl,
			CompatibleVectorSpace: func(src, dst string) bool {
				return (src == "space-v1" && dst == "emb_target_v2_space") || src == dst
			},
		})
		if err != nil {
			t.Fatalf("MigrateDeployment equivalent space failed: %v", err)
		}
		if resEq.PreservedOrgs != 1 {
			t.Fatalf("expected PreservedOrgs=1 on equivalent space relabel, got %+v", resEq)
		}
		insEq, err := InspectDeployment(ctx, eqRoot)
		if err != nil || insEq.ActiveVectorSpace != "emb_target_v2_space" {
			t.Fatalf("migrated equiv space inspection mismatch: err=%v ins=%+v", err, insEq)
		}

		// 1c) M3-b cutpoint where activated target lacks authority_header row (and where target has spoofed system_id):
		// Resume via MigrateDeployment AND OpenDeployment MUST refuse, retain source & migrate.json, and NEVER invent a new system_id!
		m3bRoot := filepath.Join(t.TempDir(), "v1-m3b-missing-auth")
		sourceDB := buildAuthenticV1DeploymentFixture(t, m3bRoot, v1FixtureConfig{systemID: "ow_sys_must_preserve"})
		stopM3b := errors.New("stop-at-m3b")
		m3bRes, err := MigrateDeployment(ctx, m3bRoot, MigrateOptions{
			DataContract:          targetDC,
			InitialControl:        initCtrl,
			CompatibleVectorSpace: func(src, dst string) bool { return true },
			AfterStep: func(step string) error {
				if step == "M3-b" {
					return stopM3b
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3b) {
			t.Fatalf("expected stop-at-m3b, got %v", err)
		}
		targetDB := filepath.Join(m3bRoot, "stores", m3bRes.TargetID, "ownward.sqlite")
		migFile := filepath.Join(m3bRoot, "migrate.json")

		// Corrupt target by deleting the sole authority_header row!
		rawTgt, err := sql.Open("sqlite", filepath.ToSlash(targetDB))
		if err != nil {
			t.Fatal(err)
		}
		var savedHdr []byte
		if err := rawTgt.QueryRow("SELECT data FROM authority_header WHERE singleton=1").Scan(&savedHdr); err != nil {
			_ = rawTgt.Close()
			t.Fatal(err)
		}
		if _, err := rawTgt.Exec("DELETE FROM authority_header; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = rawTgt.Close()
			t.Fatal(err)
		}
		_ = rawTgt.Close()

		if _, err := MigrateDeployment(ctx, m3bRoot, MigrateOptions{DataContract: targetDC, InitialControl: initCtrl}); err == nil {
			t.Fatal("Blocker 1 regression: MigrateDeployment succeeded at M3-b despite missing authority_header")
		}
		if _, err := os.Stat(sourceDB); err != nil {
			t.Fatalf("Blocker 1 regression: sourceDB deleted when target lacked authority_header: %v", err)
		}
		if _, err := os.Stat(migFile); err != nil {
			t.Fatalf("Blocker 1 regression: migrate.json deleted when target lacked authority_header: %v", err)
		}
		if st, err := OpenDeployment(ctx, m3bRoot, depOpts); err == nil {
			_ = st.Close()
			t.Fatal("Blocker 1 regression: OpenDeployment succeeded at M3-b despite missing authority_header")
		}
		// Direct OpenControlAuthority on the corrupt activated target store MUST also refuse without overwriting access_header.system!
		directSt, err := Open(ctx, targetDB, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directSt.OpenControlAuthority(ctx, initCtrl, ControlOpenPolicy{AcceptCompatible: true, DataContract: &targetDC}); err == nil {
			_ = directSt.Close()
			t.Fatal("Blocker 1 regression: OpenControlAuthority initialized new system_id on existing activated store")
		}
		var stillSys string
		if err := directSt.writer.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&stillSys); err != nil || stillSys != "ow_sys_must_preserve" {
			_ = directSt.Close()
			t.Fatalf("access_header.system altered: got %q err=%v", stillSys, err)
		}
		_ = directSt.Close()

		// Also test spoofed system_id mismatch between authority_header+access_header in target vs source!
		rawTgt2, err := sql.Open("sqlite", filepath.ToSlash(targetDB))
		if err != nil {
			t.Fatal(err)
		}
		spoofedCS, _ := decodePersistedControlHeader(savedHdr)
		spoofedCS.InformationControl.SystemID = "ow_spoofed_different_sys"
		spoofedBytes, _ := encodePersistedControlHeader(spoofedCS)
		if _, err := rawTgt2.Exec("INSERT INTO authority_header VALUES(1,?)", spoofedBytes); err != nil {
			_ = rawTgt2.Close()
			t.Fatal(err)
		}
		if _, err := rawTgt2.Exec("UPDATE access_header SET system='ow_spoofed_different_sys' WHERE singleton=1; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = rawTgt2.Close()
			t.Fatal(err)
		}
		_ = rawTgt2.Close()
		if _, err := MigrateDeployment(ctx, m3bRoot, MigrateOptions{DataContract: targetDC, InitialControl: initCtrl}); err == nil {
			t.Fatal("Blocker 1 regression: MigrateDeployment accepted M3-b target with discontinuous system_id")
		}
		if _, err := os.Stat(sourceDB); err != nil {
			t.Fatalf("sourceDB deleted on discontinuous system_id: %v", err)
		}

		// Restore original authority_header & access_header -> M3-b resume succeeds cleanly!
		rawTgt3, err := sql.Open("sqlite", filepath.ToSlash(targetDB))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawTgt3.Exec("UPDATE authority_header SET data=? WHERE singleton=1", savedHdr); err != nil {
			_ = rawTgt3.Close()
			t.Fatal(err)
		}
		if _, err := rawTgt3.Exec("UPDATE access_header SET system='ow_sys_must_preserve' WHERE singleton=1; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = rawTgt3.Close()
			t.Fatal(err)
		}
		_ = rawTgt3.Close()
		if _, err := MigrateDeployment(ctx, m3bRoot, MigrateOptions{DataContract: targetDC, InitialControl: initCtrl}); err != nil {
			t.Fatalf("clean M3-b resume after restoring valid control identity failed: %v", err)
		}
	})

	t.Run("Blocker2_CorruptMissingDraftChunks_And_TruncatedExportManifest", func(t *testing.T) {
		// 2a) Missing content_chunks where payloads.content_bytes == 25:
		corruptRoot := filepath.Join(t.TempDir(), "v1-corrupt-draft")
		srcDB := buildAuthenticV1DeploymentFixture(t, corruptRoot, v1FixtureConfig{systemID: "ow_draft_corrupt", withDraft: true})

		rawDB, err := sql.Open("sqlite", filepath.ToSlash(srcDB))
		if err != nil {
			t.Fatal(err)
		}
		var draftPayload string
		if err := rawDB.QueryRow("SELECT payload FROM owner_drafts LIMIT 1").Scan(&draftPayload); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if _, err := rawDB.Exec("DELETE FROM content_chunks WHERE payload=? AND part=0; PRAGMA wal_checkpoint(TRUNCATE);", draftPayload); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		_ = rawDB.Close()

		badOut := filepath.Join(t.TempDir(), "bad-draft-export")
		if _, err := ExportDraftsFromDeployment(ctx, corruptRoot, badOut); err == nil {
			t.Fatal("Blocker 2 regression: ExportDraftsFromDeployment succeeded despite missing content_chunks for 25B draft")
		}
		if _, err := os.Stat(filepath.Join(badOut, "export-manifest.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("export-manifest.json written despite corrupt draft chunks: %v", err)
		}

		// 2b) Valid 25-byte draft exported cleanly, then manifest truncated right before closing root `}` (and with trailing garbage):
		truncRoot := filepath.Join(t.TempDir(), "v1-trunc-manifest")
		truncSrcDB := buildAuthenticV1DeploymentFixture(t, truncRoot, v1FixtureConfig{systemID: "ow_draft_trunc", withDraft: true})
		validExportDir := filepath.Join(t.TempDir(), "valid-draft-export")
		if _, err := ExportDraftsFromDeployment(ctx, truncRoot, validExportDir); err != nil {
			t.Fatalf("valid ExportDraftsFromDeployment failed: %v", err)
		}
		manifestPath := filepath.Join(validExportDir, "export-manifest.json")
		fullManifestBytes, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		trimmed := bytes.TrimRight(fullManifestBytes, " \t\r\n")
		if len(trimmed) == 0 || trimmed[len(trimmed)-1] != '}' {
			t.Fatalf("unexpected manifest ending: %q", string(trimmed))
		}
		// Write truncated manifest missing closing '}'!
		if err := os.WriteFile(manifestPath, trimmed[:len(trimmed)-1], 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, truncRoot, MigrateOptions{DropDrafts: true, DraftExportManifest: manifestPath}); err == nil {
			t.Fatal("Blocker 2 regression: MigrateDeployment accepted truncated export-manifest.json missing closing '}'")
		}
		if _, err := os.Stat(truncSrcDB); err != nil {
			t.Fatalf("source DB deleted despite truncated manifest: %v", err)
		}

		// Write manifest with trailing garbage after '}'!
		if err := os.WriteFile(manifestPath, append(append([]byte(nil), fullManifestBytes...), []byte("TRAILING")...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, truncRoot, MigrateOptions{DropDrafts: true, DraftExportManifest: manifestPath}); err == nil {
			t.Fatal("Blocker 2 regression: MigrateDeployment accepted export-manifest.json with trailing garbage")
		}

		// Restore intact manifest -> MigrateDeployment succeeds!
		if err := os.WriteFile(manifestPath, fullManifestBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, truncRoot, MigrateOptions{DropDrafts: true, DraftExportManifest: manifestPath}); err != nil {
			t.Fatalf("MigrateDeployment with restored intact manifest failed: %v", err)
		}
	})

	t.Run("Major3_BoundedMemory2048LegacyForgetOperationsWith64TargetsEach", func(t *testing.T) {
		fgtRoot := filepath.Join(t.TempDir(), "v1-2048-forgets")
		srcDB := buildAuthenticV1DeploymentFixture(t, fgtRoot, v1FixtureConfig{systemID: "ow_2048_forgets"})

		// Seed 2,048 completed legacy forget operations x 64 targets (~17.5 MiB raw JSON) + 1 cleaning operation!
		rawDB, err := sql.Open("sqlite", filepath.ToSlash(srcDB))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := rawDB.Begin()
		if err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		insOpStmt, err := tx.Prepare("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,?,?,'complete',?,0)")
		if err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		insAuthStmt, err := tx.Prepare("INSERT INTO authority_items(kind,id,sequence,state,data) VALUES('operations',?,?,'completed',?)")
		if err != nil {
			_ = insOpStmt.Close()
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		insTgtStmt, err := tx.Prepare("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,?,?)")
		if err != nil {
			_ = insAuthStmt.Close()
			_ = insOpStmt.Close()
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		const opCount = 2048
		const targetsPerOp = 64
		var totalRawAuditBytes int
		for i := 0; i < opCount; i++ {
			opID := fmt.Sprintf("hist-fgt-%05d", i)
			targets := make([]contract.AssetVersion, targetsPerOp)
			for j := 0; j < targetsPerOp; j++ {
				targets[j] = contract.AssetVersion{
					ID:       fmt.Sprintf("erased-asset-%05d-%02d", i, j),
					Revision: 1,
				}
			}
			auditObj := map[string]any{
				"request": map[string]any{
					"id":        opID,
					"operation": "forget",
					"targets":   targets,
					"note":      strings.Repeat("legacy-audit-pad-", 340),
				},
				"status": "completed",
			}
			auditBytes, _ := json.Marshal(auditObj)
			totalRawAuditBytes += len(auditBytes)
			if _, err := insOpStmt.Exec(opID, "owner-v1", "", targetsPerOp); err != nil {
				_ = insTgtStmt.Close()
				_ = insAuthStmt.Close()
				_ = insOpStmt.Close()
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatal(err)
			}
			if _, err := insAuthStmt.Exec(opID, i+1, auditBytes); err != nil {
				_ = insTgtStmt.Close()
				_ = insAuthStmt.Close()
				_ = insOpStmt.Close()
				_ = tx.Rollback()
				_ = rawDB.Close()
				t.Fatal(err)
			}
			for _, tv := range targets {
				if _, err := insTgtStmt.Exec(opID, tv.ID, tv.Revision); err != nil {
					_ = insTgtStmt.Close()
					_ = insAuthStmt.Close()
					_ = insOpStmt.Close()
					_ = tx.Rollback()
					_ = rawDB.Close()
					t.Fatal(err)
				}
			}
		}
		_ = insTgtStmt.Close()
		_ = insAuthStmt.Close()
		_ = insOpStmt.Close()
		// Add 1 active cleaning operation targeting "unproven-zero-del" (revision 1) with empty v1 digest!
		cleanTargets := []contract.AssetVersion{{ID: "unproven-zero-del", Revision: 1}}
		cleanAudit, _ := json.Marshal(map[string]any{
			"request": map[string]any{"id": "hist-cleaning-active", "operation": "forget", "targets": cleanTargets},
			"status":  "cleaning",
		})
		if _, err := tx.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES('hist-cleaning-active','owner-v1','','cleaning',1,1)"); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES('hist-cleaning-active','unproven-zero-del',1)"); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO authority_items(kind,id,sequence,state,data) VALUES('operations','hist-cleaning-active',99999,'cleaning',?)", cleanAudit); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		_, _ = rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		_ = rawDB.Close()

		if totalRawAuditBytes < 16*1024*1024 {
			t.Fatalf("expected >= 16 MiB raw legacy audit JSON, got %d bytes", totalRawAuditBytes)
		}

		// Measure Go HeapAlloc baseline and peak during M2 conversion under 20 MiB budget!
		var msBase, msDuring runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&msBase)

		budget := testCompatBudget(t)
		migRes, err := MigrateDeployment(ctx, fgtRoot, MigrateOptions{
			Budget: budget,
			AfterStep: func(step string) error {
				if step == "M2-after-convert" {
					runtime.ReadMemStats(&msDuring)
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("MigrateDeployment on 2,048 x 64 legacy forgets failed: %v", err)
		}
		if migRes.ContinuedForgets < 1 {
			t.Fatalf("expected ContinuedForgets >= 1, got %+v", migRes)
		}
		var heapDelta uint64
		if msDuring.HeapInuse > msBase.HeapInuse {
			heapDelta = msDuring.HeapInuse - msBase.HeapInuse
		}
		t.Logf("Major3 2048x64: totalRawAuditBytes=%d, baseHeapInuse=%d, m2HeapInuse=%d, heapDelta=%d",
			totalRawAuditBytes, msBase.HeapInuse, msDuring.HeapInuse, heapDelta)
		if heapDelta > 12*1024*1024 {
			t.Fatalf("Major 3 regression: HeapInuse grew by %d bytes (> 12 MiB) during 2,048-op migration", heapDelta)
		}

		// Open migrated v2 store, verify all 2,049 operations migrated and same-param replay works!
		depOpts := deploymentOptions()
		depOpts.PauseMaintenance = true
		s2, err := OpenDeployment(ctx, fgtRoot, depOpts)
		if err != nil {
			t.Fatal(err)
		}
		defer s2.Close()
		var migratedOps int
		if err := s2.writer.QueryRowContext(ctx, "SELECT count(*) FROM forget_operations").Scan(&migratedOps); err != nil || migratedOps < opCount+1 {
			t.Fatalf("expected >= %d migrated forget_operations, got %d (err=%v)", opCount+1, migratedOps, err)
		}
		stRec, err := s2.ForgetStatus(ctx, "hist-cleaning-active")
		if err != nil || stRec.Status != "cleaning" || len(stRec.Targets) != 1 || stRec.Targets[0].ID != "unproven-zero-del" {
			t.Fatalf("ForgetStatus(hist-cleaning-active) mismatch: err=%v rec=%+v", err, stRec)
		}
		replayRec, err := s2.ProposeForget(ctx, contract.ForgetRequest{
			ID:      "hist-cleaning-active",
			Targets: cleanTargets,
		})
		if err != nil || replayRec.Status != "cleaning" || len(replayRec.Targets) != 1 {
			t.Fatalf("idempotent replay of hist-cleaning-active failed: err=%v rec=%+v", err, replayRec)
		}
		if _, err := s2.ProposeForget(ctx, contract.ForgetRequest{
			ID:      "hist-cleaning-active",
			Targets: []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
		}); !errors.Is(err, contract.ErrForgetConflict) {
			t.Fatalf("expected ErrForgetConflict on mismatched targets, got %v", err)
		}
	})
}

func TestUnit1R3ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("Blocker1_CandidateMissingAssetRow_MissingChunk_OriginalChunk_And_M3bResumeMissingChunk", func(t *testing.T) {
		// 1a) M1-after-copy loses 1 live asset row in candidate (source has >=3 live assets):
		lostRowRoot := filepath.Join(t.TempDir(), "v1-lost-row")
		lostRowSrcDB := buildAuthenticV1DeploymentFixture(t, lostRowRoot, v1FixtureConfig{systemID: "ow_r3_lost_row"})
		var lostRowPtr storagePointer
		_ = readSmallJSON(filepath.Join(lostRowRoot, "storage.json"), &lostRowPtr)
		_, err := MigrateDeployment(ctx, lostRowRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M1-after-copy" {
					j, jErr := ReadMigrationJournal(lostRowRoot)
					if jErr != nil {
						return jErr
					}
					tDB := filepath.Join(lostRowRoot, "stores", j.TargetID, "ownward.sqlite")
					raw, oErr := sql.Open("sqlite", filepath.ToSlash(tDB))
					if oErr != nil {
						return oErr
					}
					_, eErr := raw.Exec("PRAGMA foreign_keys=OFF; DELETE FROM assets WHERE id='proven-clean'; PRAGMA wal_checkpoint(TRUNCATE);")
					_ = raw.Close()
					return eErr
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("R3 Blocker 1 regression: MigrateDeployment accepted candidate that lost an asset row during M1")
		}
		if _, statErr := os.Stat(lostRowSrcDB); statErr != nil {
			t.Fatalf("sourceDB deleted despite lost asset row in candidate: %v", statErr)
		}
		var afterPtr storagePointer
		if err := readSmallJSON(filepath.Join(lostRowRoot, "storage.json"), &afterPtr); err != nil || afterPtr.ID != lostRowPtr.ID {
			t.Fatalf("storage.json altered despite failed M2 parity check: %+v err=%v", afterPtr, err)
		}

		// 1b) M1-after-copy loses part=0 content_chunks in candidate while payloads.digest & content_bytes stay unchanged:
		lostChunkRoot := filepath.Join(t.TempDir(), "v1-lost-chunk")
		lostChunkSrcDB := buildAuthenticV1DeploymentFixture(t, lostChunkRoot, v1FixtureConfig{systemID: "ow_r3_lost_chunk"})
		_, err = MigrateDeployment(ctx, lostChunkRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M1-after-copy" {
					j, jErr := ReadMigrationJournal(lostChunkRoot)
					if jErr != nil {
						return jErr
					}
					tDB := filepath.Join(lostChunkRoot, "stores", j.TargetID, "ownward.sqlite")
					raw, oErr := sql.Open("sqlite", filepath.ToSlash(tDB))
					if oErr != nil {
						return oErr
					}
					_, eErr := raw.Exec("PRAGMA foreign_keys=OFF; DELETE FROM content_chunks WHERE part=0 AND payload=(SELECT payload FROM assets WHERE id='proven-clean'); PRAGMA wal_checkpoint(TRUNCATE);")
					_ = raw.Close()
					return eErr
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("R3 Blocker 1 regression: MigrateDeployment accepted candidate with missing content_chunks")
		}
		if _, statErr := os.Stat(lostChunkSrcDB); statErr != nil {
			t.Fatalf("sourceDB deleted despite missing content_chunks in candidate: %v", statErr)
		}

		// 1c) M1-after-copy loses retained asset_originals content_chunks in candidate:
		lostOrigRoot := filepath.Join(t.TempDir(), "v1-lost-orig-chunk")
		lostOrigSrcDB := buildAuthenticV1DeploymentFixture(t, lostOrigRoot, v1FixtureConfig{systemID: "ow_r3_lost_orig"})
		{
			raw, oErr := sql.Open("sqlite", filepath.ToSlash(lostOrigSrcDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			origBody := []byte("RETAINED_ORIGINAL_V1_EVIDENCE_29B")
			origSum := sha256.Sum256(origBody)
			origHex := hex.EncodeToString(origSum[:])
			if _, eErr := raw.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('orig-pl-r3','op-orig','published',?,2,?)", len(origBody), origHex); eErr != nil {
				_ = raw.Close()
				t.Fatal(eErr)
			}
			if _, eErr := raw.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('orig-pl-r3',0,0,?)", origBody); eErr != nil {
				_ = raw.Close()
				t.Fatal(eErr)
			}
			if _, eErr := raw.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('orig-pl-r3',1,0,'{}'); INSERT INTO asset_originals(asset,revision,payload) VALUES('proven-clean',1,'orig-pl-r3'); PRAGMA wal_checkpoint(TRUNCATE);"); eErr != nil {
				_ = raw.Close()
				t.Fatal(eErr)
			}
			_ = raw.Close()
		}
		_, err = MigrateDeployment(ctx, lostOrigRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M1-after-copy" {
					j, _ := ReadMigrationJournal(lostOrigRoot)
					tDB := filepath.Join(lostOrigRoot, "stores", j.TargetID, "ownward.sqlite")
					raw, oErr := sql.Open("sqlite", filepath.ToSlash(tDB))
					if oErr != nil {
						return oErr
					}
					_, eErr := raw.Exec("PRAGMA foreign_keys=OFF; DELETE FROM content_chunks WHERE payload='orig-pl-r3' AND part=0; PRAGMA wal_checkpoint(TRUNCATE);")
					_ = raw.Close()
					return eErr
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("R3 Blocker 1 regression: MigrateDeployment accepted candidate with missing asset_originals chunk")
		}

		// Positive control on lostOrigRoot without fault injection: migrates cleanly and reads back both body and original!
		if _, err := MigrateDeployment(ctx, lostOrigRoot, MigrateOptions{}); err != nil {
			t.Fatalf("clean migration after aborting faulted M1 failed: %v", err)
		}
		stClean, err := OpenDeployment(ctx, lostOrigRoot, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		origRev, origRC, err := stClean.OpenOriginal(ctx, "proven-clean", false)
		if err != nil {
			_ = stClean.Close()
			t.Fatalf("OpenOriginal after clean migration failed: %v", err)
		}
		origGot, err := io.ReadAll(origRC)
		_ = origRC.Close()
		_ = stClean.Close()
		if err != nil || origRev != 1 || string(origGot) != "RETAINED_ORIGINAL_V1_EVIDENCE_29B" {
			t.Fatalf("retained original mismatch after migration: rev=%d body=%q err=%v", origRev, string(origGot), err)
		}

		// 1d) M3-b interrupted: source intact, candidate loses part=0 chunk (0B vs expected >0B):
		// BOTH MigrateDeployment AND OpenDeployment MUST refuse and preserve sourceDB & migrate.json,
		// AND direct OpenContent on missing-chunk store returns io.ErrUnexpectedEOF!
		m3bChunkRoot := filepath.Join(t.TempDir(), "v1-m3b-missing-chunk")
		m3bSrcDB := buildAuthenticV1DeploymentFixture(t, m3bChunkRoot, v1FixtureConfig{systemID: "ow_r3_m3b_chunk"})
		stopM3b := errors.New("stop-m3b")
		m3bRes, err := MigrateDeployment(ctx, m3bChunkRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-b" {
					return stopM3b
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3b) {
			t.Fatalf("expected stop-m3b, got %v", err)
		}
		m3bTargetDB := filepath.Join(m3bChunkRoot, "stores", m3bRes.TargetID, "ownward.sqlite")
		{
			raw, oErr := sql.Open("sqlite", filepath.ToSlash(m3bTargetDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			if _, eErr := raw.Exec("PRAGMA foreign_keys=OFF; DELETE FROM content_chunks WHERE part=0 AND payload=(SELECT payload FROM assets WHERE id='proven-clean'); PRAGMA wal_checkpoint(TRUNCATE);"); eErr != nil {
				_ = raw.Close()
				t.Fatal(eErr)
			}
			_ = raw.Close()
		}
		if _, err := MigrateDeployment(ctx, m3bChunkRoot, MigrateOptions{}); err == nil {
			t.Fatal("R3 Blocker 1 regression: MigrateDeployment resumed M3-b and deleted source despite candidate missing content_chunks")
		}
		if _, statErr := os.Stat(m3bSrcDB); statErr != nil {
			t.Fatalf("sourceDB deleted at M3-b despite candidate missing content_chunks: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(m3bChunkRoot, "migrate.json")); statErr != nil {
			t.Fatalf("migrate.json deleted at M3-b despite candidate missing content_chunks: %v", statErr)
		}
		if st, err := OpenDeployment(ctx, m3bChunkRoot, deploymentOptions()); err == nil {
			_ = st.Close()
			t.Fatal("R3 Blocker 1 regression: OpenDeployment resumed M3-b despite candidate missing content_chunks")
		}
		// Verify OpenContent itself returns io.ErrUnexpectedEOF on missing chunks instead of silent empty EOF!
		directCorrupt, err := Open(ctx, m3bTargetDB, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
		if err != nil {
			t.Fatal(err)
		}
		rcCorrupt, err := directCorrupt.OpenContent(ctx, "proven-clean", 1)
		if err != nil {
			_ = directCorrupt.Close()
			t.Fatal(err)
		}
		_, readErr := io.ReadAll(rcCorrupt)
		_ = rcCorrupt.Close()
		_ = directCorrupt.Close()
		if !errors.Is(readErr, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF from OpenContent when chunk missing, got %v", readErr)
		}
	})

	t.Run("Blocker2_ThreeStateSourceDirOwnership_RenamedDB_AbsentDir_And_ReclaimTicketPartialDelete", func(t *testing.T) {
		m3bOwnRoot := filepath.Join(t.TempDir(), "v1-m3b-ownership")
		srcDB := buildAuthenticV1DeploymentFixture(t, m3bOwnRoot, v1FixtureConfig{systemID: "ow_r3_ownership"})
		srcDir := filepath.Dir(srcDB)
		stopM3b := errors.New("stop-m3b-own")
		_, err := MigrateDeployment(ctx, m3bOwnRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-b" {
					return stopM3b
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3b) {
			t.Fatalf("expected stop-m3b-own, got %v", err)
		}

		// 2a) Rename ownward.sqlite -> renamed.sqlite inside sourceDir:
		renamedDB := filepath.Join(srcDir, "renamed.sqlite")
		if err := os.Rename(srcDB, renamedDB); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, m3bOwnRoot, MigrateOptions{}); err == nil {
			t.Fatal("R3 Blocker 2 regression: MigrateDeployment deleted non-empty sourceDir when ownward.sqlite was renamed")
		}
		if _, statErr := os.Stat(renamedDB); statErr != nil {
			t.Fatalf("renamed.sqlite deleted when source ownership could not be verified: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(m3bOwnRoot, "migrate.json")); statErr != nil {
			t.Fatalf("migrate.json deleted when source ownership failed: %v", statErr)
		}
		if st, err := OpenDeployment(ctx, m3bOwnRoot, deploymentOptions()); err == nil {
			_ = st.Close()
			t.Fatal("R3 Blocker 2 regression: OpenDeployment deleted non-empty sourceDir when ownward.sqlite was renamed")
		}

		// Restore ownward.sqlite, then add an unknown extra file inside sourceDir -> MUST also refuse!
		if err := os.Rename(renamedDB, srcDB); err != nil {
			t.Fatal(err)
		}
		unknownFile := filepath.Join(srcDir, "unowned-note.txt")
		if err := os.WriteFile(unknownFile, []byte("do not delete"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, m3bOwnRoot, MigrateOptions{}); err == nil {
			t.Fatal("R3 Blocker 2 regression: MigrateDeployment deleted sourceDir containing unknown file")
		}
		if _, statErr := os.Stat(unknownFile); statErr != nil {
			t.Fatalf("unowned-note.txt deleted: %v", statErr)
		}
		_ = os.Remove(unknownFile)

		// 2b) Simulate interrupted partial deletion with mismatched vs matching durable reclaim ticket:
		j, err := ReadMigrationJournal(m3bOwnRoot)
		if err != nil {
			t.Fatal(err)
		}
		// Remove ownward.sqlite leaving only a leftover -wal file and a MISMATCHED ticket -> MUST refuse!
		savedSrcBytes, err := os.ReadFile(srcDB)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(srcDB)
		leftoverWAL := filepath.Join(srcDir, "ownward.sqlite-wal")
		if err := os.WriteFile(leftoverWAL, []byte("leftover-wal"), 0o600); err != nil {
			t.Fatal(err)
		}
		j.SourceReclaimTicket = "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff6666"
		if err := writeDurableJSON(filepath.Join(m3bOwnRoot, "migrate.json"), j); err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(filepath.Join(srcDir, sourceReclaimTicketFile), sourceReclaimTicket{
			SourceID: j.SourceID,
			TargetID: j.TargetID,
			Ticket:   "different_ticket_value",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, m3bOwnRoot, MigrateOptions{}); err == nil {
			t.Fatal("R3 Blocker 2 regression: MigrateDeployment accepted mismatched source reclaim ticket")
		}
		if _, statErr := os.Stat(leftoverWAL); statErr != nil {
			t.Fatalf("leftoverWAL deleted despite mismatched reclaim ticket: %v", statErr)
		}

		// Now write MATCHING directory-bound reclaim ticket -> partial deletion resumes cleanly!
		if err := writeDurableJSON(filepath.Join(srcDir, sourceReclaimTicketFile), sourceReclaimTicket{
			SourceID: j.SourceID,
			TargetID: j.TargetID,
			Ticket:   j.SourceReclaimTicket,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, m3bOwnRoot, MigrateOptions{}); err != nil {
			t.Fatalf("resume with matching source reclaim ticket failed: %v", err)
		}
		if _, statErr := os.Stat(srcDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected sourceDir removed after matching reclaim ticket resume, got %v", statErr)
		}
		_ = savedSrcBytes

		// 2c) M3-c control case: sourceDir already completely removed, only migrate.json remains -> idempotent cleanup succeeds!
		m3cRoot := filepath.Join(t.TempDir(), "v1-m3c-absent-source")
		m3cSrcDB := buildAuthenticV1DeploymentFixture(t, m3cRoot, v1FixtureConfig{systemID: "ow_r3_m3c_clean"})
		stopM3c := errors.New("stop-m3c")
		_, err = MigrateDeployment(ctx, m3cRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-c" {
					return stopM3c
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3c) {
			t.Fatalf("expected stop-m3c, got %v", err)
		}
		if err := os.RemoveAll(filepath.Dir(m3cSrcDB)); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, m3cRoot, MigrateOptions{}); err != nil {
			t.Fatalf("M3-c resume with already-removed sourceDir failed: %v", err)
		}
		stM3c, err := OpenDeployment(ctx, m3cRoot, deploymentOptions())
		if err != nil {
			t.Fatalf("OpenDeployment after M3-c idempotent cleanup failed: %v", err)
		}
		rcM3c, err := stM3c.OpenContent(ctx, "proven-clean", 1)
		if err != nil {
			_ = stM3c.Close()
			t.Fatal(err)
		}
		_ = rcM3c.Close()
		_ = stM3c.Close()
	})
}

func TestUnit1R4ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	fileSHA256 := func(t *testing.T, p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	t.Run("Blocker1_MetadataPart1TamperAndMissingOriginalPart1BlockedBeforeSourceDelete", func(t *testing.T) {
		// 1A) Equal-length context tamper ("alpha" -> "bravo") in candidate part=1 after M1 MUST fail M2!
		ctxRoot := filepath.Join(t.TempDir(), "v1-ctx-tamper")
		srcDB := buildAuthenticV1DeploymentFixture(t, ctxRoot, v1FixtureConfig{systemID: "ow_r4_ctx"})
		{
			rawSrc, err := sql.Open("sqlite", filepath.ToSlash(srcDB))
			if err != nil {
				t.Fatal(err)
			}
			var pl string
			if err := rawSrc.QueryRow("SELECT payload FROM assets WHERE id='proven-clean'").Scan(&pl); err != nil {
				_ = rawSrc.Close()
				t.Fatal(err)
			}
			alphaJSON := []byte(`{"contexts":[{"category":"env","value":"alpha"}]}`)
			for _, stepFn := range []func() error{
				func() error {
					_, e := rawSrc.Exec("DELETE FROM content_chunks WHERE payload=? AND part=1", pl)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES(?,1,0,?)", pl, alphaJSON)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("UPDATE payloads SET details_bytes=? WHERE id=?", len(alphaJSON), pl)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
					return e
				},
			} {
				if err := stepFn(); err != nil {
					_ = rawSrc.Close()
					t.Fatal(err)
				}
			}
			_ = rawSrc.Close()
		}

		var tamperedTargetID string
		_, err := MigrateDeployment(ctx, ctxRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M1-after-copy" {
					j, jErr := ReadMigrationJournal(ctxRoot)
					if jErr != nil {
						return jErr
					}
					tamperedTargetID = j.TargetID
					tgtDB := filepath.Join(ctxRoot, "stores", tamperedTargetID, "ownward.sqlite")
					rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(tgtDB))
					if oErr != nil {
						return oErr
					}
					bravoJSON := []byte(`{"contexts":[{"category":"env","value":"bravo"}]}`)
					_, eErr := rawTgt.Exec("UPDATE content_chunks SET bytes=? WHERE part=1 AND payload=(SELECT payload FROM assets WHERE id='proven-clean')", bravoJSON)
					if eErr == nil {
						_, eErr = rawTgt.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
					}
					_ = rawTgt.Close()
					return eErr
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("R4 Blocker 1A regression: MigrateDeployment succeeded when candidate part=1 context changed from alpha to equal-length bravo")
		}
		if _, statErr := os.Stat(srcDB); statErr != nil {
			t.Fatalf("source DB missing after M2 metadata tamper rejection: %v", statErr)
		}
		if err := AbortMigration(ctx, ctxRoot); err != nil {
			t.Fatalf("AbortMigration after M2 metadata tamper failed: %v", err)
		}

		// 1B) Retained original (`asset_originals`) missing part=1 metadata chunk at M3-b MUST fail before deleting source!
		origRoot := filepath.Join(t.TempDir(), "v1-orig-part1")
		origSrcDB := buildAuthenticV1DeploymentFixture(t, origRoot, v1FixtureConfig{systemID: "ow_r4_orig"})
		origDetailsJSON := []byte(`{"contexts":[{"category":"origin","value":"retained-original-v1-meta"}]}`)
		origBody := []byte("original v1 body bytes")
		origBodySum := sha256.Sum256(origBody)
		origBodyHex := hex.EncodeToString(origBodySum[:])
		{
			rawSrc, oErr := sql.Open("sqlite", filepath.ToSlash(origSrcDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			for _, stepFn := range []func() error{
				func() error {
					_, e := rawSrc.Exec("CREATE TABLE IF NOT EXISTS asset_originals(asset TEXT PRIMARY KEY, revision INTEGER NOT NULL, payload TEXT NOT NULL REFERENCES payloads(id)) WITHOUT ROWID")
					return e
				},
				func() error {
					_, e := rawSrc.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('orig-pl-1','op-orig-1','published',?,?,?)", len(origBody), len(origDetailsJSON), origBodyHex)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('orig-pl-1',0,0,?)", origBody)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('orig-pl-1',1,0,?)", origDetailsJSON)
					return e
				},
				func() error {
					_, e := rawSrc.Exec("UPDATE assets SET revision=2 WHERE id='proven-clean'")
					return e
				},
				func() error {
					_, e := rawSrc.Exec("INSERT INTO asset_originals(asset,revision,payload) VALUES('proven-clean',1,'orig-pl-1')")
					return e
				},
				func() error {
					_, e := rawSrc.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
					return e
				},
			} {
				if eErr := stepFn(); eErr != nil {
					_ = rawSrc.Close()
					t.Fatal(eErr)
				}
			}
			_ = rawSrc.Close()
		}

		stopM3b := errors.New("stop-r4-m3b")
		m3bRes, err := MigrateDeployment(ctx, origRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-b" {
					return stopM3b
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3b) {
			t.Fatalf("expected stop-r4-m3b, got %v", err)
		}
		origTgtDB := filepath.Join(origRoot, "stores", m3bRes.TargetID, "ownward.sqlite")
		{
			rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(origTgtDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			if _, eErr := rawTgt.Exec("PRAGMA foreign_keys=OFF; DELETE FROM content_chunks WHERE payload='orig-pl-1' AND part=1; PRAGMA wal_checkpoint(TRUNCATE);"); eErr != nil {
				_ = rawTgt.Close()
				t.Fatal(eErr)
			}
			_ = rawTgt.Close()
		}
		if _, err := MigrateDeployment(ctx, origRoot, MigrateOptions{}); err == nil {
			t.Fatal("R4 Blocker 1B regression: MigrateDeployment deleted source when retained original lacked part=1 metadata chunk")
		}
		if st, err := OpenDeployment(ctx, origRoot, deploymentOptions()); err == nil {
			_ = st.Close()
			t.Fatal("R4 Blocker 1B regression: OpenDeployment deleted source when retained original lacked part=1 metadata chunk")
		}
		if _, statErr := os.Stat(origSrcDB); statErr != nil {
			t.Fatalf("origSrcDB deleted despite missing original part=1 chunk: %v", statErr)
		}

		// Restore original part=1 chunk -> migration completes and OpenOriginal(details=true) reads exact 71B metadata!
		{
			rawTgt, oErr := sql.Open("sqlite", filepath.ToSlash(origTgtDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			if _, eErr := rawTgt.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('orig-pl-1',1,0,?)", origDetailsJSON); eErr != nil {
				_ = rawTgt.Close()
				t.Fatal(eErr)
			}
			_, _ = rawTgt.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			_ = rawTgt.Close()
		}
		if _, err := MigrateDeployment(ctx, origRoot, MigrateOptions{}); err != nil {
			t.Fatalf("MigrateDeployment after restoring original part=1 chunk failed: %v", err)
		}
		stOrig, err := OpenDeployment(ctx, origRoot, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer stOrig.Close()
		revOrig, rcOrigDet, err := stOrig.OpenOriginal(ctx, "proven-clean", true)
		if err != nil || revOrig != 1 {
			t.Fatalf("OpenOriginal(details=true) failed: rev=%d err=%v", revOrig, err)
		}
		gotOrigDet, err := io.ReadAll(rcOrigDet)
		_ = rcOrigDet.Close()
		if err != nil || !bytes.Equal(gotOrigDet, origDetailsJSON) {
			t.Fatalf("OpenOriginal(details=true) mismatch: err=%v got=%q want=%q", err, gotOrigDet, origDetailsJSON)
		}
	})

	t.Run("Blocker2_SourceWALBytesPreservedAndRegisteredScratchCopiesSweptAfterCrash", func(t *testing.T) {
		// 2A) Leave a real committed uncheckpointed WAL on a v1 store (by copying .sqlite + .sqlite-wal while connection is open before close checkpoints it!).
		stageRoot := filepath.Join(t.TempDir(), "v1-wal-stage")
		stageDB := buildAuthenticV1DeploymentFixture(t, stageRoot, v1FixtureConfig{systemID: "ow_r4_wal"})
		walRoot := filepath.Join(t.TempDir(), "v1-wal-live")
		if err := os.MkdirAll(filepath.Dir(strings.Replace(stageDB, stageRoot, walRoot, 1)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(walRoot, "assets"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := copyRegularFile(ctx, filepath.Join(stageRoot, "storage.json"), filepath.Join(walRoot, "storage.json")); err != nil {
			t.Fatal(err)
		}
		if err := copyRegularFile(ctx, filepath.Join(stageRoot, "assets", "manifest.json"), filepath.Join(walRoot, "assets", "manifest.json")); err != nil {
			t.Fatal(err)
		}
		walDB := strings.Replace(stageDB, stageRoot, walRoot, 1)
		{
			liveConnDB, err := sql.Open("sqlite", filepath.ToSlash(stageDB))
			if err != nil {
				t.Fatal(err)
			}
			liveConnDB.SetMaxOpenConns(1)
			// Disable auto-checkpoint and commit a real WAL transaction while holding the connection open!
			walBody := []byte("uncheckpointed committed WAL body")
			walSum := sha256.Sum256(walBody)
			walHex := hex.EncodeToString(walSum[:])
			for _, stepFn := range []func() error{
				func() error {
					_, e := liveConnDB.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;")
					return e
				},
				func() error {
					_, e := liveConnDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('wal-pl','op-wal','published',?,?,?)", len(walBody), 2, walHex)
					return e
				},
				func() error {
					_, e := liveConnDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('wal-pl',0,0,?)", walBody)
					return e
				},
				func() error {
					_, e := liveConnDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('wal-pl',1,0,'{}')")
					return e
				},
				func() error {
					_, e := liveConnDB.Exec("INSERT INTO assets(id,revision,created,updated,kind,payload,deleted) VALUES('wal-committed-asset',1,'2026-11-30T00:00:00Z','2026-11-30T00:00:00Z','general','wal-pl',0)")
					return e
				},
			} {
				if err := stepFn(); err != nil {
					_ = liveConnDB.Close()
					t.Fatal(err)
				}
			}
			// Copy .sqlite and .sqlite-wal (plus .sqlite-shm so mode=ro reads WAL without recovery, matching Codex's exact case AND also testing dirty WAL without -shm below!)
			for _, suf := range []string{"", "-wal", "-shm"} {
				if _, stErr := os.Stat(stageDB + suf); stErr == nil {
					if cErr := copyRegularFile(ctx, stageDB+suf, walDB+suf); cErr != nil {
						_ = liveConnDB.Close()
						t.Fatal(cErr)
					}
				}
			}
			_ = liveConnDB.Close()
		}
		walInfo, err := os.Stat(walDB + "-wal")
		if err != nil || walInfo.Size() == 0 {
			t.Fatalf("expected non-empty committed -wal file, got info=%v err=%v", walInfo, err)
		}
		preMainSHA := fileSHA256(t, walDB)
		preWalSHA := fileSHA256(t, walDB+"-wal")

		stopM1 := errors.New("stop-m1-wal-check")
		_, err = MigrateDeployment(ctx, walRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M1-after-copy" {
					return stopM1
				}
				return nil
			},
		})
		if !errors.Is(err, stopM1) {
			t.Fatalf("expected stop-m1-wal-check, got %v", err)
		}
		if gotMain := fileSHA256(t, walDB); gotMain != preMainSHA {
			t.Fatalf("R4 Blocker 2A regression: source ownward.sqlite SHA-256 mutated by baseline capture (%s -> %s)", preMainSHA, gotMain)
		}
		if gotWal := fileSHA256(t, walDB+"-wal"); gotWal != preWalSHA {
			t.Fatalf("R4 Blocker 2A regression: source ownward.sqlite-wal disappeared or mutated (%s -> %s)", preWalSHA, gotWal)
		}
		if err := AbortMigration(ctx, walRoot); err != nil {
			t.Fatalf("AbortMigration failed: %v", err)
		}
		if gotMain := fileSHA256(t, walDB); gotMain != preMainSHA {
			t.Fatalf("source ownward.sqlite SHA-256 mutated after AbortMigration (%s -> %s)", preMainSHA, gotMain)
		}
		if gotWal := fileSHA256(t, walDB+"-wal"); gotWal != preWalSHA {
			t.Fatalf("source ownward.sqlite-wal SHA-256 mutated after AbortMigration (%s -> %s)", preWalSHA, gotWal)
		}

		// Now remove -shm so InspectStoreCopy hits ErrNeedsExclusiveRecovery (recovery copy path), run full migration, and verify wal-committed-asset survived!
		_ = os.Remove(walDB + "-shm")
		if _, err := MigrateDeployment(ctx, walRoot, MigrateOptions{}); err != nil {
			t.Fatalf("full MigrateDeployment on unindexed WAL source failed: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(walRoot, migrationScratchLedgerFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected migrate-scratch.json cleaned up, got %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(walRoot, "scratch", "mig-verify")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected scratch/mig-verify cleaned up, got %v", statErr)
		}
		stWal, err := OpenDeployment(ctx, walRoot, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		rcWal, err := stWal.OpenContent(ctx, "wal-committed-asset", 1)
		if err != nil {
			_ = stWal.Close()
			t.Fatalf("wal-committed-asset missing after migration: %v", err)
		}
		_ = rcWal.Close()

		// 2B) Simulate killed process leaving a registered recovery copy in migrate-scratch.json + scratch/mig-verify/<id>:
		orphanCopyDir, err := acquireRegisteredMigrationScratchLocked(walRoot)
		if err != nil {
			_ = stWal.Close()
			t.Fatal(err)
		}
		orphanSentinelPath := filepath.Join(orphanCopyDir, "ownward.sqlite")
		if err := os.WriteFile(orphanSentinelPath, []byte("SENSITIVE_ORPHAN_RECOVERY_COPY_TEXT"), 0o600); err != nil {
			_ = stWal.Close()
			t.Fatal(err)
		}
		hasPending, pErr := stWal.hasPendingMigrationCopies()
		_ = stWal.Close()
		if pErr != nil || !hasPending {
			t.Fatalf("expected hasPendingMigrationCopies()==true while migrate-scratch.json exists, got pending=%v err=%v", hasPending, pErr)
		}

		// Subsequent MigrateDeployment (even on AlreadyV2!) MUST sweep the orphan copy AND unlink migrate-scratch.json!
		alreadyRes, err := MigrateDeployment(ctx, walRoot, MigrateOptions{})
		if err != nil || !alreadyRes.AlreadyV2 {
			t.Fatalf("expected AlreadyV2 sweep success, got res=%+v err=%v", alreadyRes, err)
		}
		if _, statErr := os.Lstat(orphanSentinelPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("R4 Blocker 2B regression: orphan recovery copy survived MigrateDeployment: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(walRoot, migrationScratchLedgerFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("migrate-scratch.json survived sweep: %v", statErr)
		}
	})

	t.Run("Major3_HalfIssuedReclaimTicketAdoptedOnlyAfterFullParityCheckAndResumesCleanly", func(t *testing.T) {
		halfRoot := filepath.Join(t.TempDir(), "v1-half-ticket")
		srcDB := buildAuthenticV1DeploymentFixture(t, halfRoot, v1FixtureConfig{systemID: "ow_r4_half"})
		srcDir := filepath.Dir(srcDB)
		stopM3c := errors.New("stop-m3c-half-ticket")
		migRes, err := MigrateDeployment(ctx, halfRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-c" {
					return stopM3c
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3c) {
			t.Fatalf("expected stop-m3c-half-ticket, got %v", err)
		}

		// Simulate failure between writing sourceDir/.ownward-reclaim-ticket and replacing migrate.json:
		halfTicketID, err := newID()
		if err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(filepath.Join(srcDir, sourceReclaimTicketFile), sourceReclaimTicket{
			SourceID: migRes.SourceID,
			TargetID: migRes.TargetID,
			Ticket:   halfTicketID,
		}); err != nil {
			t.Fatal(err)
		}

		// First: if half-ticket has MISMATCHED TargetID, resume MUST fail closed!
		if err := writeDurableJSON(filepath.Join(srcDir, sourceReclaimTicketFile), sourceReclaimTicket{
			SourceID: migRes.SourceID,
			TargetID: "0000111122223333444455556666777788889999aaaabbbb",
			Ticket:   halfTicketID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, halfRoot, MigrateOptions{}); err == nil {
			t.Fatal("expected mismatched half-issued ticket to be rejected")
		}

		// Restore matching half-issued ticket (journal.SourceReclaimTicket is still ""):
		if err := writeDurableJSON(filepath.Join(srcDir, sourceReclaimTicketFile), sourceReclaimTicket{
			SourceID: migRes.SourceID,
			TargetID: migRes.TargetID,
			Ticket:   halfTicketID,
		}); err != nil {
			t.Fatal(err)
		}

		// OpenDeployment (`read` path) MUST re-verify source/target parity, complete ticket & cleanup, and open cleanly!
		stHalf, err := OpenDeployment(ctx, halfRoot, deploymentOptions())
		if err != nil {
			t.Fatalf("R4 Major 3 regression: OpenDeployment failed on half-issued reclaim ticket: %v", err)
		}
		rc, err := stHalf.OpenContent(ctx, "proven-clean", 1)
		if err != nil {
			_ = stHalf.Close()
			t.Fatal(err)
		}
		_ = rc.Close()
		_ = stHalf.Close()
		if _, statErr := os.Lstat(srcDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected sourceDir cleaned after half-ticket resume, got %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(halfRoot, "migrate.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected migrate.json removed after half-ticket resume, got %v", statErr)
		}
	})

	t.Run("Major4_EmptySnapshotsDirAndControlledCopiesAcceptedWhileUnregisteredSnapshotRejected", func(t *testing.T) {
		// 4A) Empty snapshots/ dir (left by normal v1 `ownward backup`) + known numeric scratch file -> migrates cleanly!
		snapRoot := filepath.Join(t.TempDir(), "v1-empty-snapshots")
		srcDB := buildAuthenticV1DeploymentFixture(t, snapRoot, v1FixtureConfig{systemID: "ow_r4_snaps"})
		srcDir := filepath.Dir(srcDB)
		snapDir := filepath.Join(srcDir, "snapshots")
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "rpc-body-12345"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Unregistered snapshot file inside snapshots/ MUST fail closed!
		unregID, _ := newID()
		unregSnapPath := filepath.Join(snapDir, unregID+".sqlite")
		if err := os.WriteFile(unregSnapPath, []byte("unregistered-snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, snapRoot, MigrateOptions{}); err == nil {
			t.Fatal("R4 Major 4 safety regression: accepted unregistered file in snapshots/")
		}
		if _, statErr := os.Stat(unregSnapPath); statErr != nil {
			t.Fatalf("unregistered snapshot deleted: %v", statErr)
		}
		_ = os.Remove(unregSnapPath)

		// Empty snapshots/ directory MUST migrate cleanly!
		if _, err := MigrateDeployment(ctx, snapRoot, MigrateOptions{}); err != nil {
			t.Fatalf("R4 Major 4 regression: v1 store with empty snapshots/ directory failed to migrate: %v", err)
		}
		if _, statErr := os.Lstat(srcDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected sourceDir (with empty snapshots/) removed at M4, got %v", statErr)
		}

		// 4B) Non-empty snapshots/<id>.sqlite recorded in controlled_copies MUST also migrate cleanly!
		regRoot := filepath.Join(t.TempDir(), "v1-registered-snapshot")
		regSrcDB := buildAuthenticV1DeploymentFixture(t, regRoot, v1FixtureConfig{systemID: "ow_r4_reg_snap"})
		regSnapDir := filepath.Join(filepath.Dir(regSrcDB), "snapshots")
		if err := os.MkdirAll(regSnapDir, 0o700); err != nil {
			t.Fatal(err)
		}
		regCopyID, _ := newID()
		if err := os.WriteFile(filepath.Join(regSnapDir, regCopyID+".sqlite"), []byte("tracked-building-copy"), 0o600); err != nil {
			t.Fatal(err)
		}
		{
			rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(regSrcDB))
			if oErr != nil {
				t.Fatal(oErr)
			}
			if _, eErr := rawDB.Exec("INSERT INTO controlled_copies VALUES(?,1,'building'); PRAGMA wal_checkpoint(TRUNCATE);", regCopyID); eErr != nil {
				_ = rawDB.Close()
				t.Fatal(eErr)
			}
			_ = rawDB.Close()
		}
		if _, err := MigrateDeployment(ctx, regRoot, MigrateOptions{}); err != nil {
			t.Fatalf("v1 store with controlled_copies-tracked snapshot failed to migrate: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Dir(regSrcDB)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected regRoot sourceDir removed at M4, got %v", statErr)
		}
	})
}

func TestUnit1R5ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("Blocker1_ScratchLedgerStrictOwnershipAcrossFourTableCasesAndCrashSweep", func(t *testing.T) {
		// Case 1: Initialized v2 store, NO migrate-scratch.json, unrecorded file in scratch/mig-verify/ -> OpenDeployment preserves unrecorded file!
		v2Root := filepath.Join(t.TempDir(), "v2-no-ledger")
		stInit, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		_ = stInit.Close()

		unreg1 := filepath.Join(v2Root, "scratch", "mig-verify", "unregistered-note.txt")
		if err := os.MkdirAll(filepath.Dir(unreg1), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unreg1, []byte("keep-case-1"), 0o600); err != nil {
			t.Fatal(err)
		}
		stOpen1, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatalf("Case 1 OpenDeployment failed: %v", err)
		}
		_ = stOpen1.Close()
		if got, rErr := os.ReadFile(unreg1); rErr != nil || string(got) != "keep-case-1" {
			t.Fatalf("R5 Blocker 1 Case 1 regression: unrecorded file deleted on OpenDeployment without ledger: err=%v got=%q", rErr, string(got))
		}

		// Case 2: Never-initialized directory, NO migrate-scratch.json, unrecorded file in scratch/mig-verify/ -> MigrateDeployment fails AND preserves unrecorded file!
		uninitRoot := filepath.Join(t.TempDir(), "uninit-no-ledger")
		unreg2 := filepath.Join(uninitRoot, "scratch", "mig-verify", "uninit-note.txt")
		if err := os.MkdirAll(filepath.Dir(unreg2), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unreg2, []byte("keep-case-2"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, uninitRoot, MigrateOptions{}); err == nil {
			t.Fatal("expected MigrateDeployment on uninitialized dir to fail")
		}
		if got, rErr := os.ReadFile(unreg2); rErr != nil || string(got) != "keep-case-2" {
			t.Fatalf("R5 Blocker 1 Case 2 regression: unrecorded file deleted on uninitialized dir MigrateDeployment: err=%v got=%q", rErr, string(got))
		}

		// Case 3: Valid migrate-scratch.json registering 1 copy + sibling unrecorded material -> OpenDeployment cleans registered copy + ledger AND preserves sibling!
		regDir, err := acquireRegisteredMigrationScratchLocked(v2Root)
		if err != nil {
			t.Fatal(err)
		}
		regSQLite := filepath.Join(regDir, "ownward.sqlite")
		if err := os.WriteFile(regSQLite, []byte("registered-recovery-copy"), 0o600); err != nil {
			t.Fatal(err)
		}
		stOpen3, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatalf("Case 3 OpenDeployment failed: %v", err)
		}
		_ = stOpen3.Close()
		if _, statErr := os.Lstat(regDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Case 3: registered scratch copy %s was not cleaned: %v", regDir, statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(v2Root, migrationScratchLedgerFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Case 3: migrate-scratch.json was not removed after cleaning registered copy: %v", statErr)
		}
		if got, rErr := os.ReadFile(unreg1); rErr != nil || string(got) != "keep-case-1" {
			t.Fatalf("R5 Blocker 1 Case 3 regression: sibling unrecorded material deleted: err=%v got=%q", rErr, string(got))
		}

		// Case 4: Truncated migrate-scratch.json + unrecorded material -> BOTH OpenDeployment AND acquireRegisteredMigrationScratchLocked refuse to wipe directory or ledger!
		ledgerPath := filepath.Join(v2Root, migrationScratchLedgerFile)
		if err := os.WriteFile(ledgerPath, []byte(`{"schema":"ownward.migration-scratch/v1","copies":["0123`), 0o600); err != nil {
			t.Fatal(err)
		}
		if stBad, err := OpenDeployment(ctx, v2Root, deploymentOptions()); err == nil {
			_ = stBad.Close()
			t.Fatal("Case 4: expected OpenDeployment to fail closed on truncated migrate-scratch.json")
		}
		if _, err := acquireRegisteredMigrationScratchLocked(v2Root); err == nil {
			t.Fatal("Case 4: expected acquireRegisteredMigrationScratchLocked to fail closed on truncated migrate-scratch.json")
		}
		if got, rErr := os.ReadFile(unreg1); rErr != nil || string(got) != "keep-case-1" {
			t.Fatalf("R5 Blocker 1 Case 4 regression: unknown material deleted on truncated ledger: err=%v got=%q", rErr, string(got))
		}
		if _, statErr := os.Stat(ledgerPath); statErr != nil {
			t.Fatalf("R5 Blocker 1 Case 4 regression: truncated ledger deleted: %v", statErr)
		}
	})

	t.Run("Major2_LegacyControlRecordForgetConsistentWhetherSplitTablesAbsentOrCreatedEmpty", func(t *testing.T) {
		buildLegacyMonolithicControlStore := func(t *testing.T, createEmptySplitTables bool) string {
			t.Helper()
			rootDir := filepath.Join(t.TempDir(), "v1-monolithic-ctrl")
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r5_ctrl_parity"})

			rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			ctrlJSON, err := json.Marshal(map[string]any{
				"schema":                   contract.UserControlStateSchema,
				"revision":                 2,
				"active_composition":       "v1-comp",
				"active_kernel_generation": "v1-kern",
				"information_control": map[string]any{
					"system_id":         "ow_r5_ctrl_parity",
					"deletion_revision": 1,
					"operations": []map[string]any{
						{
							"request": map[string]any{
								"id":        "legacy-stopping-op",
								"operation": "forget",
								"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
							},
							"status": "stopping",
						},
					},
				},
			})
			if err != nil {
				_ = rawDB.Close()
				t.Fatal(err)
			}
			ctrlSum := sha256.Sum256(ctrlJSON)
			ctrlHex := hex.EncodeToString(ctrlSum[:])

			steps := []func() error{
				func() error {
					_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('ctrl-auth-pl','op-ctrl','published',?,0,?)", len(ctrlJSON), ctrlHex)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('ctrl-auth-pl',0,0,?)", ctrlJSON)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT OR REPLACE INTO control_records(key,revision,payload) VALUES('authority',2,'ctrl-auth-pl')")
					return e
				},
				func() error {
					if createEmptySplitTables {
						// Split tables created, but empty (before control_records('authority') was imported)!
						_, e := rawDB.Exec(`DELETE FROM authority_header;
							CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
							DELETE FROM authority_items;`)
						return e
					}
					_, e := rawDB.Exec("DROP TABLE IF EXISTS authority_header; DROP TABLE IF EXISTS authority_items;")
					return e
				},
				func() error {
					_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
					return e
				},
			}
			for _, fn := range steps {
				if e := fn(); e != nil {
					_ = rawDB.Close()
					t.Fatal(e)
				}
			}
			_ = rawDB.Close()
			return rootDir
		}

		for _, emptyTables := range []bool{false, true} {
			rootDir := buildLegacyMonolithicControlStore(t, emptyTables)
			res, err := MigrateDeployment(ctx, rootDir, MigrateOptions{})
			if err != nil {
				t.Fatalf("R5 Major 2 (createEmptySplitTables=%v) MigrateDeployment failed: %v", emptyTables, err)
			}
			if res.LiveAssets != 3 || res.ContinuedForgets != 1 {
				t.Fatalf("R5 Major 2 (createEmptySplitTables=%v) unexpected result: %+v", emptyTables, res)
			}
			st, err := OpenDeployment(ctx, rootDir, deploymentOptions())
			if err != nil {
				t.Fatal(err)
			}
			fRec, err := st.ForgetStatus(ctx, "legacy-stopping-op")
			_ = st.Close()
			if err != nil || len(fRec.Targets) != 1 || fRec.Targets[0].ID != "proven-clean" || (fRec.Status != "cleaning" && fRec.Status != "completed") {
				t.Fatalf("R5 Major 2 (createEmptySplitTables=%v) ForgetStatus mismatch: err=%v rec=%+v", emptyTables, err, fRec)
			}
		}
	})
}

func TestUnit1R6ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("Blocker1_ParentRegularFilesPreservedAndInvalidPointerNeverSweepsAcrossAllEntrypoints", func(t *testing.T) {
		// 1A) Dirty-WAL v1 store (needs exclusive recovery) with regular file at `scratch/mig-verify` and NO ledger:
		// MigrateDeployment MUST fail before writing ledger, keep v1 store, and keep `scratch/mig-verify` regular file!
		stageRoot := filepath.Join(t.TempDir(), "v1-dirty-stage")
		stageDB := buildAuthenticV1DeploymentFixture(t, stageRoot, v1FixtureConfig{systemID: "ow_r6_dirty"})
		dirtyRoot := filepath.Join(t.TempDir(), "v1-dirty-live")
		dirtyDB := strings.Replace(stageDB, stageRoot, dirtyRoot, 1)
		if err := os.MkdirAll(filepath.Dir(dirtyDB), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dirtyRoot, "assets"), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = copyRegularFile(ctx, filepath.Join(stageRoot, "storage.json"), filepath.Join(dirtyRoot, "storage.json"))
		_ = copyRegularFile(ctx, filepath.Join(stageRoot, "assets", "manifest.json"), filepath.Join(dirtyRoot, "assets", "manifest.json"))
		{
			liveConn, err := sql.Open("sqlite", filepath.ToSlash(stageDB))
			if err != nil {
				t.Fatal(err)
			}
			liveConn.SetMaxOpenConns(1)
			// Create a real spilled hot rollback journal (.sqlite-journal with non-zero page count) so InspectStoreCopy MUST return ErrNeedsExclusiveRecovery!
			if _, eErr := liveConn.Exec("PRAGMA journal_mode=DELETE; PRAGMA cache_size=1; PRAGMA cache_spill=ON;"); eErr != nil {
				_ = liveConn.Close()
				t.Fatal(eErr)
			}
			tx, tErr := liveConn.Begin()
			if tErr != nil {
				_ = liveConn.Close()
				t.Fatal(tErr)
			}
			spillBlob := bytes.Repeat([]byte("H"), 60*1024)
			for i := 0; i < 8; i++ {
				if _, eErr := tx.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('proven-pl',9,?,?)", i, spillBlob); eErr != nil {
					_ = tx.Rollback()
					_ = liveConn.Close()
					t.Fatal(eErr)
				}
			}
			if _, stErr := os.Stat(stageDB + "-journal"); stErr != nil {
				_ = tx.Rollback()
				_ = liveConn.Close()
				t.Fatalf("expected hot rollback journal %s-journal: %v", stageDB, stErr)
			}
			_ = copyRegularFile(ctx, stageDB, dirtyDB)
			_ = copyRegularFile(ctx, stageDB+"-journal", dirtyDB+"-journal")
			_ = tx.Rollback()
			_ = liveConn.Close()
		}
		if _, iErr := InspectDeployment(ctx, dirtyRoot); !errors.Is(iErr, ErrNeedsExclusiveRecovery) {
			t.Fatalf("expected ErrNeedsExclusiveRecovery on hot rollback journal fixture, got %v", iErr)
		}
		if err := os.MkdirAll(filepath.Join(dirtyRoot, "scratch"), 0o700); err != nil {
			t.Fatal(err)
		}
		migVerifyRegularFile := filepath.Join(dirtyRoot, "scratch", "mig-verify")
		if err := os.WriteFile(migVerifyRegularFile, []byte("unregistered-regular-mig-verify"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MigrateDeployment(ctx, dirtyRoot, MigrateOptions{}); err == nil {
			t.Fatal("expected MigrateDeployment to fail when scratch/mig-verify is a regular file")
		}
		if got, rErr := os.ReadFile(migVerifyRegularFile); rErr != nil || string(got) != "unregistered-regular-mig-verify" {
			t.Fatalf("R6 Blocker 1A regression: regular file at scratch/mig-verify deleted: err=%v got=%q", rErr, string(got))
		}
		if _, statErr := os.Lstat(filepath.Join(dirtyRoot, migrationScratchLedgerFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unexpected migrate-scratch.json created when parent path was regular file: %v", statErr)
		}

		// 1B) Initialized v2 store, valid ledger listing already-absent copy ID, with `scratch/mig-verify` as regular file AND with `scratch` itself as regular file:
		v2Root := filepath.Join(t.TempDir(), "v2-regular-parent")
		stInit, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		_ = stInit.Close()

		absentID := "111122223333444455556666777788889999aaaabbbbcccc"
		ledgerJSON := []byte(`{"schema":"ownward.migration-scratch/v1","copies":["` + absentID + `"]}`)

		// Case 1B-i: `scratch/mig-verify` is a regular file
		_ = os.MkdirAll(filepath.Join(v2Root, "scratch"), 0o700)
		mvFile := filepath.Join(v2Root, "scratch", "mig-verify")
		_ = os.WriteFile(mvFile, []byte("regular-mig-verify-file"), 0o600)
		_ = os.WriteFile(filepath.Join(v2Root, migrationScratchLedgerFile), ledgerJSON, 0o600)
		st1, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatalf("OpenDeployment failed when scratch/mig-verify was regular file with absent copy ID: %v", err)
		}
		_ = st1.Close()
		if got, rErr := os.ReadFile(mvFile); rErr != nil || string(got) != "regular-mig-verify-file" {
			t.Fatalf("R6 Blocker 1B-i regression: regular file scratch/mig-verify deleted: err=%v got=%q", rErr, string(got))
		}
		_ = os.Remove(mvFile)
		_ = os.Remove(filepath.Join(v2Root, "scratch"))

		// Case 1B-ii: `scratch` itself is a regular file
		sFile := filepath.Join(v2Root, "scratch")
		_ = os.WriteFile(sFile, []byte("regular-scratch-file"), 0o600)
		_ = os.WriteFile(filepath.Join(v2Root, migrationScratchLedgerFile), ledgerJSON, 0o600)
		st2, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatalf("OpenDeployment failed when scratch was regular file with absent copy ID: %v", err)
		}
		_ = st2.Close()
		if got, rErr := os.ReadFile(sFile); rErr != nil || string(got) != "regular-scratch-file" {
			t.Fatalf("R6 Blocker 1B-ii regression: regular file scratch deleted: err=%v got=%q", rErr, string(got))
		}
		_ = os.Remove(sFile)

		// 1C) Invalid `storage.json` (`{}`) with valid ledger + registered copy:
		// OpenDeployment, MigrateDeployment, AND AbortMigration MUST ALL fail closed and preserve BOTH copy and ledger!
		regDir, err := acquireRegisteredMigrationScratchLocked(v2Root)
		if err != nil {
			t.Fatal(err)
		}
		regCopyFile := filepath.Join(regDir, "ownward.sqlite")
		_ = os.WriteFile(regCopyFile, []byte("registered-copy-under-invalid-pointer"), 0o600)
		savedPtr, err := os.ReadFile(filepath.Join(v2Root, "storage.json"))
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(v2Root, "storage.json"), []byte(`{}`), 0o600)

		if stBad, err := OpenDeployment(ctx, v2Root, deploymentOptions()); err == nil {
			_ = stBad.Close()
			t.Fatal("expected OpenDeployment to fail on empty storage.json {}")
		}
		if _, err := MigrateDeployment(ctx, v2Root, MigrateOptions{}); err == nil {
			t.Fatal("expected MigrateDeployment to fail on empty storage.json {}")
		}
		if err := AbortMigration(ctx, v2Root); err == nil {
			t.Fatal("expected AbortMigration to fail on empty storage.json {}")
		}
		if _, statErr := os.Stat(regCopyFile); statErr != nil {
			t.Fatalf("R6 Blocker 1C regression: registered copy deleted under invalid storage.json {}: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(v2Root, migrationScratchLedgerFile)); statErr != nil {
			t.Fatalf("R6 Blocker 1C regression: migrate-scratch.json deleted under invalid storage.json {}: %v", statErr)
		}

		// Restore valid storage.json -> positive sweep cleans both registered copy and ledger!
		_ = os.WriteFile(filepath.Join(v2Root, "storage.json"), savedPtr, 0o600)
		stGood, err := OpenDeployment(ctx, v2Root, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		_ = stGood.Close()
		if _, statErr := os.Lstat(regDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected registered copy cleaned after restoring valid storage.json: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(v2Root, migrationScratchLedgerFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected ledger cleaned after restoring valid storage.json: %v", statErr)
		}
	})

	t.Run("Major2_LosslessLegacyAuthorizationAuditAcrossAllThreeV1CommittedRepresentations", func(t *testing.T) {
		richAuditOp := map[string]any{
			"requester":         "principal_agent_alpha",
			"approver":          "owner_human_primary",
			"approver_revision": 7,
			"affected": []map[string]any{
				{"id": "proven-clean", "revision": 1, "kind": "general"},
			},
			"request": map[string]any{
				"id":        "rich-audit-forget-op",
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
			},
			"status": "stopping",
		}
		wantAuditCanonSHA, err := canonicalAuditJSONSHA256(func() []byte {
			b, _ := json.Marshal(richAuditOp)
			return b
		}())
		if err != nil {
			t.Fatal(err)
		}

		// Mode 0: monolithic control_records, no split tables
		// Mode 1: monolithic control_records, split tables created empty
		// Mode 2: committed split authority_header(singleton=1) + authority_items
		buildAuditFixture := func(t *testing.T, mode int) string {
			t.Helper()
			rootDir := filepath.Join(t.TempDir(), fmt.Sprintf("v1-audit-mode-%d", mode))
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r6_audit"})
			rawDB, oErr := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if oErr != nil {
				t.Fatal(oErr)
			}
			opBytes, _ := json.Marshal(richAuditOp)
			ctrlJSON, _ := json.Marshal(map[string]any{
				"schema":                   contract.UserControlStateSchema,
				"revision":                 3,
				"active_composition":       "v1-comp",
				"active_kernel_generation": "v1-kern",
				"information_control": map[string]any{
					"system_id":         "ow_r6_audit",
					"deletion_revision": 1,
					"operations":        []any{richAuditOp},
				},
			})
			ctrlSum := sha256.Sum256(ctrlJSON)
			ctrlHex := hex.EncodeToString(ctrlSum[:])

			var steps []func() error
			switch mode {
			case 0, 1:
				steps = []func() error{
					func() error {
						_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('ctrl-r6-pl','op-r6-ctrl','published',?,0,?)", len(ctrlJSON), ctrlHex)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('ctrl-r6-pl',0,0,?)", ctrlJSON)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT OR REPLACE INTO control_records(key,revision,payload) VALUES('authority',3,'ctrl-r6-pl')")
						return e
					},
					func() error {
						if mode == 0 {
							_, e := rawDB.Exec("DROP TABLE IF EXISTS authority_header; DROP TABLE IF EXISTS authority_items;")
							return e
						}
						_, e := rawDB.Exec(`DELETE FROM authority_header;
							CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
							DELETE FROM authority_items;`)
						return e
					},
				}
			case 2:
				steps = []func() error{
					func() error {
						_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('operations','rich-audit-forget-op',1,'stopping',?)", opBytes)
						return e
					},
				}
			}
			steps = append(steps, func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			})
			for _, fn := range steps {
				if e := fn(); e != nil {
					_ = rawDB.Close()
					t.Fatal(e)
				}
			}
			_ = rawDB.Close()
			return rootDir
		}

		for mode := 0; mode <= 2; mode++ {
			rootDir := buildAuditFixture(t, mode)
			res, err := MigrateDeployment(ctx, rootDir, MigrateOptions{})
			if err != nil {
				t.Fatalf("mode %d MigrateDeployment failed: %v", mode, err)
			}
			tgtDB := filepath.Join(rootDir, "stores", res.TargetID, "ownward.sqlite")
			rawTgt, err := sql.Open("sqlite", filepath.ToSlash(tgtDB))
			if err != nil {
				t.Fatal(err)
			}
			var reqJSON []byte
			if err := rawTgt.QueryRow("SELECT request_json FROM forget_operations WHERE id='rich-audit-forget-op'").Scan(&reqJSON); err != nil {
				_ = rawTgt.Close()
				t.Fatalf("mode %d query forget_operations failed: %v", mode, err)
			}
			_ = rawTgt.Close()

			var env struct {
				LegacyAudit json.RawMessage `json:"legacy_audit"`
			}
			if err := json.Unmarshal(reqJSON, &env); err != nil || len(env.LegacyAudit) == 0 {
				t.Fatalf("mode %d missing legacy_audit: err=%v raw=%s", mode, err, reqJSON)
			}
			gotSHA, err := canonicalAuditJSONSHA256(env.LegacyAudit)
			if err != nil || gotSHA != wantAuditCanonSHA {
				t.Fatalf("R6 Major 2 regression in mode %d: legacy_audit fields altered or dropped!\ngot:  %s\nwant: %v", mode, env.LegacyAudit, richAuditOp)
			}
			var auditMap map[string]any
			_ = json.Unmarshal(env.LegacyAudit, &auditMap)
			for _, key := range []string{"requester", "approver", "approver_revision", "affected"} {
				if _, ok := auditMap[key]; !ok {
					t.Fatalf("mode %d missing required audit field %q in %s", mode, key, env.LegacyAudit)
				}
			}
		}

		// Negative control: dropping `approver` from candidate's `legacy_audit` at M3-b MUST block source deletion!
		tamperRoot := buildAuditFixture(t, 0)
		stopM3b := errors.New("stop-r6-m3b")
		tamperRes, err := MigrateDeployment(ctx, tamperRoot, MigrateOptions{
			AfterStep: func(step string) error {
				if step == "M3-b" {
					return stopM3b
				}
				return nil
			},
		})
		if !errors.Is(err, stopM3b) {
			t.Fatalf("expected stop-r6-m3b, got %v", err)
		}
		tamperTgtDB := filepath.Join(tamperRoot, "stores", tamperRes.TargetID, "ownward.sqlite")
		{
			rawTgt, _ := sql.Open("sqlite", filepath.ToSlash(tamperTgtDB))
			_, _ = rawTgt.Exec(`UPDATE forget_operations SET request_json='{"targets":[{"id":"proven-clean","revision":1}],"legacy_audit":{"status":"stopping"}}' WHERE id='rich-audit-forget-op'`)
			_, _ = rawTgt.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			_ = rawTgt.Close()
		}
		if _, err := MigrateDeployment(ctx, tamperRoot, MigrateOptions{}); err == nil {
			t.Fatal("expected MigrateDeployment to block source deletion when target legacy_audit dropped authorization fields")
		}
		if _, statErr := os.Stat(filepath.Join(tamperRoot, "stores", tamperRes.SourceID, "ownward.sqlite")); statErr != nil {
			t.Fatalf("source DB deleted despite tampered legacy_audit: %v", statErr)
		}
	})
}

func TestUnit1R7ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	buildSplitTableAuditFixture := func(t *testing.T, status string, withUnderlyingForgetRow bool, truncateClosingBrace bool) (string, string, string) {
		t.Helper()
		rootDir := filepath.Join(t.TempDir(), fmt.Sprintf("v1-r7-%s-trunc-%t", status, truncateClosingBrace))
		dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r7_audit_trunc"})
		storeID := filepath.Base(filepath.Dir(dbPath))

		opID := "r7-op-" + status
		fullAudit, err := json.Marshal(map[string]any{
			"requester":         "agent_r7",
			"approver":          "owner_r7",
			"approver_revision": 4,
			"request": map[string]any{
				"id":        opID,
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
			},
			"status": status,
		})
		if err != nil {
			t.Fatal(err)
		}
		storedAudit := fullAudit
		if truncateClosingBrace {
			storedAudit = fullAudit[:len(fullAudit)-1] // Drop final `}`!
		}

		rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		steps := []func() error{
			func() error {
				_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('operations',?,1,?,?)", opID, status, storedAudit)
				return e
			},
		}
		if withUnderlyingForgetRow {
			steps = append(steps,
				func() error {
					_, e := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,'owner-r7','','cleaning',1,1)", opID)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,'proven-clean',1)", opID)
					return e
				},
			)
		}
		steps = append(steps, func() error {
			_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			return e
		})
		for _, fn := range steps {
			if e := fn(); e != nil {
				_ = rawDB.Close()
				t.Fatal(e)
			}
		}
		_ = rawDB.Close()
		return rootDir, storeID, opID
	}

	// 1. Cleaning with underlying forget_operations & forget_targets:
	// 1a) Truncated closing `}` MUST fail before switching, keep storage.json == sourceID, and keep source DB intact!
	truncCleanRoot, truncCleanSrcID, _ := buildSplitTableAuditFixture(t, "cleaning", true, true)
	if _, err := MigrateDeployment(ctx, truncCleanRoot, MigrateOptions{}); err == nil {
		t.Fatal("R7 Major regression (cleaning truncated): MigrateDeployment succeeded and dropped truncated legacy_audit")
	}
	var ptrAfter storagePointer
	if err := readSmallJSON(filepath.Join(truncCleanRoot, "storage.json"), &ptrAfter); err != nil || ptrAfter.ID != truncCleanSrcID {
		t.Fatalf("cleaning truncated: active pointer changed (%+v, err=%v)", ptrAfter, err)
	}
	if _, statErr := os.Stat(filepath.Join(truncCleanRoot, "stores", truncCleanSrcID, "ownward.sqlite")); statErr != nil {
		t.Fatalf("cleaning truncated: source DB missing: %v", statErr)
	}

	// 1b) Complete JSON control for cleaning -> migrates cleanly, receipt is cleaning/completed with 1 target AND legacy_audit preserved!
	okCleanRoot, _, okCleanOpID := buildSplitTableAuditFixture(t, "cleaning", true, false)
	okCleanRes, err := MigrateDeployment(ctx, okCleanRoot, MigrateOptions{})
	if err != nil {
		t.Fatalf("cleaning intact control failed: %v", err)
	}
	stClean, err := OpenDeployment(ctx, okCleanRoot, deploymentOptions())
	if err != nil {
		t.Fatal(err)
	}
	recClean, err := stClean.ForgetStatus(ctx, okCleanOpID)
	_ = stClean.Close()
	if err != nil || len(recClean.Targets) != 1 || recClean.Targets[0].ID != "proven-clean" {
		t.Fatalf("cleaning intact ForgetStatus mismatch: err=%v rec=%+v", err, recClean)
	}
	{
		rawTgt, _ := sql.Open("sqlite", filepath.ToSlash(filepath.Join(okCleanRoot, "stores", okCleanRes.TargetID, "ownward.sqlite")))
		var reqJSON []byte
		if qErr := rawTgt.QueryRow("SELECT request_json FROM forget_operations WHERE id=?", okCleanOpID).Scan(&reqJSON); qErr != nil {
			_ = rawTgt.Close()
			t.Fatal(qErr)
		}
		_ = rawTgt.Close()
		if !bytes.Contains(reqJSON, []byte("legacy_audit")) || !bytes.Contains(reqJSON, []byte("owner_r7")) {
			t.Fatalf("cleaning intact control missing legacy_audit: %s", reqJSON)
		}
	}

	// 2. Terminal `declined` saved only in committed authority_items:
	// 2a) Truncated closing `}` MUST fail before switching, keep storage.json == sourceID, and keep source DB intact!
	truncDecRoot, truncDecSrcID, _ := buildSplitTableAuditFixture(t, "declined", false, true)
	if _, err := MigrateDeployment(ctx, truncDecRoot, MigrateOptions{}); err == nil {
		t.Fatal("R7 Major regression (declined truncated): MigrateDeployment succeeded and dropped declined operation")
	}
	if err := readSmallJSON(filepath.Join(truncDecRoot, "storage.json"), &ptrAfter); err != nil || ptrAfter.ID != truncDecSrcID {
		t.Fatalf("declined truncated: active pointer changed (%+v, err=%v)", ptrAfter, err)
	}
	if _, statErr := os.Stat(filepath.Join(truncDecRoot, "stores", truncDecSrcID, "ownward.sqlite")); statErr != nil {
		t.Fatalf("declined truncated: source DB missing: %v", statErr)
	}

	// 2b) Complete JSON control for `declined` -> migrates cleanly and ForgetStatus returns `declined` with target!
	okDecRoot, _, okDecOpID := buildSplitTableAuditFixture(t, "declined", false, false)
	if _, err := MigrateDeployment(ctx, okDecRoot, MigrateOptions{}); err != nil {
		t.Fatalf("declined intact control failed: %v", err)
	}
	stDec, err := OpenDeployment(ctx, okDecRoot, deploymentOptions())
	if err != nil {
		t.Fatal(err)
	}
	recDec, err := stDec.ForgetStatus(ctx, okDecOpID)
	_ = stDec.Close()
	if err != nil || recDec.Status != "declined" || len(recDec.Targets) != 1 || recDec.Targets[0].ID != "proven-clean" {
		t.Fatalf("declined intact ForgetStatus mismatch: err=%v rec=%+v", err, recDec)
	}
}

func TestUnit1R8ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	fileSHA256 := func(t *testing.T, p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	drainMaintain := func(t *testing.T, st *Store) {
		t.Helper()
		for i := 0; i < 64; i++ {
			more, err := st.Maintain(ctx)
			if err != nil {
				_ = st.Close()
				t.Fatalf("Maintain failed on step %d: %v", i, err)
			}
			if !more {
				return
			}
		}
	}

	// 1. Blocker 1 Subcase A (Split authority_items AND Monolithic control_records):
	// `approved` on rev 1 (before stop-use barrier), then user updates asset to rev 2!
	// Migration MUST preserve rev 2 intact (even after full maintenance!), record op as
	// `declined` with the v1 supersede message, and retain `legacy_audit` verbatim!
	for _, monolithic := range []bool{false, true} {
		label := "split"
		if monolithic {
			label = "monolithic"
		}
		t.Run("Blocker1_ApprovedOnRev1PreservesUpdatedRev2_"+label, func(t *testing.T) {
			rootDir := filepath.Join(t.TempDir(), "v1-r8-approved-rev2-"+label)
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r8_" + label})

			opID := "r8-approved-rev1-" + label
			approvedAudit, err := json.Marshal(map[string]any{
				"requester":         "agent-v1",
				"approver":          "owner-v1",
				"approver_revision": 1,
				"request": map[string]any{
					"id":        opID,
					"operation": "forget",
					"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
				},
				"status": "approved",
			})
			if err != nil {
				t.Fatal(err)
			}
			ownerPrincipalJSON, _ := json.Marshal(map[string]any{
				"id":                "owner-v1",
				"name":              "owner",
				"revision":          1,
				"credential_digest": strings.Repeat("a", 64),
				"permissions":       []contract.Permission{contract.ReadPermission, contract.MaintainPermission, contract.ManagePermission},
			})

			rev2Body := []byte("user saved newer revision 2 content that MUST NOT be erased by rev 1 approval")
			rev2Sum := sha256.Sum256(rev2Body)
			rev2Hex := hex.EncodeToString(rev2Sum[:])

			rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			steps := []func() error{
				func() error {
					_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('pl-proven-rev2','op-upd-rev2','staging',0,0,?) ", rev2Hex)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('pl-proven-rev2',0,0,?)", rev2Body)
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('pl-proven-rev2',1,0,?)", []byte("{}"))
					return e
				},
				func() error {
					_, e := rawDB.Exec("UPDATE payloads SET state='published' WHERE id='pl-proven-rev2'")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT OR IGNORE INTO reclaim_jobs(payload,reason) SELECT payload,'replaced' FROM assets WHERE id='proven-clean'")
					return e
				},
				func() error {
					_, e := rawDB.Exec("UPDATE assets SET revision=2, updated='2026-11-30T01:00:00Z', payload='pl-proven-rev2' WHERE id='proven-clean'")
					return e
				},
				func() error {
					_, e := rawDB.Exec("UPDATE source_epochs SET revision=2 WHERE id='proven-clean'")
					return e
				},
			}
			if !monolithic {
				steps = append(steps,
					func() error {
						_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('principals','owner-v1',1,'',?)", ownerPrincipalJSON)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('operations',?,1,'approved',?)", opID, approvedAudit)
						return e
					},
				)
			} else {
				var rawOp json.RawMessage = approvedAudit
				var rawPr json.RawMessage = ownerPrincipalJSON
				ctrlDoc, _ := json.Marshal(map[string]any{
					"schema":                   contract.UserControlStateSchema,
					"revision":                 2,
					"active_composition":       "v1-r8",
					"active_kernel_generation": "v1-r8",
					"information_control": map[string]any{
						"system_id":         "ow_r8_" + label,
						"owner_id":          "owner-v1",
						"deletion_revision": 0,
						"principals":        []json.RawMessage{rawPr},
						"operations":        []json.RawMessage{rawOp},
					},
				})
				ctrlSum := sha256.Sum256(ctrlDoc)
				ctrlHex := hex.EncodeToString(ctrlSum[:])
				steps = append(steps,
					func() error {
						_, e := rawDB.Exec("DROP TABLE IF EXISTS authority_header; DROP TABLE IF EXISTS authority_items;")
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO payloads(id,operation,state,content_bytes,details_bytes,digest) VALUES('pl-ctrl-r8','op-ctrl-r8','published',?,0,?)", len(ctrlDoc), ctrlHex)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO content_chunks(payload,part,ordinal,bytes) VALUES('pl-ctrl-r8',0,0,?)", ctrlDoc)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO control_records(key,revision,payload) VALUES('authority',2,'pl-ctrl-r8')")
						return e
					},
				)
			}
			steps = append(steps, func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			})
			for _, fn := range steps {
				if e := fn(); e != nil {
					_ = rawDB.Close()
					t.Fatal(e)
				}
			}
			_ = rawDB.Close()

			res, err := MigrateDeployment(ctx, rootDir, MigrateOptions{})
			if err != nil {
				t.Fatalf("MigrateDeployment failed: %v", err)
			}
			if res.ContinuedForgets != 0 || res.LiveAssets != 4 {
				t.Fatalf("unexpected migration result (rev 2 must remain live with 0 continued forgets): %+v", res)
			}

			st, err := OpenDeployment(ctx, rootDir, deploymentOptions())
			if err != nil {
				t.Fatal(err)
			}
			// Run maintenance to prove background cleanup NEVER erases revision 2!
			drainMaintain(t, st)
			meta, err := st.ReadAssetMeta(ctx, "proven-clean", 0)
			if err != nil {
				_ = st.Close()
				t.Fatalf("R8 Blocker 1 regression: revision 2 erased or unreadable after migration & maintenance: %v", err)
			}
			bodyR, err := st.OpenContent(ctx, "proven-clean", meta.Revision)
			if err != nil {
				_ = st.Close()
				t.Fatalf("OpenContent failed: %v", err)
			}
			gotBody, _ := io.ReadAll(bodyR)
			_ = bodyR.Close()
			if meta.Revision != 2 || !bytes.Equal(gotBody, rev2Body) {
				_ = st.Close()
				t.Fatalf("expected revision 2 intact (%q), got rev=%d body=%q", rev2Body, meta.Revision, gotBody)
			}
			rec, err := st.ForgetStatus(ctx, opID)
			_ = st.Close()
			if err != nil {
				t.Fatalf("ForgetStatus failed: %v", err)
			}
			if rec.Status != "declined" || rec.Error != legacySupersedeForgetMessage || len(rec.Targets) != 1 || rec.Targets[0].Revision != 1 {
				t.Fatalf("unexpected superseded receipt: %+v", rec)
			}

			// Verify raw `legacy_audit` is preserved in target SQLite!
			rawTgt, _ := sql.Open("sqlite", filepath.ToSlash(filepath.Join(rootDir, "stores", res.TargetID, "ownward.sqlite")))
			var reqJSON []byte
			if qErr := rawTgt.QueryRow("SELECT request_json FROM forget_operations WHERE id=?", opID).Scan(&reqJSON); qErr != nil {
				_ = rawTgt.Close()
				t.Fatal(qErr)
			}
			_ = rawTgt.Close()
			if !bytes.Contains(reqJSON, []byte("legacy_audit")) || !bytes.Contains(reqJSON, []byte("agent-v1")) {
				t.Fatalf("missing legacy_audit on superseded approved operation: %s", reqJSON)
			}
		})
	}

	// 2. Blocker 1 Subcase B: Valid `approved` on rev 1 when asset is STILL at rev 1 AND principal approval is valid ->
	// transitions to `cleaning`, bumps `deletion_epoch`, hides asset immediately, and finishes as `completed` after Maintain!
	t.Run("Blocker1_ValidApprovedOnUnchangedRev1EntersCleaningAndCompletes", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "v1-r8-approved-valid-rev1")
		dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r8_valid_rev1"})
		opID := "r8-approved-valid-rev1"
		approvedAudit, _ := json.Marshal(map[string]any{
			"requester":         "owner-v1",
			"approver":          "owner-v1",
			"approver_revision": 1,
			"request": map[string]any{
				"id":        opID,
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
			},
			"status": "approved",
		})
		ownerPrincipalJSON, _ := json.Marshal(map[string]any{
			"id":                "owner-v1",
			"revision":          1,
			"credential_digest": strings.Repeat("a", 64),
			"permissions":       []contract.Permission{contract.ReadPermission, contract.MaintainPermission, contract.ManagePermission},
		})
		rawDB, _ := sql.Open("sqlite", filepath.ToSlash(dbPath))
		for _, fn := range []func() error{
			func() error {
				_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('principals','owner-v1',1,'',?)", ownerPrincipalJSON)
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('operations',?,1,'approved',?)", opID, approvedAudit)
				return e
			},
			func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			},
		} {
			if e := fn(); e != nil {
				_ = rawDB.Close()
				t.Fatal(e)
			}
		}
		_ = rawDB.Close()

		res, err := MigrateDeployment(ctx, rootDir, MigrateOptions{})
		if err != nil {
			t.Fatalf("MigrateDeployment failed: %v", err)
		}
		if res.ContinuedForgets != 1 || res.LiveAssets != 3 {
			t.Fatalf("expected ContinuedForgets=1 and LiveAssets=3, got %+v", res)
		}

		st, err := OpenDeployment(ctx, rootDir, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		if _, rErr := st.ReadAssetMeta(ctx, "proven-clean", 0); !errors.Is(rErr, ErrNotFound) {
			_ = st.Close()
			t.Fatalf("expected proven-clean hidden by stop-use barrier, got err=%v", rErr)
		}
		drainMaintain(t, st)
		rec, err := st.ForgetStatus(ctx, opID)
		_ = st.Close()
		if err != nil || rec.Status != "completed" || len(rec.Targets) != 1 || rec.Targets[0].ID != "proven-clean" {
			t.Fatalf("expected completed receipt after Maintain, got err=%v rec=%+v", err, rec)
		}

		rawTgt, _ := sql.Open("sqlite", filepath.ToSlash(filepath.Join(rootDir, "stores", res.TargetID, "ownward.sqlite")))
		var delEpoch uint64
		_ = rawTgt.QueryRow("SELECT deletion_epoch FROM access_header WHERE singleton=1").Scan(&delEpoch)
		_ = rawTgt.Close()
		if delEpoch != 1 {
			t.Fatalf("expected deletion_epoch incremented to 1, got %d", delEpoch)
		}
	})

	// 3. Blocker 1 Subcase C: `approved` on unchanged rev 1, BUT approver principal revision changed (stale/revoked approval) ->
	// MUST NOT erase rev 1; records declined with principal reconfirm error & preserves rev 1 + legacy_audit!
	t.Run("Blocker1_ApprovedWithStalePrincipalRevisionPreservesAsset", func(t *testing.T) {
		rootDir := filepath.Join(t.TempDir(), "v1-r8-approved-stale-principal")
		dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r8_stale_pr"})
		opID := "r8-approved-stale-pr"
		approvedAudit, _ := json.Marshal(map[string]any{
			"requester":         "mgr-v1",
			"approver":          "owner-v1",
			"approver_revision": 1, // Stale! Principal is now at revision 2!
			"request": map[string]any{
				"id":        opID,
				"operation": "forget",
				"targets":   []contract.AssetVersion{{ID: "proven-clean", Revision: 1}},
			},
			"status": "approved",
		})
		rawDB, _ := sql.Open("sqlite", filepath.ToSlash(dbPath))
		for _, fn := range []func() error{
			func() error {
				_, e := rawDB.Exec("UPDATE access_principals SET revision=2 WHERE id='owner-v1'")
				return e
			},
			func() error {
				_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
				return e
			},
			func() error {
				_, e := rawDB.Exec("INSERT OR REPLACE INTO authority_items VALUES('operations',?,1,'approved',?)", opID, approvedAudit)
				return e
			},
			func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			},
		} {
			if e := fn(); e != nil {
				_ = rawDB.Close()
				t.Fatal(e)
			}
		}
		_ = rawDB.Close()

		res, err := MigrateDeployment(ctx, rootDir, MigrateOptions{})
		if err != nil {
			t.Fatalf("MigrateDeployment failed: %v", err)
		}
		if res.ContinuedForgets != 0 || res.LiveAssets != 4 {
			t.Fatalf("expected 0 continued forgets & 4 live assets, got %+v", res)
		}
		st, err := OpenDeployment(ctx, rootDir, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		drainMaintain(t, st)
		meta, err := st.ReadAssetMeta(ctx, "proven-clean", 0)
		if err != nil {
			_ = st.Close()
			t.Fatalf("asset erased despite stale principal approval: %v", err)
		}
		rec, err := st.ForgetStatus(ctx, opID)
		_ = st.Close()
		if err != nil || meta.Revision != 1 || rec.Status != "declined" || rec.Error != legacyInvalidPrincipalForgetMessage {
			t.Fatalf("unexpected state: rev=%d rec=%+v err=%v", meta.Revision, rec, err)
		}
	})

	// 4. Major 2: Explicit `operation="forget"` with empty `targets=[]` (or duplicate target IDs, or bare `forget_operations` with 0 targets)
	// MUST fail closed BEFORE M0-a, preserving source DB, `storage.json`, and `assets/manifest.json` SHA-256 unchanged!
	for _, tc := range []struct {
		name           string
		status         string
		targets        []contract.AssetVersion
		bareUnderlying bool
	}{
		{name: "ExplicitForgetEmptyTargetsCleaning", status: "cleaning", targets: []contract.AssetVersion{}},
		{name: "ExplicitForgetEmptyTargetsDeclined", status: "declined", targets: []contract.AssetVersion{}},
		{name: "ExplicitForgetEmptyTargetsApproved", status: "approved", targets: []contract.AssetVersion{}},
		{name: "ExplicitForgetDuplicateTargets", status: "cleaning", targets: []contract.AssetVersion{{ID: "proven-clean", Revision: 1}, {ID: "proven-clean", Revision: 2}}},
		{name: "BareUnderlyingForgetWithoutTargets", bareUnderlying: true},
	} {
		t.Run("Major2_"+tc.name, func(t *testing.T) {
			rootDir := filepath.Join(t.TempDir(), "v1-r8-"+tc.name)
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r8_major2"})

			rawDB, _ := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if tc.bareUnderlying {
				if _, err := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES('bare-empty','owner-v1','','cleaning',0,0)"); err != nil {
					_ = rawDB.Close()
					t.Fatal(err)
				}
			} else {
				badAudit, _ := json.Marshal(map[string]any{
					"requester": "agent-v1",
					"request": map[string]any{
						"id":        "bad-" + tc.name,
						"operation": "forget",
						"targets":   tc.targets,
					},
					"status": tc.status,
				})
				if _, err := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID"); err != nil {
					_ = rawDB.Close()
					t.Fatal(err)
				}
				if _, err := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", "bad-"+tc.name, tc.status, badAudit); err != nil {
					_ = rawDB.Close()
					t.Fatal(err)
				}
			}
			_, _ = rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			_ = rawDB.Close()

			dbBefore := fileSHA256(t, dbPath)
			ptrBefore := fileSHA256(t, filepath.Join(rootDir, "storage.json"))
			manBefore := fileSHA256(t, filepath.Join(rootDir, "assets", "manifest.json"))

			if _, err := MigrateDeployment(ctx, rootDir, MigrateOptions{}); err == nil {
				t.Fatalf("R8 Major 2 regression (%s): MigrateDeployment succeeded on invalid/empty forget targets!", tc.name)
			}

			if got := fileSHA256(t, dbPath); got != dbBefore {
				t.Fatalf("%s mutated source DB SHA-256", tc.name)
			}
			if got := fileSHA256(t, filepath.Join(rootDir, "storage.json")); got != ptrBefore {
				t.Fatalf("%s mutated storage.json SHA-256", tc.name)
			}
			if got := fileSHA256(t, filepath.Join(rootDir, "assets", "manifest.json")); got != manBefore {
				t.Fatalf("%s mutated assets/manifest.json SHA-256", tc.name)
			}
		})
	}
}

func TestUnit1R9ReviewRegressions(t *testing.T) {
	ctx := context.Background()

	fileSHA256 := func(t *testing.T, p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	// 1. Conflicting dual-declaration / explicit zero-value cases MUST fail closed BEFORE M0-a
	// with unchanged SHA-256 on source DB, `storage.json`, and `assets/manifest.json`!
	for _, tc := range []struct {
		name               string
		opID               string
		rowState           string
		rawOpJSON          string
		underlyingDeclared int // >=0 inserts a cleaning forget_operations row + 1 forget_targets row
	}{
		{
			name:               "EmptyRequestTargetsWithNonEmptyTopTargetsDeclined",
			opID:               "r9-req-empty-top-nonempty",
			rowState:           "declined",
			rawOpJSON:          `{"requester":"agent-v1","targets":[{"id":"proven-clean","revision":1}],"request":{"id":"r9-req-empty-top-nonempty","operation":"forget","targets":[]},"status":"declined"}`,
			underlyingDeclared: -1,
		},
		{
			name:               "NonEmptyRequestTargetsWithEmptyTopTargetsDeclined",
			opID:               "r9-req-nonempty-top-empty",
			rowState:           "declined",
			rawOpJSON:          `{"requester":"agent-v1","targets":[],"request":{"id":"r9-req-nonempty-top-empty","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"declined"}`,
			underlyingDeclared: -1,
		},
		{
			name:               "NullRequestTargetsWithNonEmptyTopTargets",
			opID:               "r9-req-null-top-nonempty",
			rowState:           "declined",
			rawOpJSON:          `{"requester":"agent-v1","targets":[{"id":"proven-clean","revision":1}],"request":{"id":"r9-req-null-top-nonempty","operation":"forget","targets":null},"status":"declined"}`,
			underlyingDeclared: -1,
		},
		{
			name:               "NonEmptyRequestTargetsWithNullTopTargets",
			opID:               "r9-req-nonempty-top-null",
			rowState:           "declined",
			rawOpJSON:          `{"requester":"agent-v1","targets":null,"request":{"id":"r9-req-nonempty-top-null","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"declined"}`,
			underlyingDeclared: -1,
		},
		{
			name:               "EmptyTopIDWithNonEmptyRequestID",
			opID:               "r9-empty-top-id",
			rowState:           "declined",
			rawOpJSON:          `{"id":"","requester":"agent-v1","request":{"id":"r9-empty-top-id","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"declined"}`,
			underlyingDeclared: -1,
		},
		{
			name:               "UnderlyingDeclaredZeroWithActualOneTargetAndAudit",
			opID:               "r9-declared-zero-actual-one",
			rowState:           "cleaning",
			rawOpJSON:          `{"requester":"owner-v1","request":{"id":"r9-declared-zero-actual-one","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"cleaning"}`,
			underlyingDeclared: 0,
		},
		{
			name:               "UnderlyingDeclaredTwoWithActualOneTargetAndAudit",
			opID:               "r9-declared-two-actual-one",
			rowState:           "cleaning",
			rawOpJSON:          `{"requester":"owner-v1","request":{"id":"r9-declared-two-actual-one","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"cleaning"}`,
			underlyingDeclared: 2,
		},
	} {
		t.Run("Reject_"+tc.name, func(t *testing.T) {
			rootDir := filepath.Join(t.TempDir(), "v1-r9-"+tc.name)
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r9_reject"})

			rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			steps := []func() error{
				func() error {
					_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", tc.opID, tc.rowState, []byte(tc.rawOpJSON))
					return e
				},
			}
			if tc.underlyingDeclared >= 0 {
				steps = append(steps,
					func() error {
						_, e := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1")
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,'owner-v1','','cleaning',?,1)", tc.opID, tc.underlyingDeclared)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,'proven-clean',1)", tc.opID)
						return e
					},
				)
			}
			steps = append(steps, func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			})
			for _, fn := range steps {
				if e := fn(); e != nil {
					_ = rawDB.Close()
					t.Fatal(e)
				}
			}
			_ = rawDB.Close()

			dbBefore := fileSHA256(t, dbPath)
			ptrBefore := fileSHA256(t, filepath.Join(rootDir, "storage.json"))
			manBefore := fileSHA256(t, filepath.Join(rootDir, "assets", "manifest.json"))

			if _, err := MigrateDeployment(ctx, rootDir, MigrateOptions{}); err == nil {
				t.Fatalf("R9 Major regression (%s): MigrateDeployment accepted conflicting/zero target declaration!", tc.name)
			}
			if got := fileSHA256(t, dbPath); got != dbBefore {
				t.Fatalf("%s mutated source DB SHA-256", tc.name)
			}
			if got := fileSHA256(t, filepath.Join(rootDir, "storage.json")); got != ptrBefore {
				t.Fatalf("%s mutated storage.json SHA-256", tc.name)
			}
			if got := fileSHA256(t, filepath.Join(rootDir, "assets", "manifest.json")); got != manBefore {
				t.Fatalf("%s mutated assets/manifest.json SHA-256", tc.name)
			}
		})
	}

	// 2. Positive controls:
	// (a) Top-level `targets=[B@1]` ONLY (`request` omitted),
	// (b) Both `request.targets=[A@1]` and top-level `targets=[A@1]` matching identically,
	// (c) Underlying `forget_operations` with `targets=1` and actual `1` row in `forget_targets`!
	for _, pos := range []struct {
		name           string
		opID           string
		rowState       string
		rawOpJSON      string
		withUnderlying bool
	}{
		{
			name:      "TopLevelTargetsOnly",
			opID:      "r9-pos-top-only",
			rowState:  "declined",
			rawOpJSON: `{"id":"r9-pos-top-only","targets":[{"id":"proven-clean","revision":1}],"status":"declined"}`,
		},
		{
			name:      "BothListsPresentAndIdentical",
			opID:      "r9-pos-both-equal",
			rowState:  "declined",
			rawOpJSON: `{"id":"r9-pos-both-equal","requester":"agent-v1","targets":[{"id":"proven-clean","revision":1}],"request":{"id":"r9-pos-both-equal","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"declined"}`,
		},
		{
			name:           "UnderlyingDeclaredOneActualOne",
			opID:           "r9-pos-declared-one",
			rowState:       "cleaning",
			rawOpJSON:      `{"requester":"owner-v1","request":{"id":"r9-pos-declared-one","operation":"forget","targets":[{"id":"proven-clean","revision":1}]},"status":"cleaning"}`,
			withUnderlying: true,
		},
	} {
		t.Run("Pass_"+pos.name, func(t *testing.T) {
			rootDir := filepath.Join(t.TempDir(), "v1-r9-"+pos.name)
			dbPath := buildAuthenticV1DeploymentFixture(t, rootDir, v1FixtureConfig{systemID: "ow_r9_pass"})

			rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			steps := []func() error{
				func() error {
					_, e := rawDB.Exec("CREATE TABLE IF NOT EXISTS authority_items(kind TEXT NOT NULL,id TEXT NOT NULL,sequence INTEGER NOT NULL,state TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID")
					return e
				},
				func() error {
					_, e := rawDB.Exec("INSERT INTO authority_items VALUES('operations',?,1,?,?)", pos.opID, pos.rowState, []byte(pos.rawOpJSON))
					return e
				},
			}
			if pos.withUnderlying {
				steps = append(steps,
					func() error {
						_, e := rawDB.Exec("UPDATE access_header SET deletion_epoch=1 WHERE singleton=1")
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO forget_operations(id,principal,digest,state,targets,terms) VALUES(?,'owner-v1','','cleaning',1,1)", pos.opID)
						return e
					},
					func() error {
						_, e := rawDB.Exec("INSERT INTO forget_targets(operation,asset,revision) VALUES(?,'proven-clean',1)", pos.opID)
						return e
					},
				)
			}
			steps = append(steps, func() error {
				_, e := rawDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
				return e
			})
			for _, fn := range steps {
				if e := fn(); e != nil {
					_ = rawDB.Close()
					t.Fatal(e)
				}
			}
			_ = rawDB.Close()

			if _, err := MigrateDeployment(ctx, rootDir, MigrateOptions{}); err != nil {
				t.Fatalf("positive control %s failed: %v", pos.name, err)
			}
			st, err := OpenDeployment(ctx, rootDir, deploymentOptions())
			if err != nil {
				t.Fatal(err)
			}
			rec, err := st.ForgetStatus(ctx, pos.opID)
			_ = st.Close()
			if err != nil || len(rec.Targets) != 1 || rec.Targets[0].ID != "proven-clean" || rec.Targets[0].Revision != 1 {
				t.Fatalf("positive control %s receipt mismatch: err=%v rec=%+v", pos.name, err, rec)
			}
		})
	}
}
