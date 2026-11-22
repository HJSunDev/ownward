package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func testCompatBudget(t *testing.T) *resourcebudget.Budget {
	t.Helper()
	b, err := resourcebudget.New(64*resourcebudget.MiB, 8*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testControlInitial(comp, kernelGen string) contract.ControlState {
	return contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      comp,
		ActiveKernelGeneration: kernelGen,
	}
}

func publishTestAsset(t *testing.T, s *Store, id, text string) contract.AssetMeta {
	t.Helper()
	op := operation("op-" + id)
	w := stageTest(t, s, op, id, text, 1)
	if err := s.Publish(context.Background(), receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
	return w.Meta
}

func testFileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestInspectDeploymentReadOnlyZeroByteModification(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_test_space_a", 4)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishTestAsset(t, s, "asset-1", "alpha content")
	storeID := s.StoreID()
	dbPath := filepath.Join(root, "stores", storeID, "ownward.sqlite")

	// Live writer open: InspectDeployment must read cleanly without failing or taking exclusive lock.
	liveIns, err := InspectDeployment(ctx, root)
	if err != nil {
		t.Fatalf("live inspect failed: %v", err)
	}
	if !liveIns.StructureValid || liveIns.StoreID != storeID || liveIns.SQLiteFormat != CurrentSQLiteFormat || liveIns.LiveAssetCount != 1 {
		t.Fatalf("unexpected live inspection: %+v", liveIns)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	beforeDigest := testFileDigest(t, dbPath)
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	closedIns, err := InspectDeployment(ctx, root)
	if err != nil {
		t.Fatalf("closed inspect failed: %v", err)
	}
	if !closedIns.StructureValid || closedIns.StoreID != storeID || closedIns.ControlState.ActiveComposition != "comp-v1" || closedIns.Stamp.BusinessWriteSeq == 0 {
		t.Fatalf("unexpected closed inspection: %+v", closedIns)
	}
	afterDigest := testFileDigest(t, dbPath)
	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if beforeDigest != afterDigest || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("read-only InspectDeployment modified sqlite bytes or mtime")
	}
}

func TestWriteSeqAndBusinessWriteSeqGranularity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc1 := CurrentDataContract("test-cap", "emb_space_1", 4)
	dc2 := CurrentDataContract("test-cap-2", "emb_space_1", 4)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc1})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Idle no-op Maintain must NOT bump write_seq or business_write_seq.
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	afterIdle, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterIdle.WriteSeq != base.WriteSeq || afterIdle.BusinessWriteSeq != base.BusinessWriteSeq {
		t.Fatalf("idle Maintain bumped seqs: before=%+v after=%+v", base, afterIdle)
	}

	// 2. Audit write (RecordStoreCompat) bumps write_seq (for accurate Regime B change detection)
	// while NOT bumping business_write_seq (preserving zero-business-write rollback eligibility).
	if err := s.RecordStoreCompat(ctx, dc2); err != nil {
		t.Fatal(err)
	}
	afterAudit, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterAudit.WriteSeq <= base.WriteSeq || afterAudit.BusinessWriteSeq != base.BusinessWriteSeq {
		t.Fatalf("audit write seq mismatch: before=%+v after=%+v", base, afterAudit)
	}

	// 3. Bookkeeping write (Snapshot controlled_copies) does NOT poison write_seq or business_write_seq
	// (so StartUpgradeSession taking a snapshot never invalidates its own SnapshotStamp.WriteSeq).
	snap, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(snap.Path)
	afterBook, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterBook.WriteSeq != afterAudit.WriteSeq || afterBook.BusinessWriteSeq != afterAudit.BusinessWriteSeq {
		t.Fatalf("bookkeeping Snapshot poisoned seqs: before=%+v after=%+v", afterAudit, afterBook)
	}

	// 4. Business write (Publish) bumps BOTH write_seq and business_write_seq.
	if _, err := s.InitializeGeneration(ctx, "emb_space_1"); err != nil {
		t.Fatal(err)
	}
	p := contract.Principal{ID: "p-owner", Name: "owner", Revision: 1, Permissions: []contract.Permission{contract.ReadPermission, contract.MaintainPermission, contract.ManagePermission}, CredentialDigest: strings.Repeat("a", 64)}
	if err := s.PublishAccess(ctx, AccessHeader{System: "sys-seq", Revision: 1, DeletionEpoch: 1}, 0, []contract.Principal{p}); err != nil {
		t.Fatal(err)
	}
	authCtx, err := s.BeginAccess(ctx, p.CredentialDigest, contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	opBiz := operation("op-asset-biz")
	wBiz := stageTest(t, s, opBiz, "asset-biz", "hello", 1)
	wBiz.DeferOrganization = true
	if err := s.Publish(ctx, receipt(opBiz, wBiz), []AssetWrite{wBiz}); err != nil {
		t.Fatal(err)
	}
	afterBiz, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterBiz.WriteSeq <= afterBook.WriteSeq || afterBiz.BusinessWriteSeq <= afterBook.BusinessWriteSeq {
		t.Fatalf("business write did not bump both seqs: before=%+v after=%+v", afterBook, afterBiz)
	}

	// 5. Lease-only mutation via ClaimOrganization + release MUST bump write_seq (so Regime B never resurrects a released lease).
	lease, err := s.ClaimOrganization(authCtx, "asset-biz", "req-lease-1", 60)
	if err != nil || lease == nil {
		t.Fatalf("ClaimOrganization failed: lease=%+v err=%v", lease, err)
	}
	afterClaim, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeOrganizationLease(authCtx, "asset-biz", lease.Lease, 0, true); err != nil {
		t.Fatal(err)
	}
	afterLease, err := s.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterClaim.WriteSeq <= afterBiz.WriteSeq || afterLease.WriteSeq <= afterClaim.WriteSeq {
		t.Fatalf("lease-only organization_execution mutation did not bump write_seq: biz=%+v claim=%+v release=%+v", afterBiz, afterClaim, afterLease)
	}
}

func TestInspectGenerationVectorSpaceValidation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_space_old", vectorDimensions)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()
	activeGen, err := s.InitializeGeneration(ctx, "emb_space_old")
	if err != nil {
		t.Fatal(err)
	}
	meta := publishTestAsset(t, s, "asset-gen", "alpha")
	// Seed active generation with vector in emb_space_old.
	if err := s.write(ctx, func(tx *sql.Tx) error {
		var genSeq int64
		if e := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", activeGen).Scan(&genSeq); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,1,'snap1','active','ready','w1',0,1)`, genSeq, meta.ID)
		if e != nil {
			return e
		}
		orgID, _ := res.LastInsertId()
		if _, e := tx.ExecContext(ctx, `INSERT INTO vectors(organization,data,digest) VALUES(?,zeroblob(2048),zeroblob(32))`, orgID); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO vector_delta(organization,space) VALUES(?,'emb_space_old')`, orgID)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	// Register a concurrent building candidate generation holding a DIFFERENT vector space (emb_space_new)!
	state, _, err := s.BeginOrResumeRebuild(ctx, RebuildProvenance{
		SourceGeneration: activeGen,
		Space:            "emb_space_new",
		DerivedSchema:    CurrentDerivedSchema,
		DerivedLayout:    CurrentDerivedLayout,
		KernelGeneration: "kern-v2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		var candSeq int64
		if e := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", state.Generation).Scan(&candSeq); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,1,'snap1','active','ready','w2',0,2)`, candSeq, meta.ID)
		if e != nil {
			return e
		}
		candOrgID, _ := res.LastInsertId()
		if _, e := tx.ExecContext(ctx, `INSERT INTO vectors(organization,data,digest) VALUES(?,zeroblob(2048),zeroblob(32))`, candOrgID); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO vector_delta(organization,space) VALUES(?,'emb_space_new')`, candOrgID)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	closed = true
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Dual-space active + registered building candidate MUST be valid!
	ins, err := InspectDeployment(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if !ins.StructureValid || ins.ActiveVectorSpace != "emb_space_old" || ins.RegisteredRebuildGen != state.Generation {
		t.Fatalf("expected valid dual-space registered rebuild, got: %+v", ins)
	}

	// Corrupt active generation by mixing a mismatched vector_delta space inside activeGen itself -> MUST reject!
	s2, err := OpenDeployment(ctx, root, DeploymentOptions{Options: Options{Budget: budget, PauseMaintenance: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.write(ctx, func(tx *sql.Tx) error {
		var genSeq int64
		if e := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", activeGen).Scan(&genSeq); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,'asset-gen-2',1,'snap2','active','ready','w3',0,3)`, genSeq)
		if e != nil {
			return e
		}
		badOrgID, _ := res.LastInsertId()
		if _, e := tx.ExecContext(ctx, `INSERT INTO vectors(organization,data,digest) VALUES(?,zeroblob(2048),zeroblob(32))`, badOrgID); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO vector_delta(organization,space) VALUES(?,'emb_corrupt_mixed')`, badOrgID)
		return e
	}); err != nil {
		_ = s2.Close()
		t.Fatal(err)
	}
	_ = s2.Close()

	corruptIns, err := InspectDeployment(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if corruptIns.StructureValid {
		t.Fatalf("expected mixed vector space in active generation to fail StructureValid, got valid: %+v", corruptIns)
	}
}

func TestRelabelVectorSpaceStreamingAndAudit(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ownward.sqlite")
	budget := testCompatBudget(t)
	eq := embedding.VerifiedEquivalences()[0]
	oldSpace := eq.Source
	newSpace := eq.Target

	s, err := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	gen, err := s.InitializeGeneration(ctx, oldSpace)
	if err != nil {
		t.Fatal(err)
	}
	meta := publishTestAsset(t, s, "asset-relabel", "relabel target")
	vec := make([]float32, vectorDimensions)
	vec[0] = 1
	vecJSON, _ := json.Marshal(vec)
	staged, err := s.StageOrganization(ctx, gen, StringSource(fmt.Sprintf(`{"schema":"ownward.derived/v5","asset_id":%q,"asset_revision":%d,"generated_at":"2026-08-18T00:00:00Z","provider":"test","status":"ready","embedding_space":%q,"embedding":%s,"analysis":{"summary":"hello","cues":[],"topics":[]}}`, meta.ID, meta.Revision, oldSpace, string(vecJSON))))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, staged); err != nil {
		t.Fatal(err)
	}

	if err := s.RelabelVectorSpace(ctx, oldSpace, newSpace); err != nil {
		t.Fatalf("RelabelVectorSpace failed: %v", err)
	}

	var genSpace, deltaSpace string
	if err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT space FROM generations WHERE id=?", gen).Scan(&genSpace); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT space FROM vector_delta WHERE organization=?", staged.ID).Scan(&deltaSpace)
	}); err != nil {
		t.Fatal(err)
	}
	hdr, err := s.RecordHeader(ctx, staged)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := s.OpenOrganization(ctx, staged)
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if genSpace != newSpace || deltaSpace != newSpace || hdr.EmbeddingSpace != newSpace || !strings.Contains(string(fullBytes), newSpace) || strings.Contains(string(fullBytes), oldSpace) {
		t.Fatalf("relabel incomplete: gen=%q delta=%q hdr=%q full=%s", genSpace, deltaSpace, hdr.EmbeddingSpace, string(fullBytes))
	}
}

func TestForgetRevokesUpgradeSessionAndCleansAllNonActiveCopies(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_space_1", 4)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	meta := publishTestAsset(t, s, "asset-secret", "secret to forget")

	info, err := s.StartUpgradeSession(ctx, UpgradeJournal{
		TargetComposition:      "comp-v2",
		TargetKernelGeneration: "kern-v2",
		SourceContract:         dc,
		TargetContract:         dc,
	})
	if err != nil {
		t.Fatalf("StartUpgradeSession failed: %v", err)
	}
	candDir := filepath.Join(root, "stores", info.TargetStoreID)
	if _, err := os.Stat(filepath.Join(candDir, "ownward.sqlite")); err != nil {
		t.Fatalf("candidate store missing: %v", err)
	}

	// Start watcher BEFORE forget.
	watchDone := make(chan bool, 1)
	go func() {
		revoked, _ := s.WatchUpgradeSession(ctx, info.SessionID)
		watchDone <- revoked
	}()

	// Execute real forget (StageForget + CommitForget + Maintain/finishForget).
	if err := s.StageForget(ctx, "forget-op-1", []ForgetTarget{{ID: meta.ID, Revision: meta.Revision}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitForget(ctx, "forget-op-1"); err != nil {
		t.Fatal(err)
	}

	// Watcher MUST wake immediately with revoked == true.
	select {
	case rev := <-watchDone:
		if !rev {
			t.Fatal("WatchUpgradeSession did not report revoked=true")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WatchUpgradeSession did not wake on CommitForget")
	}

	// AdvanceUpgradeProgress MUST immediately return ErrSessionRevoked.
	if err := s.AdvanceUpgradeProgress(ctx, info.SessionID, info.FenceToken, UpgradePhasePrepared, CopyStateReady); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("expected ErrSessionRevoked, got %v", err)
	}

	// DrainMaintenance runs forgetBatch -> reclaim -> finishForget (cleanUpgradeCopiesForForget)!
	if err := s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ForgetState(ctx, "forget-op-1"); err != nil || st != "complete" {
		t.Fatalf("forget did not complete: state=%q err=%v", st, err)
	}
	if _, err := os.Stat(candDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("forgotten candidate store was NOT deleted: %v", err)
	}
	if _, err := os.Stat(UpgradeJournalPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade.json was not removed after candidate deletion: %v", err)
	}
}

func TestForgetConcurrentWithL4LockAndKill(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_space_1", 4)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	meta := publishTestAsset(t, s, "asset-l4", "secret with L4")
	info, err := s.StartUpgradeSession(ctx, UpgradeJournal{
		TargetComposition:      "comp-v2",
		TargetKernelGeneration: "kern-v2",
		SourceContract:         dc,
		TargetContract:         dc,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate upgrader holding external L4 lock in runtime/session-<sid>.lock.
	l4Path, err := SessionLockPath(root, info.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	l4, err := LockDirectory(l4Path)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.StageForget(ctx, "forget-l4", []ForgetTarget{{ID: meta.ID, Revision: meta.Revision}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitForget(ctx, "forget-l4"); err != nil {
		t.Fatal(err)
	}

	cleanDone := make(chan error, 1)
	go func() {
		_, err := s.cleanUpgradeCopiesForForget(ctx)
		cleanDone <- err
	}()

	// While finishForget is waiting on L4, AdvanceUpgradeProgress MUST NOT deadlock on upgradeJournalMu!
	time.Sleep(150 * time.Millisecond)
	progDone := make(chan error, 1)
	go func() {
		progDone <- s.AdvanceUpgradeProgress(ctx, info.SessionID, info.FenceToken, UpgradePhasePrepared, CopyStateReady)
	}()
	select {
	case err := <-progDone:
		if !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("expected ErrSessionRevoked without deadlock, got %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = l4.Close()
		t.Fatal("DEADLOCK: AdvanceUpgradeProgress blocked while finishForget waited on L4!")
	}

	// Simulate upgrader dying/releasing L4 -> finishForget MUST immediately finish & remove candidate!
	_ = l4.Close()
	select {
	case err := <-cleanDone:
		if err != nil {
			t.Fatalf("cleanUpgradeCopiesForForget failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishForget did not complete after L4 release")
	}

	candDir := filepath.Join(root, "stores", info.TargetStoreID)
	if _, err := os.Stat(candDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate dir survived after L4 release: %v", err)
	}
}

func TestAdmitUpgradeR6_1RacesAndIdempotency(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	budget := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_space_1", 4)

	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v2", "kern-v2"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	activeID := s.StoreID()
	oldID := "111111111111111111111111111111111111111111111111"
	opID := "222222222222222222222222222222222222222222222222"
	oldDir := filepath.Join(root, "stores", oldID)
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	activeDBBytes, err := os.ReadFile(filepath.Join(root, "stores", activeID, "ownward.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	oldDBPath := filepath.Join(oldDir, "ownward.sqlite")
	if err := os.WriteFile(oldDBPath, activeDBBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	oldDB, err := sql.Open("sqlite", oldDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldDB.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", oldID); err != nil {
		_ = oldDB.Close()
		t.Fatal(err)
	}
	_ = oldDB.Close()

	// Case 1: EntryState == pending MUST block /admit!
	j := UpgradeJournal{
		Schema:                 UpgradeJournalSchema,
		ID:                     opID,
		Mode:                   UpgradeModeExclusiveLegacy,
		Phase:                  UpgradePhaseAdmitting,
		SourceID:               oldID,
		TargetID:               activeID,
		SourceComposition:      "comp-v1",
		SourceKernelGeneration: "kern-v1",
		TargetComposition:      "comp-v2",
		TargetKernelGeneration: "kern-v2",
		SourceContract:         dc,
		TargetContract:         dc,
		RollbackSourceState:    RollbackStateDeleting, // Simulate concurrent finishForget already marked deleting!
		EntryState:             EntryStatePending,
		KeepRollback:           true,
		Copies: []UpgradeCopy{
			{ID: oldID, Role: CopyRoleSourceRetained, State: CopyStateDeleting},
			{ID: activeID, Role: CopyRoleCandidate, State: CopyStateActive},
		},
		Activation: UpgradeActivation{Kind: "desktop_install", ServiceIdentity: "svc-new-1", ServiceHealthy: true},
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := WriteUpgradeJournal(root, j); err != nil {
		t.Fatal(err)
	}
	admitted := false
	if _, err := s.AdmitUpgrade(ctx, opID, activeID, "svc-new-1", func() bool { return admitted }, func() error { admitted = true; return nil }); err == nil {
		t.Fatal("expected /admit to reject while EntryState == pending")
	}

	// Update EntryState to updated via MarkUpgradeEntryUpdated.
	if _, err := s.MarkUpgradeEntryUpdated(ctx, opID); err != nil {
		t.Fatal(err)
	}

	// Case 2 (R6-1 #1): KeepRollback == true encountering RollbackSourceState == "deleting" MUST NOT revert to retained or lie finalized=true!
	res, err := s.AdmitUpgrade(ctx, opID, activeID, "svc-new-1", func() bool { return admitted }, func() error { admitted = true; return nil })
	if err != nil {
		t.Fatalf("AdmitUpgrade failed: %v", err)
	}
	if !res.Admitted || res.Finalized || res.RollbackSourceState != RollbackStateDeleting {
		t.Fatalf("R6-1 #1 violated: expected Admitted=true, Finalized=false, RollbackSourceState=deleting, got %+v", res)
	}

	// Now simulate finishForget finishing deletion & removing upgrade.json!
	if _, err := s.cleanUpgradeCopiesForForget(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(UpgradeJournalPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json deleted once Admitted=true & EntryState=updated & copies deleted")
	}

	// Case 3: Retry /admit with SAME opID after journal removed -> MUST return idempotent success!
	retryRes, err := s.AdmitUpgrade(ctx, opID, activeID, "svc-new-1", func() bool { return admitted }, nil)
	if err != nil || !retryRes.Admitted || !retryRes.Finalized {
		t.Fatalf("idempotent retry of completed opID failed: res=%+v err=%v", retryRes, err)
	}
	// Unknown opID when journal is absent -> MUST BE REJECTED!
	if _, err := s.AdmitUpgrade(ctx, "333333333333333333333333333333333333333333333333", activeID, "svc-new-1", func() bool { return admitted }, nil); err == nil {
		t.Fatal("unknown opID was falsely accepted when upgrade.json was absent!")
	}
}

func TestStrippedOrdinaryBackupRestoreCrossFormatAndSpace(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	dstRoot := filepath.Join(t.TempDir(), "restored")
	archivePath := filepath.Join(t.TempDir(), "backup.zip")
	budget := testCompatBudget(t)
	oldDC := CurrentDataContract("old-cap", "emb_legacy_other_space", 4)

	s, err := OpenDeployment(ctx, srcRoot, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-old", "kern-old"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &oldDC})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()
	gen, err := s.InitializeGeneration(ctx, "emb_legacy_other_space")
	if err != nil {
		t.Fatal(err)
	}
	meta := publishTestAsset(t, s, "asset-backup", "preserved across backup")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		var genSeq int64
		if e := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", gen).Scan(&genSeq); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,1,'snap1','active','ready','w1',0,1)`, genSeq, meta.ID)
		if e != nil {
			return e
		}
		orgID, _ := res.LastInsertId()
		_, e = tx.ExecContext(ctx, `INSERT INTO vectors(organization,data,digest) VALUES(?,zeroblob(2048),zeroblob(32))`, orgID)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ExportArchive(ctx, archivePath); err != nil {
		t.Fatal(err)
	}
	closed = true
	_ = s.Close()

	// RestoreArchive strips derived tables & sets derived_state_mode='empty' so any new vector space can open cleanly!
	if _, err := RestoreArchive(ctx, archivePath, dstRoot, Options{Budget: budget}); err != nil {
		t.Fatalf("RestoreArchive failed: %v", err)
	}
	ins, err := InspectDeployment(ctx, dstRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !ins.StructureValid || ins.DerivedStateMode != DerivedStateEmpty || ins.ActiveVectorSpace != "" || ins.VectorCount != 0 || ins.LiveAssetCount != 1 {
		t.Fatalf("stripped backup restore did not clear derived/vector state cleanly: %+v", ins)
	}

	// R8-2: Opening the restored dir and calling InitializeGeneration with live_assets > 0
	// MUST succeed when derived_state_mode=='empty' and flip store_compat to 'populated'!
	newDC := CurrentDataContract("new-cap", "emb_brand_new_space_v2", 8)
	rs, err := OpenDeployment(ctx, dstRoot, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-new", "kern-new"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &newDC})
			return err
		},
	})
	if err != nil {
		t.Fatalf("open restored deployment failed: %v", err)
	}
	newGen, err := rs.InitializeGeneration(ctx, "emb_brand_new_space_v2")
	if err != nil {
		_ = rs.Close()
		t.Fatalf("R8-2 InitializeGeneration after stripped RestoreArchive failed: %v", err)
	}
	if newGen == "" {
		_ = rs.Close()
		t.Fatal("expected non-empty generation after bootstrap")
	}
	// Once populated, a second InitializeGeneration with live assets & DIFFERENT space must STILL be rejected!
	if _, err := rs.InitializeGeneration(ctx, "emb_another_space_v3"); err == nil {
		_ = rs.Close()
		t.Fatal("expected InitializeGeneration to fail once derived_state_mode is populated with live assets")
	}
	_ = rs.Close()
	insAfter, err := InspectDeployment(ctx, dstRoot)
	if err != nil {
		t.Fatal(err)
	}
	if insAfter.DerivedStateMode != DerivedStatePopulated || insAfter.ActiveVectorSpace != "emb_brand_new_space_v2" {
		t.Fatalf("expected populated derived state after bootstrap, got %+v", insAfter)
	}

	// R8-2 (path 2): Restored archive can ALSO bootstrap via FinishRebuildCatchUp when derived_state is empty!
	dstRoot2 := filepath.Join(t.TempDir(), "restored-rebuild")
	if _, err := RestoreArchive(ctx, archivePath, dstRoot2, Options{Budget: budget}); err != nil {
		t.Fatalf("second RestoreArchive failed: %v", err)
	}
	rs2, err := OpenDeployment(ctx, dstRoot2, DeploymentOptions{
		Options: Options{Budget: budget, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-new", "kern-new"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &newDC})
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rs2.Close()
	state, _, err := rs2.BeginOrResumeRebuild(ctx, RebuildProvenance{Space: "emb_brand_new_space_v2", KernelGeneration: "kern-new"})
	if err != nil {
		t.Fatalf("BeginOrResumeRebuild on restored empty derived store failed: %v", err)
	}
	bkOrgJSON := `{"asset_id":"asset-backup","asset_revision":1,"status":"pending","inputs_known":true,"analysis":{"summary":"","topics":[],"cues":[]}}`
	bkStaged, err := rs2.StageOrganization(ctx, state.Generation, StringSource(bkOrgJSON))
	if err != nil {
		t.Fatalf("StageOrganization on restored empty derived store failed: %v", err)
	}
	if err := rs2.UpsertRebuildOrganization(ctx, bkStaged); err != nil {
		t.Fatalf("UpsertRebuildOrganization on restored empty derived store failed: %v", err)
	}
	stamp, err := rs2.RetrievalStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sStamp, err := rs2.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rs2.FinishRebuildCatchUp(ctx, state.Generation, stamp, sStamp.DeletionEpoch); err != nil {
		t.Fatalf("R8-2 FinishRebuildCatchUp from empty derived_state failed: %v", err)
	}
	gen2, space2, err := rs2.Generation(ctx)
	if err != nil || gen2 != state.Generation || space2 != "emb_brand_new_space_v2" {
		t.Fatalf("unexpected generation after empty-derived FinishRebuildCatchUp: gen=%s space=%s err=%v", gen2, space2, err)
	}
}

func TestScanRebuildDeltaBoundedBatchesAndReadEmbeddingInput(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ownward.sqlite")
	budget := testCompatBudget(t)
	s, err := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	gen, err := s.InitializeGeneration(ctx, "emb_delta_v1")
	if err != nil {
		t.Fatal(err)
	}

	// R8-7: Seed > RebuildDeltaBatchUpserts (140) short assets + 1 long unorganized (360 KB) + 1 organized asset.
	for i := 0; i < RebuildDeltaBatchUpserts+15; i++ {
		publishTestAsset(t, s, fmt.Sprintf("a-%03d", i), fmt.Sprintf("short note %03d", i))
	}
	longID := "a-long-unorg"
	longText := strings.Repeat("long unorganized payload without semantic analysis. ", 7000)
	publishTestAsset(t, s, longID, longText)

	orgID := "a-organized"
	publishTestAsset(t, s, orgID, strings.Repeat("organized document raw text. ", 200))
	orgPayload := `{"asset_id":"a-organized","asset_revision":1,"status":"ready","inputs_known":true,"analysis":{"summary":"compact semantic summary","topics":["alpha","beta"],"cues":[]},"semantic_receipt":{"status":"accepted","provider":"test"}}`
	orgStaged, err := s.StageOrganization(ctx, gen, StringSource(orgPayload))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, orgStaged); err != nil {
		t.Fatal(err)
	}

	cand, _, err := s.BeginOrResumeRebuild(ctx, RebuildProvenance{Space: "emb_delta_v2", KernelGeneration: "kern-delta"})
	if err != nil {
		t.Fatal(err)
	}
	delta, err := s.ScanRebuildDelta(ctx, gen, cand.Generation)
	if err != nil {
		t.Fatalf("ScanRebuildDelta failed: %v", err)
	}
	if len(delta.Upserts) != RebuildDeltaBatchUpserts {
		t.Fatalf("R8-7 expected bounded batch len(Upserts)=%d, got %d", RebuildDeltaBatchUpserts, len(delta.Upserts))
	}
	if !delta.HasMore {
		t.Fatal("R8-7 expected HasMore=true when live delta exceeds batch cap")
	}
	if delta.TotalUpserts != RebuildDeltaBatchUpserts+17 || delta.TotalItems() != RebuildDeltaBatchUpserts+17 {
		t.Fatalf("R8-7 unexpected scalar totals: %+v", delta)
	}

	// R8-6 & R8-7: Verify ReadEmbeddingInput canonical eligibility & strict byte bound!
	longInp, err := s.ReadEmbeddingInput(ctx, longID, 1, 320)
	if err != nil {
		t.Fatalf("ReadEmbeddingInput(long) failed: %v", err)
	}
	if longInp.Eligible || longInp.HasSemantic || longInp.RawShortText != "" || longInp.ContentBytes <= 320 {
		t.Fatalf("R8-6/R8-7 long unorganized doc must stay ineligible with 0 raw payload returned, got %+v", longInp)
	}

	shortInp, err := s.ReadEmbeddingInput(ctx, "a-000", 1, 320)
	if err != nil {
		t.Fatalf("ReadEmbeddingInput(short) failed: %v", err)
	}
	if !shortInp.Eligible || shortInp.HasSemantic || shortInp.RawShortText != "short note 000" {
		t.Fatalf("unexpected ReadEmbeddingInput(short): %+v", shortInp)
	}

	orgInp, err := s.ReadEmbeddingInput(ctx, orgID, 1, 320)
	if err != nil {
		t.Fatalf("ReadEmbeddingInput(organized) failed: %v", err)
	}
	if !orgInp.Eligible || !orgInp.HasSemantic || orgInp.RawShortText != "" || orgInp.Analysis.Summary != "compact semantic summary" {
		t.Fatalf("unexpected ReadEmbeddingInput(organized): %+v", orgInp)
	}
}

// TestFinishForgetRefusesCompleteWhileTargetsUnreclaimed guards against the
// CommitForget-vs-Maintain race where finishForget runs right after CommitForget
// transitions an operation to 'cleaning' before forgetBatch/reclaimPayload have
// physically deleted target assets and chunks.
func TestFinishForgetRefusesCompleteWhileTargetsUnreclaimed(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ownward.sqlite")
	budget := testCompatBudget(t)
	s, err := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.InitializeGeneration(ctx, "emb_forget_race_v1"); err != nil {
		t.Fatal(err)
	}
	meta := publishTestAsset(t, s, "asset-race-forget", "sensitive content that must be physically erased")
	if err := s.StageForget(ctx, "op-race-1", []ForgetTarget{{ID: meta.ID, Revision: meta.Revision}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitForget(ctx, "op-race-1"); err != nil {
		t.Fatal(err)
	}
	// Simulate finishForget running immediately after CommitForget (before forgetBatch/reclaimPayload).
	more, err := s.finishForget(ctx)
	if err != nil {
		t.Fatalf("finishForget returned error: %v", err)
	}
	if !more {
		t.Fatal("finishForget returned more=false despite un-deleted target assets")
	}
	state, err := s.ForgetState(ctx, "op-race-1")
	if err != nil {
		t.Fatal(err)
	}
	if state != "cleaning" {
		t.Fatalf("finishForget prematurely marked forget state=%q while target assets still existed", state)
	}
	// Full DrainMaintenance must physically erase assets + chunks and THEN mark complete.
	if err := s.DrainMaintenance(ctx); err != nil {
		t.Fatalf("DrainMaintenance failed: %v", err)
	}
	state, err = s.ForgetState(ctx, "op-race-1")
	if err != nil || state != "complete" {
		t.Fatalf("expected forget state=complete after DrainMaintenance, got %q err=%v", state, err)
	}
	var retained int
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM assets)+(SELECT count(*) FROM content_chunks)").Scan(&retained)
	}); err != nil || retained != 0 {
		t.Fatalf("forgotten asset/chunks remained after complete: retained=%d err=%v", retained, err)
	}
}

// TestStartUpgradeSessionForgetRaceLeavesZeroCandidateData deterministically
// reproduces R11-1 under BOTH critical interleavings:
//  1. CommitForget + DrainMaintenance race right BEFORE Step 4 MkdirAll/copyFileSynced.
//  2. CommitForget + DrainMaintenance race right AFTER Step 4 materialized the full
//     candidate SQLite file containing forgotten plaintext (before Step 5 check).
//
// In both cases L4 strictly serializes StartUpgradeSession against
// cleanUpgradeCopiesForForget: forget cannot finish until L4 is released,
// StartUpgradeSession returns ErrSessionRevoked, ZERO non-source directories or
// forgotten plaintext survive in stores/, and upgrade.json is removed.
func TestStartUpgradeSessionForgetRaceLeavesZeroCandidateData(t *testing.T) {
	ctx := context.Background()
	dc := CurrentDataContract("test-cap", "emb_r11_1", 4)
	const secret = "TOP_SECRET_R11_1_FORGOTTEN_PLAINTEXT_MUST_NOT_SURVIVE"

	runCase := func(t *testing.T, afterCopy bool) {
		root := t.TempDir()
		budget := testCompatBudget(t)
		s, err := OpenDeployment(ctx, root, DeploymentOptions{
			Options: Options{Budget: budget, PauseMaintenance: true},
			Initialize: func(ctx context.Context, st *Store, _ string) error {
				_, err := st.OpenControlAuthority(ctx, testControlInitial("comp-v1", "kern-v1"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
				return err
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.InitializeGeneration(ctx, "emb_r11_1"); err != nil {
			t.Fatal(err)
		}
		meta := publishTestAsset(t, s, "asset-r11-1", secret)

		hookEntered := make(chan struct{})
		hookRelease := make(chan struct{})
		hookFn := func() {
			close(hookEntered)
			<-hookRelease
		}
		if afterCopy {
			s.upgradeSessionAfterCopyHook = hookFn
		} else {
			s.upgradeSessionBeforeCopyHook = hookFn
		}

		startResCh := make(chan error, 1)
		go func() {
			_, sErr := s.StartUpgradeSession(ctx, UpgradeJournal{
				SourceComposition:      "comp-v1",
				SourceKernelGeneration: "kern-v1",
				TargetComposition:      "comp-v2",
				TargetKernelGeneration: "kern-v2",
				SourceContract:         dc,
				TargetContract:         dc,
				Reasons:                []string{"vector_space_rebuild"},
			})
			startResCh <- sErr
		}()

		select {
		case <-hookEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("StartUpgradeSession did not reach race hook")
		}

		// CommitForget marks upgrade_sessions='revoked' and cancels copyCtx while L4 is held.
		if err := s.StageForget(ctx, "op-r11-1", []ForgetTarget{{ID: meta.ID, Revision: meta.Revision}}); err != nil {
			close(hookRelease)
			t.Fatal(err)
		}
		if err := s.CommitForget(ctx, "op-r11-1"); err != nil {
			close(hookRelease)
			t.Fatal(err)
		}

		// Start DrainMaintenance concurrently: MUST block on L4 rather than marking forget complete early!
		drainErrCh := make(chan error, 1)
		go func() {
			drainErrCh <- s.DrainMaintenance(ctx)
		}()

		select {
		case dErr := <-drainErrCh:
			close(hookRelease)
			t.Fatalf("R11-1 DrainMaintenance completed BEFORE StartUpgradeSession released L4! err=%v", dErr)
		case <-time.After(150 * time.Millisecond):
		}

		// Release StartUpgradeSession while it STILL holds L4.
		close(hookRelease)

		select {
		case sErr := <-startResCh:
			if !errors.Is(sErr, ErrSessionRevoked) {
				t.Fatalf("expected ErrSessionRevoked from StartUpgradeSession, got %v", sErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("StartUpgradeSession timed out after hook release (possible deadlock)")
		}

		select {
		case dErr := <-drainErrCh:
			if dErr != nil {
				t.Fatalf("DrainMaintenance failed: %v", dErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("DrainMaintenance timed out after L4 release (possible deadlock)")
		}

		state, err := s.ForgetState(ctx, "op-r11-1")
		if err != nil || state != "complete" {
			t.Fatalf("expected forget_state=complete, got %q err=%v", state, err)
		}
		var retained int
		if err := s.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM assets)+(SELECT count(*) FROM content_chunks)+(SELECT count(*) FROM upgrade_sessions)").Scan(&retained)
		}); err != nil || retained != 0 {
			t.Fatalf("expected 0 assets/chunks/sessions in source, got %d err=%v", retained, err)
		}
		if _, err := os.Stat(UpgradeJournalPath(root)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected upgrade.json absent after forget completion, got err=%v", err)
		}

		// Verify ZERO non-source directories exist in stores/ AND zero forgotten plaintext bytes anywhere under stores/!
		entries, err := os.ReadDir(filepath.Join(root, "stores"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != s.StoreID() {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("R11-1 leaked candidate store dir after forget complete: stores=%v active=%s", names, s.StoreID())
		}
		_ = filepath.WalkDir(filepath.Join(root, "stores"), func(path string, d os.DirEntry, wErr error) error {
			if wErr == nil && !d.IsDir() {
				if raw, rErr := os.ReadFile(path); rErr == nil && strings.Contains(string(raw), secret) {
					t.Fatalf("R11-1 forgotten plaintext survived on disk in %s", path)
				}
			}
			return nil
		})
	}

	t.Run("BeforeCopyMkdirAll", func(t *testing.T) { runCase(t, false) })
	t.Run("AfterCopyBeforeStep5", func(t *testing.T) { runCase(t, true) })
}

func TestRetainedSourceConcurrentReclaimAndCrashRestart(t *testing.T) {
	ctx := context.Background()
	oldID := strings.Repeat("1", 48)
	openFixture := func(root string) *Store {
		b := testCompatBudget(t)
		dc := CurrentDataContract("test-cap", "emb_space_1", 4)
		s, err := OpenDeployment(ctx, root, DeploymentOptions{
			Options: Options{Budget: b, PauseMaintenance: true},
			Initialize: func(ctx context.Context, st *Store, _ string) error {
				_, e := st.OpenControlAuthority(ctx, testControlInitial("comp-v2", "kern-v2"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
				return e
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	if childRoot := os.Getenv("OWNWARD_R10_CONCURRENT_RECLAIM_ROOT"); childRoot != "" {
		s := openFixture(childRoot)
		defer s.Close()
		testRetainedReclaimAfterRenameHook = func(_ context.Context, _ string) {
			// Give concurrent cleanUpgradeCopiesForForget a window to contend while rename is live, then crash!
			time.Sleep(80 * time.Millisecond)
			os.Exit(73)
		}
		done := make(chan error, 2)
		go func() {
			_, e := s.CommitUpgradeJournal(ctx)
			done <- e
		}()
		go func() {
			_, e := s.cleanUpgradeCopiesForForget(ctx)
			done <- e
		}()
		t.Fatalf("expected child exit after rename, got %v", <-done)
	}

	// Unit CAS invariant check: ClaimCopyReclaimID never overwrites an existing claim,
	// and ClearCopyReclaimIDMatch refuses mismatched tokens.
	jCAS := UpgradeJournal{
		Copies: []UpgradeCopy{{ID: oldID, Role: CopyRoleSourceRetained, State: CopyStateDeleting}},
	}
	firstClaim, err := jCAS.ClaimCopyReclaimID(oldID, strings.Repeat("a", 48))
	if err != nil || firstClaim != strings.Repeat("a", 48) {
		t.Fatalf("first claim failed: %q %v", firstClaim, err)
	}
	secondClaim, err := jCAS.ClaimCopyReclaimID(oldID, strings.Repeat("b", 48))
	if err != nil || secondClaim != firstClaim {
		t.Fatalf("CAS violated: second claim returned %q err=%v, want %q", secondClaim, err, firstClaim)
	}
	if err := jCAS.ClearCopyReclaimIDMatch(oldID, strings.Repeat("b", 48)); err == nil {
		t.Fatal("expected ClearCopyReclaimIDMatch to reject mismatched reclaim ID")
	}
	if jCAS.AllNonActiveCopiesDeleted(strings.Repeat("9", 48)) {
		t.Fatal("AllNonActiveCopiesDeleted must be false while ReclaimID is non-empty")
	}

	root := t.TempDir()
	s := openFixture(root)
	targetID := s.StoreID()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(root, "stores", oldID)
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "stores", targetID, "ownward.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	oldDBPath := filepath.Join(oldDir, "ownward.sqlite")
	if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", oldDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", oldID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	j := UpgradeJournal{
		Schema:              UpgradeJournalSchema,
		ID:                  strings.Repeat("2", 48),
		SourceID:            oldID,
		TargetID:            targetID,
		Phase:               UpgradePhaseActivated,
		EntryState:          EntryStateUpdated,
		RollbackSourceState: RollbackStateRetained,
		Activation:          UpgradeActivation{Admitted: true},
		Copies:              []UpgradeCopy{{ID: oldID, Role: CopyRoleSourceRetained, State: CopyStateActive}},
	}
	if err := WriteUpgradeJournal(root, j); err != nil {
		t.Fatal(err)
	}

	child := exec.Command(os.Args[0], "-test.run=^TestRetainedSourceConcurrentReclaimAndCrashRestart$", "-test.timeout=15s")
	child.Env = append(os.Environ(), "OWNWARD_R10_CONCURRENT_RECLAIM_ROOT="+root)
	out, err := child.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 73 {
		t.Fatalf("unexpected child outcome: %s (%v)", out, err)
	}

	jAfter, err := ReadUpgradeJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	cAfter, ok := jAfter.FindCopy(oldID)
	if !ok {
		t.Fatal("missing source copy entry after crash")
	}
	ents, err := os.ReadDir(filepath.Join(root, "stores"))
	if err != nil {
		t.Fatal(err)
	}
	var moved string
	for _, ent := range ents {
		if ent.Name() != targetID {
			moved = ent.Name()
		}
	}
	if moved == "" || moved == oldID {
		t.Fatalf("expected renamed reclaim directory on disk, got %q", moved)
	}
	if cAfter.ReclaimID != moved {
		t.Fatalf("persisted ReclaimID %q != actual renamed directory %q", cAfter.ReclaimID, moved)
	}

	// Reopening Deployment automatically resumes committing cleanup from ReclaimID and finalizes!
	sRecovered := openFixture(root)
	res, err := sRecovered.CommitUpgradeJournal(ctx)
	_ = sRecovered.Close()
	if err != nil || !res.Finalized {
		t.Fatalf("post-crash recovery failed: res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "stores", moved)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("renamed reclaim directory %s survived recovery: %v", moved, statErr)
	}
	if _, jErr := ReadUpgradeJournal(root); !errors.Is(jErr, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json removed after recovery, got %v", jErr)
	}
}

func TestRetainedSourceTransientSQLiteBusyVsDefiniteDisqualification(t *testing.T) {
	ctx := context.Background()
	oldID := strings.Repeat("1", 48)
	openFixture := func(root string) *Store {
		b := testCompatBudget(t)
		dc := CurrentDataContract("test-cap", "emb_space_1", 4)
		s, err := OpenDeployment(ctx, root, DeploymentOptions{
			Options: Options{Budget: b, PauseMaintenance: true},
			Initialize: func(ctx context.Context, st *Store, _ string) error {
				_, e := st.OpenControlAuthority(ctx, testControlInitial("comp-v2", "kern-v2"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
				return e
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	root := t.TempDir()
	s := openFixture(root)
	targetID := s.StoreID()
	if _, err := s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	defer s.Close()

	oldDir := filepath.Join(root, "stores", oldID)
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "stores", targetID, "ownward.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	oldDBPath := filepath.Join(oldDir, "ownward.sqlite")
	if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", oldDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", oldID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	j := UpgradeJournal{
		Schema:              UpgradeJournalSchema,
		ID:                  strings.Repeat("2", 48),
		SourceID:            oldID,
		TargetID:            targetID,
		Phase:               UpgradePhaseActivated,
		EntryState:          EntryStateUpdated,
		RollbackSourceState: RollbackStateRetained,
		Activation:          UpgradeActivation{Admitted: true},
		Copies:              []UpgradeCopy{{ID: oldID, Role: CopyRoleSourceRetained, State: CopyStateActive}},
	}
	if err := WriteUpgradeJournal(root, j); err != nil {
		t.Fatal(err)
	}

	// Hold native SQLite BEGIN EXCLUSIVE on genuine retained source -> transient SQLITE_BUSY
	// MUST NOT cache BlockedSignature or classify as ErrRetainedSourceUnverified!
	hold, err := sql.Open("sqlite", oldDBPath)
	if err != nil {
		t.Fatal(err)
	}
	hold.SetMaxOpenConns(1)
	if _, err := hold.Exec("PRAGMA journal_mode=DELETE; BEGIN EXCLUSIVE"); err != nil {
		_ = hold.Close()
		t.Fatal(err)
	}
	res, commitErr := s.CommitUpgradeJournal(ctx)
	_, _ = hold.Exec("ROLLBACK")
	_ = hold.Close()
	if commitErr == nil || res.Finalized {
		t.Fatalf("expected transient SQLITE_BUSY error, got res=%+v err=%v", res, commitErr)
	}
	if errors.Is(commitErr, ErrRetainedSourceUnverified) {
		t.Fatalf("transient SQLITE_BUSY must NOT be classified as ErrRetainedSourceUnverified: %v", commitErr)
	}

	afterBusy, err := ReadUpgradeJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	cBusy, _ := afterBusy.FindCopy(oldID)
	if cBusy.BlockedSignature != "" || afterBusy.AllPendingCopiesBlockedUnchanged(root, targetID) {
		t.Fatalf("transient SQLITE_BUSY cached BlockedSignature=%q unchanged=%t", cBusy.BlockedSignature, afterBusy.AllPendingCopiesBlockedUnchanged(root, targetID))
	}

	// Once unlocked, background forget cleanup (with zero file mtime/size changes!) MUST succeed and finish!
	cleaned, forgetErr := s.cleanUpgradeCopiesForForget(ctx)
	if forgetErr != nil || !cleaned {
		t.Fatalf("cleanUpgradeCopiesForForget after SQLITE_BUSY unlock failed: cleaned=%t err=%v", cleaned, forgetErr)
	}
	if _, statErr := os.Stat(oldDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected genuine source deleted after unlock, got %v", statErr)
	}
	if _, jErr := ReadUpgradeJournal(root); !errors.Is(jErr, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json removed after unlock cleanup, got %v", jErr)
	}

	// Subcase B (R10): Context cancellation mid-inspection (right before reading store_meta.format,
	// on BOTH normal main DB and hot-journal probe DB) MUST propagate context.Canceled without
	// caching BlockedSignature, while genuine wrong-identity/missing-format still caches BlockedSignature!
	for _, hotJournal := range []bool{false, true} {
		name := "cancel-main-format-read"
		if hotJournal {
			name = "cancel-probe-format-read"
		}
		t.Run(name, func(t *testing.T) {
			if err := os.MkdirAll(oldDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			db2, err := sql.Open("sqlite", oldDBPath)
			if err != nil {
				t.Fatal(err)
			}
			db2.SetMaxOpenConns(1)
			if _, err := db2.Exec("PRAGMA journal_mode=DELETE; UPDATE storage_migration SET id=?, activated=1;", oldID); err != nil {
				_ = db2.Close()
				t.Fatal(err)
			}
			if hotJournal {
				if _, err := db2.Exec("PRAGMA cache_size=1; BEGIN IMMEDIATE; CREATE TABLE hot_tmp(k TEXT); INSERT INTO hot_tmp SELECT hex(zeroblob(8192)) FROM (WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<12) SELECT x FROM c);"); err != nil {
					_ = db2.Close()
					t.Fatal(err)
				}
				hm, mErr := os.ReadFile(oldDBPath)
				hj, jErr := os.ReadFile(oldDBPath + "-journal")
				_, _ = db2.Exec("ROLLBACK")
				_ = db2.Close()
				if mErr != nil || jErr != nil || len(hj) == 0 {
					t.Fatalf("failed to build hot journal fixture: %v %v", mErr, jErr)
				}
				if err := os.WriteFile(oldDBPath, hm, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(oldDBPath+"-journal", hj, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = db2.Close()
			}
			if err := WriteUpgradeJournal(root, j); err != nil {
				t.Fatal(err)
			}

			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			testBeforeInspectFormatReadHook = cancel
			cRes, cErr := s.CommitUpgradeJournal(attempt)
			testBeforeInspectFormatReadHook = nil
			if !errors.Is(cErr, context.Canceled) || cRes.Finalized {
				t.Fatalf("expected context.Canceled without finalizing, got res=%+v err=%v", cRes, cErr)
			}
			if errors.Is(cErr, ErrRetainedSourceUnverified) {
				t.Fatalf("context cancellation must NOT wrap ErrRetainedSourceUnverified: %v", cErr)
			}
			afterCancel, err := ReadUpgradeJournal(root)
			if err != nil {
				t.Fatal(err)
			}
			cItem, _ := afterCancel.FindCopy(oldID)
			if cItem.BlockedSignature != "" || afterCancel.AllPendingCopiesBlockedUnchanged(root, targetID) {
				t.Fatalf("cancellation cached BlockedSignature=%q unchanged=%t", cItem.BlockedSignature, afterCancel.AllPendingCopiesBlockedUnchanged(root, targetID))
			}

			okClean, fErr := s.cleanUpgradeCopiesForForget(ctx)
			if fErr != nil || !okClean {
				t.Fatalf("fresh-context forget cleanup after cancellation failed: cleaned=%t err=%v", okClean, fErr)
			}
			if _, statErr := os.Stat(oldDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected genuine source deleted on fresh-context retry, got %v", statErr)
			}
		})
	}

	// Subcase C: Genuine missing store_meta.format or wrong storage_migration.id MUST still
	// return ErrRetainedSourceUnverified and cache BlockedSignature!
	for _, badMode := range []string{"missing-format", "wrong-identity"} {
		t.Run("definite-"+badMode, func(t *testing.T) {
			if err := os.MkdirAll(oldDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			db3, err := sql.Open("sqlite", oldDBPath)
			if err != nil {
				t.Fatal(err)
			}
			if badMode == "missing-format" {
				_, err = db3.Exec("DELETE FROM store_meta WHERE key='format'; PRAGMA wal_checkpoint(TRUNCATE);")
			} else {
				_, err = db3.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", strings.Repeat("f", 48))
			}
			_ = db3.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteUpgradeJournal(root, j); err != nil {
				t.Fatal(err)
			}
			dRes, dErr := s.CommitUpgradeJournal(ctx)
			if !errors.Is(dErr, ErrRetainedSourceUnverified) || dRes.Finalized {
				t.Fatalf("expected ErrRetainedSourceUnverified, got res=%+v err=%v", dRes, dErr)
			}
			afterDef, err := ReadUpgradeJournal(root)
			if err != nil {
				t.Fatal(err)
			}
			cDef, _ := afterDef.FindCopy(oldID)
			if cDef.BlockedSignature == "" || !afterDef.AllPendingCopiesBlockedUnchanged(root, targetID) {
				t.Fatalf("expected BlockedSignature cached for %s, got sig=%q unchanged=%t", badMode, cDef.BlockedSignature, afterDef.AllPendingCopiesBlockedUnchanged(root, targetID))
			}
			_ = os.RemoveAll(oldDir)
			_ = RemoveUpgradeJournal(root)
		})
	}

	// Subcase D (R11): Transient SQLite IOERR (code 10) on ANY ReadStoreStamp query
	// (access_header, derived_state, store_meta) MUST prevent destructive completion,
	// preserve the error type without caching BlockedSignature, and succeed once IOERR clears;
	// while legacy/stripped stores with empty or absent optional stamp rows/tables still open cleanly!
	for _, matchStmt := range []string{"access_header", "derived_state", "store_meta"} {
		t.Run("stamp-ioerr-"+matchStmt, func(t *testing.T) {
			if err := os.MkdirAll(oldDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			db4, err := sql.Open("sqlite", oldDBPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db4.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", oldID); err != nil {
				_ = db4.Close()
				t.Fatal(err)
			}
			_ = db4.Close()
			if err := WriteUpgradeJournal(root, j); err != nil {
				t.Fatal(err)
			}

			faultDB := sql.OpenDB(testInjectedSQLiteIOErrConnector{})
			defer faultDB.Close()
			hits := 0
			testInspectStampQueryerHook = func(q queryer) queryer {
				return testStampFaultQueryer{queryer: q, fault: faultDB, match: matchStmt, hits: &hits}
			}
			ioRes, ioErr := s.CommitUpgradeJournal(ctx)
			testInspectStampQueryerHook = nil

			var injected testInjectedSQLiteIOErr
			if hits == 0 || !errors.As(ioErr, &injected) || ioRes.Finalized {
				t.Fatalf("expected injected SQLite IOERR to block completion: hits=%d res=%+v err=%v", hits, ioRes, ioErr)
			}
			if errors.Is(ioErr, ErrRetainedSourceUnverified) {
				t.Fatalf("transient IOERR must NOT be classified as ErrRetainedSourceUnverified: %v", ioErr)
			}
			if _, sErr := os.Stat(oldDBPath); sErr != nil {
				t.Fatalf("retained DB was deleted on stamp IOERR: %v", sErr)
			}
			afterIO, jErr := ReadUpgradeJournal(root)
			if jErr != nil {
				t.Fatal(jErr)
			}
			cIO, _ := afterIO.FindCopy(oldID)
			if cIO.BlockedSignature != "" || afterIO.AllPendingCopiesBlockedUnchanged(root, targetID) {
				t.Fatalf("transient stamp IOERR cached BlockedSignature=%q unchanged=%t", cIO.BlockedSignature, afterIO.AllPendingCopiesBlockedUnchanged(root, targetID))
			}

			// Once IOERR clears, retry succeeds without modifying the database!
			okClean, fErr := s.cleanUpgradeCopiesForForget(ctx)
			if fErr != nil || !okClean {
				t.Fatalf("cleanup after stamp IOERR cleared failed: cleaned=%t err=%v", okClean, fErr)
			}
			if _, sErr := os.Stat(oldDir); !errors.Is(sErr, os.ErrNotExist) {
				t.Fatalf("expected retained source removed after retry, got %v", sErr)
			}
		})
	}

	for _, hotJournal := range []bool{false, true} {
		for _, matchStmt := range []string{"sqlite_master", "PRAGMA table_info"} {
			modeName := "main"
			if hotJournal {
				modeName = "probe"
			}
			t.Run("shape-ioerr-"+modeName+"-"+strings.ReplaceAll(matchStmt, " ", "_"), func(t *testing.T) {
				if err := os.MkdirAll(oldDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				dbShape, err := sql.Open("sqlite", oldDBPath)
				if err != nil {
					t.Fatal(err)
				}
				dbShape.SetMaxOpenConns(1)
				if _, err := dbShape.Exec("PRAGMA journal_mode=DELETE; UPDATE storage_migration SET id=?, activated=1;", oldID); err != nil {
					_ = dbShape.Close()
					t.Fatal(err)
				}
				if hotJournal {
					if _, err := dbShape.Exec("PRAGMA cache_size=1; BEGIN IMMEDIATE; CREATE TABLE hot_tmp(k TEXT); INSERT INTO hot_tmp SELECT hex(zeroblob(8192)) FROM (WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<12) SELECT x FROM c);"); err != nil {
						_ = dbShape.Close()
						t.Fatal(err)
					}
					hm, mErr := os.ReadFile(oldDBPath)
					hj, jErr := os.ReadFile(oldDBPath + "-journal")
					_, _ = dbShape.Exec("ROLLBACK")
					_ = dbShape.Close()
					if mErr != nil || jErr != nil || len(hj) == 0 {
						t.Fatalf("failed to build hot journal fixture: %v %v", mErr, jErr)
					}
					if err := os.WriteFile(oldDBPath, hm, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(oldDBPath+"-journal", hj, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					_ = dbShape.Close()
				}
				if err := WriteUpgradeJournal(root, j); err != nil {
					t.Fatal(err)
				}

				faultDB := sql.OpenDB(testInjectedSQLiteIOErrConnector{})
				defer faultDB.Close()
				hits := 0
				testInspectShapeQueryerHook = func(q queryer) queryer {
					return testStampFaultQueryer{queryer: q, fault: faultDB, match: matchStmt, hits: &hits}
				}
				ioRes, ioErr := s.CommitUpgradeJournal(ctx)
				testInspectShapeQueryerHook = nil

				var injected testInjectedSQLiteIOErr
				if hits == 0 || !errors.As(ioErr, &injected) || ioRes.Finalized {
					t.Fatalf("expected injected shape SQLite IOERR to block completion: hits=%d res=%+v err=%v", hits, ioRes, ioErr)
				}
				if errors.Is(ioErr, ErrRetainedSourceUnverified) {
					t.Fatalf("transient shape IOERR must NOT be classified as ErrRetainedSourceUnverified: %v", ioErr)
				}
				afterIO, jErr := ReadUpgradeJournal(root)
				if jErr != nil {
					t.Fatal(jErr)
				}
				cIO, _ := afterIO.FindCopy(oldID)
				if cIO.BlockedSignature != "" || afterIO.AllPendingCopiesBlockedUnchanged(root, targetID) {
					t.Fatalf("transient shape IOERR cached BlockedSignature=%q unchanged=%t", cIO.BlockedSignature, afterIO.AllPendingCopiesBlockedUnchanged(root, targetID))
				}

				okClean, fErr := s.cleanUpgradeCopiesForForget(ctx)
				if fErr != nil || !okClean {
					t.Fatalf("cleanup after shape IOERR cleared failed: cleaned=%t err=%v", okClean, fErr)
				}
				if _, sErr := os.Stat(oldDir); !errors.Is(sErr, os.ErrNotExist) {
					t.Fatalf("expected retained source removed after shape IOERR retry, got %v", sErr)
				}
			})
		}
	}

	// Subcase E: Ownward-owned snapshots/ subdirectory (empty or <48-hex>.sqlite) is allowed,
	// whereas unknown files inside snapshots/ are refused with BlockedSignature and auto-recover once removed!
	t.Run("snapshots-subdir-ownership-guard", func(t *testing.T) {
		snapDir := filepath.Join(oldDir, "snapshots")
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(oldDBPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		db5, err := sql.Open("sqlite", oldDBPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db5.Exec("UPDATE storage_migration SET id=?, activated=1; PRAGMA wal_checkpoint(TRUNCATE);", oldID); err != nil {
			_ = db5.Close()
			t.Fatal(err)
		}
		_ = db5.Close()
		alienSnapFile := filepath.Join(snapDir, "alien-note.txt")
		if err := os.WriteFile(alienSnapFile, []byte("do-not-delete"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := WriteUpgradeJournal(root, j); err != nil {
			t.Fatal(err)
		}
		refRes, refErr := s.CommitUpgradeJournal(ctx)
		if !errors.Is(refErr, ErrRetainedSourceUnverified) || refRes.Finalized {
			t.Fatalf("expected alien file in snapshots/ to be refused, got res=%+v err=%v", refRes, refErr)
		}
		// Remove alien file and leave a valid <48-hex>.sqlite snapshot file -> signature changes and auto-cleanup succeeds!
		if err := os.Remove(alienSnapFile); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(snapDir, strings.Repeat("e", 48)+".sqlite"), []byte("temp"), 0o600); err != nil {
			t.Fatal(err)
		}
		autoRes, autoErr := s.ResumeAutoCommitUpgradeJournal(ctx)
		if autoErr != nil || !autoRes.Finalized {
			t.Fatalf("expected valid snapshots/ dir to clean and finalize on auto-resume, got res=%+v err=%v", autoRes, autoErr)
		}
		if _, sErr := os.Stat(oldDir); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("expected oldDir with snapshots/ removed, got %v", sErr)
		}
	})
}

type testInjectedSQLiteIOErr struct{}

func (testInjectedSQLiteIOErr) Error() string { return "injected sqlite read ioerr" }
func (testInjectedSQLiteIOErr) Code() int     { return 10 }

type testInjectedSQLiteIOErrConnector struct{}

func (testInjectedSQLiteIOErrConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, testInjectedSQLiteIOErr{}
}
func (testInjectedSQLiteIOErrConnector) Driver() driver.Driver { return nil }

type testStampFaultQueryer struct {
	queryer
	fault *sql.DB
	match string
	hits  *int
}

func (q testStampFaultQueryer) QueryRowContext(ctx context.Context, stmt string, args ...any) *sql.Row {
	if strings.Contains(stmt, q.match) {
		*q.hits++
		return q.fault.QueryRowContext(ctx, stmt, args...)
	}
	return q.queryer.QueryRowContext(ctx, stmt, args...)
}

func (q testStampFaultQueryer) QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error) {
	if strings.Contains(stmt, q.match) {
		*q.hits++
		return q.fault.QueryContext(ctx, stmt, args...)
	}
	return q.queryer.QueryContext(ctx, stmt, args...)
}
