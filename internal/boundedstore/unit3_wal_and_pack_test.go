package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func stageAndPublishTestVector(t *testing.T, ctx context.Context, s *Store, gen, space, assetID string, rev uint64, seed int) OrganizationVersion {
	t.Helper()
	rec := derived.Record{
		Schema:         CurrentDerivedSchema,
		AssetID:        assetID,
		AssetRevision:  rev,
		SourceEpoch:    rev,
		GeneratedAt:    time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
		Provider:       "test-vec",
		Status:         "pending",
		InputsKnown:    true,
		EmbeddingSpace: space,
		Embedding:      deterministicTestVec(seed),
		Analysis:       semantics.Analysis{Summary: assetID},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.StageOrganization(ctx, gen, StringSource(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestUnit3WALPassiveNoReadStormAndEmptyMaintainNoRedirty(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()

	// Grow physical .sqlite-wal into [walPassive (8 MiB), walOrdinary (24 MiB)) ~ 13 MiB.
	if err := s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "CREATE TABLE wal_passive_probe(id INTEGER PRIMARY KEY, body BLOB)")
		return e
	}); err != nil {
		t.Fatal(err)
	}
	blob512k := bytes.Repeat([]byte("p"), 512*1024)
	for i := 0; i < 25; i++ {
		if err := s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "INSERT INTO wal_passive_probe(body) VALUES(?)", blob512k)
			return e
		}); err != nil {
			t.Fatal(err)
		}
	}
	putRetrievalAsset(t, s, domain.Information{ID: "wal-read-target", Revision: 1, Content: "WAL passive non-storm verification text"})
	drainTest(t, s)
	time.Sleep(120 * time.Millisecond)

	walSz := s.walBytes()
	if walSz < walPassive || walSz+walTransactionReserve >= walOrdinary {
		t.Fatalf("expected physical WAL in [8 MiB, 22 MiB), got %d bytes", walSz)
	}

	// Empty Maintain pass MUST NOT re-dirty walNeedsPassive!
	more, err := s.Maintain(ctx)
	if err != nil || more {
		t.Fatalf("expected clean empty Maintain pass, got more=%v err=%v", more, err)
	}
	s.writeMu.Lock()
	needsAfterEmpty := s.walNeedsPassive
	s.writeMu.Unlock()
	if needsAfterEmpty {
		t.Fatal("empty Maintain pass falsely re-dirtied walNeedsPassive!")
	}

	runsBefore := s.maintainRunCount.Load()
	for i := 0; i < 100; i++ {
		if _, err := s.ReadAssetMeta(ctx, "wal-read-target", 0); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(150 * time.Millisecond)
	runsAfter := s.maintainRunCount.Load()
	if runsAfter != runsBefore {
		t.Fatalf("continuous reads on checkpointed %d-byte WAL triggered %d spurious Maintain runs!", walSz, runsAfter-runsBefore)
	}
}

func TestUnit3WALBlockedReaderAndExternalReaderRetryConvergence(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()
	putRetrievalAsset(t, s, domain.Information{ID: "r1", Revision: 1, Content: "pinned reader test"})
	drainTest(t, s)

	// 1. Internal pinned reader blocks PASSIVE checkpoint, short reads run concurrently,
	// then pinned reader exits with ZERO subsequent requests -> walRetryPending must clear!
	c, releasePinned, err := s.reader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pinTx, err := c.BeginTx(ctx, nil)
	if err != nil {
		releasePinned()
		t.Fatal(err)
	}
	var dummy int
	if err := pinTx.QueryRowContext(ctx, "SELECT count(*) FROM assets").Scan(&dummy); err != nil {
		_ = pinTx.Rollback()
		releasePinned()
		t.Fatal(err)
	}

	if err := s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "CREATE TABLE wal_pin_probe(body BLOB)")
		return e
	}); err != nil {
		_ = pinTx.Rollback()
		releasePinned()
		t.Fatal(err)
	}
	blob512k := bytes.Repeat([]byte("q"), 512*1024)
	for i := 0; i < 20; i++ {
		if err := s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "INSERT INTO wal_pin_probe VALUES(?)", blob512k)
			return e
		}); err != nil {
			_ = pinTx.Rollback()
			releasePinned()
			t.Fatal(err)
		}
	}
	if err := s.maintainWAL(ctx); err != nil {
		_ = pinTx.Rollback()
		releasePinned()
		t.Fatal(err)
	}
	s.readerMu.Lock()
	pendingWhilePinned := s.walRetryPending
	s.readerMu.Unlock()
	if !pendingWhilePinned {
		_ = pinTx.Rollback()
		releasePinned()
		t.Fatal("expected walRetryPending=true while internal snapshot pinned WAL frames")
	}

	// Short reads using the second reader slot succeed without hanging.
	for i := 0; i < 8; i++ {
		if _, err := s.ReadAssetMeta(ctx, "r1", 0); err != nil {
			_ = pinTx.Rollback()
			releasePinned()
			t.Fatal(err)
		}
	}

	// Release pinned internal reader and make ZERO further requests: background WAL retry must converge!
	_ = pinTx.Rollback()
	releasePinned()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.readerMu.Lock()
		pend := s.walRetryPending
		s.readerMu.Unlock()
		if !pend {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	s.readerMu.Lock()
	stillPending := s.walRetryPending
	s.readerMu.Unlock()
	if stillPending {
		t.Fatal("walRetryPending did not converge after internal pinned reader exited")
	}

	// 2. External SQLite reader (separate sql.Open connection) pins WAL, then closes with ZERO new requests!
	extDB, err := sql.Open("sqlite", filepath.ToSlash(s.path))
	if err != nil {
		t.Fatal(err)
	}
	defer extDB.Close()
	extConn, err := extDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer extConn.Close()
	extTx, err := extConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := extTx.QueryRowContext(ctx, "SELECT count(*) FROM assets").Scan(&dummy); err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "INSERT INTO wal_pin_probe VALUES(?)", blob512k)
			return e
		}); err != nil {
			_ = extTx.Rollback()
			t.Fatal(err)
		}
	}
	if err := s.maintainWAL(ctx); err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}
	_ = extTx.Rollback()

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.readerMu.Lock()
		pend := s.walRetryPending
		s.readerMu.Unlock()
		if !pend {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.readerMu.Lock()
	stillExtPending := s.walRetryPending
	s.readerMu.Unlock()
	if stillExtPending {
		t.Fatal("walRetryPending did not converge via bounded backoff after external SQLite reader exited")
	}
}

func TestUnit3ForgetTruncateRetryAfterBlockingReader(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()
	if err := s.PublishAccess(ctx, AccessHeader{System: "sys-fgt", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		t.Fatal(err)
	}
	mgmtCtx, err := s.BeginAccess(contract.WithInformationSystem(ctx, "sys-fgt"), "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, s, domain.Information{ID: "secret-1", Revision: 1, Content: "must erase completely"})
	drainTest(t, s)

	// Hold an external SQLite read snapshot so TRUNCATE checkpoint in finishForget initially returns !ok!
	extDB, err := sql.Open("sqlite", filepath.ToSlash(s.path))
	if err != nil {
		t.Fatal(err)
	}
	defer extDB.Close()
	extTx, err := extDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := extTx.QueryRowContext(ctx, "SELECT count(*) FROM assets").Scan(&cnt); err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}

	if err := s.StageForget(mgmtCtx, "op-trunc-retry", []ForgetTarget{{ID: "secret-1", Revision: 1}}); err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}
	if err := s.CommitForget(mgmtCtx, "op-trunc-retry"); err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.readerMu.Lock()
		fp := s.forgetTruncatePending
		s.readerMu.Unlock()
		if fp {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	s.readerMu.Lock()
	armed := s.forgetTruncatePending
	s.readerMu.Unlock()
	if !armed {
		_ = extTx.Rollback()
		t.Fatal("expected forgetTruncatePending=true while external reader blocked finishForget TRUNCATE")
	}

	// Release external reader with ZERO new calls: background retry MUST complete forget!
	_ = extTx.Rollback()
	deadline = time.Now().Add(3 * time.Second)
	var finalState string
	for time.Now().Before(deadline) {
		freshMgmtCtx, aErr := s.BeginAccess(contract.WithInformationSystem(ctx, "sys-fgt"), "", contract.ManagePermission)
		if aErr == nil {
			st, sErr := s.ForgetState(freshMgmtCtx, "op-trunc-retry")
			if sErr == nil && st == "complete" {
				finalState = st
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalState != "complete" {
		t.Fatalf("expected forget state='complete' after reader release, got %q", finalState)
	}
}

func TestUnit3VectorPackDepletionEpochAndExact25PercentBoundary(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	genA, err := s.InitializeGeneration(ctx, "space-A")
	if err != nil {
		t.Fatal(err)
	}

	// Seed 4 items and pack into a 4-member active block in space-A.
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("base-%d", i)
		putRetrievalAsset(t, s, domain.Information{ID: id, Revision: 1, Content: fmt.Sprintf("base item %d", i)})
		stageAndPublishTestVector(t, ctx, s, genA, "space-A", id, 1, i)
	}
	if err := s.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)

	// Establish clean baseline scan on space-A.
	if _, _, err := s.isVectorSpacePackEligible(ctx, "space-A"); err != nil {
		t.Fatal(err)
	}
	scansBeforeAppend := s.vecDepleteScanCount.Load()

	// 1. Pure append of 200 new items (< 256 threshold) MUST perform ZERO depletion member scans!
	for i := 1; i <= 200; i++ {
		id := fmt.Sprintf("append-%03d", i)
		putRetrievalAsset(t, s, domain.Information{ID: id, Revision: 1, Content: fmt.Sprintf("append item %d", i)})
		stageAndPublishTestVector(t, ctx, s, genA, "space-A", id, 1, 100+i)
	}
	drainTest(t, s)
	scansAfter200 := s.vecDepleteScanCount.Load()
	if scansAfter200 != scansBeforeAppend {
		t.Fatalf("expected 0 depletion scans during 200 pure appends (<256), got %d", scansAfter200-scansBeforeAppend)
	}

	// 2. Two-space isolation: dirtying state and scanning space-B MUST NOT mark space-A clean!
	s.bumpVectorDepletion()
	eligB, _, err := s.isVectorSpacePackEligible(ctx, "space-B")
	if err != nil || eligB {
		t.Fatalf("unexpected space-B eligibility: elig=%v err=%v", eligB, err)
	}
	if s.isSpaceDepletionCleanAt("space-A", s.vecDepleteSeq.Load()) {
		t.Fatal("scanning space-B falsely marked space-A clean!")
	}
	// Re-verify space-A clean before testing exact 25% boundary.
	if _, _, err := s.isVectorSpacePackEligible(ctx, "space-A"); err != nil {
		t.Fatal(err)
	}

	// 3. Exact 25% depletion boundary: update 1 of the 4 members in the 4-member block (live=3, members=4 -> 3*4 <= 4*3)!
	var oldBlockID int64
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT id FROM vector_blocks WHERE space='space-A' AND state='active' LIMIT 1").Scan(&oldBlockID)
	}); err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, s, domain.Information{ID: "base-1", Revision: 2, Content: "updated base item 1"})
	// Enqueue vector_pack via new revision vector publish (or invalidation drain).
	drainTest(t, s)
	var oldStillActive bool
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM vector_blocks WHERE id=? AND state='active')", oldBlockID).Scan(&oldStillActive)
	}); err != nil {
		t.Fatal(err)
	}
	if oldStillActive {
		t.Fatalf("exact 25%% depletion (3/4 live) failed to repack old block %d!", oldBlockID)
	}

	// 4. Crossing 255 -> 256 delta threshold triggers automatic block pack!
	// Pack everything clean first, then append 256 fresh vectors and verify Maintain packs them automatically.
	if err := s.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	for i := 1; i <= 256; i++ {
		id := fmt.Sprintf("thresh-%03d", i)
		putRetrievalAsset(t, s, domain.Information{ID: id, Revision: 1, Content: fmt.Sprintf("thresh item %d", i)})
		stageAndPublishTestVector(t, ctx, s, genA, "space-A", id, 1, 1000+i)
	}
	drainTest(t, s)
	if rem := countTest(t, s, "SELECT count(*) FROM vector_delta WHERE space='space-A'"); rem != 0 {
		t.Fatalf("expected 255->256 threshold crossing to pack vector_delta to 0, got %d remaining", rem)
	}
}

func TestUnit3PackedBlockMemberReclaimAtomicNoErrNoRows(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	gen, err := s.InitializeGeneration(ctx, "space-reclaim")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"item-1", "item-2", "item-3", "item-4", "item-5"}
	vecs := make([][]float32, len(ids))
	for i, id := range ids {
		putRetrievalAsset(t, s, domain.Information{ID: id, Revision: 1, Content: fmt.Sprintf("packed member content %s", id)})
		stageAndPublishTestVector(t, ctx, s, gen, "space-reclaim", id, 1, 50+i)
		vecs[i] = deterministicTestVec(50 + i)
	}
	packed, err := s.PackVectors(ctx, "space-reclaim", true)
	if err != nil || packed != 5 {
		t.Fatalf("expected 5 packed vectors, got packed=%d err=%v", packed, err)
	}
	drainTest(t, s)

	// Replace item-4 with a new organization version (exact scenario of B1 semantic_work -> semantic_submit),
	// retiring the old packed organization and queueing derived_reclaim('organization', oldOrgID).
	stageAndPublishTestVector(t, ctx, s, gen, "space-reclaim", "item-4", 1, 999)

	// Step Maintain one batch at a time: on EVERY intermediate step (including right when
	// derived_reclaim has kind='vector_filter' and BEFORE maintainVectors runs!),
	// VectorSearch MUST NEVER return sql.ErrNoRows and MUST keep full recall of all 5 active vectors!
	sawFilterQueued := false
	for step := 0; step < 64; step++ {
		more, mErr := s.Maintain(ctx)
		if mErr != nil {
			t.Fatalf("Maintain step %d failed: %v", step, mErr)
		}
		if countTest(t, s, "SELECT count(*) FROM derived_reclaim WHERE kind='vector_filter'") > 0 {
			sawFilterQueued = true
		}
		// Check invariant: no active vector_block may ever have missing vector_members rows.
		var badBlocks int
		if err := s.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM vector_blocks b
 WHERE b.state='active' AND (SELECT count(*) FROM vector_members m WHERE m.block=b.id)<>b.members`).Scan(&badBlocks)
		}); err != nil {
			t.Fatal(err)
		}
		if badBlocks != 0 {
			t.Fatalf("step %d: found %d active vector_blocks with missing member ordinals!", step, badBlocks)
		}
		hits, _, vErr := s.VectorSearch(ctx, gen, "space-reclaim", vecs[4], nil, 10)
		if vErr != nil {
			t.Fatalf("step %d: VectorSearch failed during staged reclaim: %v", step, vErr)
		}
		if len(hits) == 0 || hits[0].ID != "item-5" {
			t.Fatalf("step %d: expected item-5 top hit during staged reclaim, got %+v", step, hits)
		}
		if !more {
			break
		}
	}
	if !sawFilterQueued {
		t.Fatal("expected derived_reclaim(kind='vector_filter') to be durably queued during member reclaim")
	}
	if countTest(t, s, "SELECT count(*) FROM vector_blocks") != 0 || countTest(t, s, "SELECT count(*) FROM vector_filter_pages") != 0 {
		t.Fatalf("expected retired block & filter pages cleaned after drain")
	}
	if countTest(t, s, "SELECT count(*) FROM vectors") != 5 {
		t.Fatalf("expected all 5 active exact vectors preserved, got %d", countTest(t, s, "SELECT count(*) FROM vectors"))
	}
}

func sameTopicTestVec(idx int) []float32 {
	v := make([]float32, vectorDimensions)
	v[0] = 1.0
	v[1+(idx%(vectorDimensions-1))] = 0.35
	return v
}

func buildPacked6MemberV1Fixture(t *testing.T, root, storeID, space string) (dbPath string, gen string, assetIDs []string, vecs [][]float32) {
	t.Helper()
	ctx := context.Background()
	seedDir := t.TempDir()
	seedStore, err := Open(ctx, filepath.Join(seedDir, "seed.sqlite"), Options{Budget: deploymentOptions().Budget})
	if err != nil {
		t.Fatal(err)
	}
	stopMaintenance(seedStore)

	gen, err = seedStore.InitializeGeneration(ctx, space)
	if err != nil {
		t.Fatal(err)
	}
	assetIDs = make([]string, 6)
	vecs = make([][]float32, 6)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("v1-packed-%d", i+1)
		assetIDs[i] = id
		op := contract.OperationIdentity{ID: "op-" + id, System: "sys-v1-vec", Principal: "owner-v1", Generation: 1, Kind: "ownward_create", Digest: "dig-" + id}
		p, sErr := seedStore.Stage(ctx, operationKey(op), StringSource(fmt.Sprintf("v1 packed neighbor content #%d", i+1)), nil)
		if sErr != nil {
			t.Fatal(sErr)
		}
		now := time.Unix(300+int64(i), 0).UTC()
		w := AssetWrite{
			Meta:             contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindKnowledge},
			Payload:          p,
			ExpectedRevision: 0,
		}
		rec := contract.MutationReceipt{
			Operation: op,
			Results:   []contract.MutationOutcome{{Asset: contract.AssetVersion{ID: id, Revision: 1}}},
		}
		if pErr := seedStore.Publish(ctx, rec, []AssetWrite{w}); pErr != nil {
			t.Fatal(pErr)
		}
		vecs[i] = sameTopicTestVec(i)
		orgRec := derived.Record{
			Schema:         CurrentDerivedSchema,
			AssetID:        id,
			AssetRevision:  1,
			SourceEpoch:    1,
			GeneratedAt:    time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
			Provider:       "test-vec",
			Status:         "pending",
			InputsKnown:    true,
			EmbeddingSpace: space,
			Embedding:      vecs[i],
			Analysis:       semantics.Analysis{Summary: id},
		}
		rawOrg, mErr := json.Marshal(orgRec)
		if mErr != nil {
			t.Fatal(mErr)
		}
		ov, stErr := seedStore.StageOrganization(ctx, gen, StringSource(rawOrg))
		if stErr != nil {
			t.Fatal(stErr)
		}
		if pErr := seedStore.PublishOrganization(ctx, ov); pErr != nil {
			t.Fatal(pErr)
		}
	}
	packed, err := seedStore.PackVectors(ctx, space, true)
	if err != nil || packed != 6 {
		t.Fatalf("expected 6 packed vectors, got packed=%d err=%v", packed, err)
	}
	drainTest(t, seedStore)
	if got := countTest(t, seedStore, "SELECT count(*) FROM vector_blocks WHERE state='active' AND members=6"); got != 1 {
		t.Fatalf("expected 1 active 6-member block, got %d", got)
	}
	seedPath := seedStore.path
	if err := seedStore.Close(); err != nil {
		t.Fatal(err)
	}

	dbDir := filepath.Join(root, "stores", storeID)
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dbDir, "ownward.sqlite")
	if err := copyRegularFile(ctx, seedPath, dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	if _, err := db.Exec(`PRAGMA foreign_keys=OFF;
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
	if _, err := db.Exec("INSERT INTO storage_migration(id,activated) VALUES(?,1)", storeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO access_header VALUES(1,'sys-v1-vec',1,0,0,0,0)"); err != nil {
		t.Fatal(err)
	}
	csBytes, _ := json.Marshal(contract.ControlState{
		Schema:                 contract.UserControlStateSchema,
		Revision:               1,
		ActiveComposition:      "v1-comp",
		ActiveKernelGeneration: "v1-kern",
		InformationControl: &contract.InformationControlState{
			SystemID:         "sys-v1-vec",
			OwnerID:          "owner-v1",
			DeletionRevision: 0,
		},
	})
	if _, err := db.Exec("DELETE FROM authority_header; INSERT INTO authority_header VALUES(1,?)", csBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(filepath.Join(root, "assets", "manifest.json"), storagePointer{Format: ActiveMarkerFormat, ID: storeID}); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(filepath.Join(root, "storage.json"), storagePointer{Format: StorageFormatV1, ID: storeID}); err != nil {
		t.Fatal(err)
	}
	ins, err := InspectDeployment(ctx, root)
	if err != nil || !ins.StructureValid || ins.SQLiteFormat != 1 {
		t.Fatalf("constructed v1 packed fixture failed InspectDeployment: err=%v ins=%+v", err, ins)
	}
	return dbPath, gen, assetIDs, vecs
}

func TestUnit3MigrateV1PendingVectorFilterRepairNoErrNoRows(t *testing.T) {
	ctx := context.Background()
	const space = "space-v1-mig"

	t.Run("intact_block_6_6_0", func(t *testing.T) {
		root := t.TempDir()
		_, gen, assetIDs, vecs := buildPacked6MemberV1Fixture(t, root, "555555555555555555555555555555555555555555555551", space)
		if _, err := MigrateDeployment(ctx, root, MigrateOptions{Budget: deploymentOptions().Budget}); err != nil {
			t.Fatalf("MigrateDeployment(intact) failed: %v", err)
		}
		st, err := OpenDeployment(ctx, root, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if got := countTest(t, st, "SELECT count(*) FROM vector_blocks WHERE state='active' AND members=6"); got != 1 {
			t.Fatalf("expected intact 6-member active block preserved, got %d", got)
		}
		if got := countTest(t, st, "SELECT count(*) FROM vector_members"); got != 6 {
			t.Fatalf("expected 6 vector_members, got %d", got)
		}
		if got := countTest(t, st, "SELECT count(*) FROM derived_reclaim"); got != 0 {
			t.Fatalf("expected 0 derived_reclaim, got %d", got)
		}
		hits, _, err := st.VectorSearch(ctx, gen, space, vecs[0], nil, 10)
		if err != nil || len(hits) != 6 {
			t.Fatalf("intact post-migrate VectorSearch expected 6 hits, got len=%d err=%v", len(hits), err)
		}
		for _, id := range assetIDs {
			if _, err := st.ReadAssetMeta(ctx, id, 0); err != nil {
				t.Fatalf("intact asset %s unreadable: %v", id, err)
			}
		}
	})

	t.Run("legacy_partial_reclaim_deleted_ordinal0_6_5_1", func(t *testing.T) {
		root := t.TempDir()
		dbPath, gen, assetIDs, vecs := buildPacked6MemberV1Fixture(t, root, "555555555555555555555555555555555555555555555552", space)

		// Simulate exact legacy v1 partial-reclaim cutpoint: ordinal 0 org retired, vector_members deleted
		// up through ordinal 0, derived_reclaim('organization', org0) & ('vector_filter', blockID) queued,
		// while vector_blocks remains state='active' with declared members=6 and 5 remaining members!
		var retiredAsset string
		{
			raw, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			raw.SetMaxOpenConns(1)
			tx, err := raw.Begin()
			if err != nil {
				raw.Close()
				t.Fatal(err)
			}
			var blockID, org0 int64
			if err := tx.QueryRow("SELECT block, organization FROM vector_members WHERE ordinal=0 LIMIT 1").Scan(&blockID, &org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if err := tx.QueryRow("SELECT asset FROM organizations WHERE id=?", org0).Scan(&retiredAsset); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("UPDATE organizations SET state='retired' WHERE id=?", org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("DELETE FROM organization_heads WHERE organization=?", org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('organization',?,'replaced'),('vector_filter',?,'member_retired')", formatIntID(org0), formatIntID(blockID)); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			for _, tbl := range []string{"organization_chunks", "graph_links", "graph_units", "graph_names", "graph_explicit", "organization_contexts", "organization_headers", "vector_members"} {
				if _, err := tx.Exec("DELETE FROM "+tbl+" WHERE organization=?", org0); err != nil {
					_ = tx.Rollback()
					raw.Close()
					t.Fatal(err)
				}
			}
			var declMembers, actualMembers, filterTasks int
			if err := tx.QueryRow("SELECT members FROM vector_blocks WHERE id=? AND state='active'", blockID).Scan(&declMembers); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if err := tx.QueryRow("SELECT count(*) FROM vector_members WHERE block=?", blockID).Scan(&actualMembers); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if err := tx.QueryRow("SELECT count(*) FROM derived_reclaim WHERE kind='vector_filter'").Scan(&filterTasks); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if declMembers != 6 || actualMembers != 5 || filterTasks != 1 {
				_ = tx.Rollback()
				raw.Close()
				t.Fatalf("pre-migration fixture mismatch: want 6/5/1 got %d/%d/%d", declMembers, actualMembers, filterTasks)
			}
			if err := tx.Commit(); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			_, _ = raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			_ = raw.Close()
		}

		if _, err := MigrateDeployment(ctx, root, MigrateOptions{Budget: deploymentOptions().Budget}); err != nil {
			t.Fatalf("MigrateDeployment(6/5/1) failed: %v", err)
		}

		// Verify immediate non-degraded search + ledger consistency on first open and on reopen!
		for pass := 1; pass <= 2; pass++ {
			st, err := OpenDeployment(ctx, root, deploymentOptions())
			if err != nil {
				t.Fatalf("pass %d OpenDeployment failed: %v", pass, err)
			}
			stopMaintenance(st)
			if got := countTest(t, st, "SELECT count(*) FROM vector_blocks"); got != 0 {
				st.Close()
				t.Fatalf("pass %d expected damaged block cleaned (0 vector_blocks), got %d", pass, got)
			}
			if got := countTest(t, st, "SELECT count(*) FROM vector_filter_pages"); got != 0 {
				st.Close()
				t.Fatalf("pass %d expected old filter pages cleaned (0), got %d", pass, got)
			}
			if got := countTest(t, st, "SELECT count(*) FROM vector_members"); got != 0 {
				st.Close()
				t.Fatalf("pass %d expected 0 vector_members, got %d", pass, got)
			}
			if got := countTest(t, st, "SELECT count(*) FROM derived_reclaim"); got != 0 {
				st.Close()
				t.Fatalf("pass %d expected 0 pending derived_reclaim tasks, got %d", pass, got)
			}
			if got := countTest(t, st, "SELECT count(*) FROM vector_delta WHERE space=?", space); got != 5 {
				st.Close()
				t.Fatalf("pass %d expected 5 rescued active neighbors in vector_delta, got %d", pass, got)
			}
			queryVec := vecs[pass]
			hits, _, err := st.VectorSearch(ctx, gen, space, queryVec, nil, 20)
			if err != nil {
				st.Close()
				t.Fatalf("pass %d VectorSearch failed after migration: %v", pass, err)
			}
			if len(hits) != 5 {
				st.Close()
				t.Fatalf("pass %d expected all 5 surviving neighbors recalled, got %d (%+v)", pass, len(hits), hits)
			}
			for _, h := range hits {
				if h.ID == retiredAsset {
					st.Close()
					t.Fatalf("pass %d recalled retired org asset %s unexpectedly", pass, retiredAsset)
				}
			}
			for _, id := range assetIDs {
				if _, err := st.ReadAssetMeta(ctx, id, 0); err != nil {
					st.Close()
					t.Fatalf("pass %d asset %s unreadable after migration: %v", pass, id, err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("neighbor_covered_by_second_healthy_block_not_duplicated", func(t *testing.T) {
		root := t.TempDir()
		dbPath, gen, _, vecs := buildPacked6MemberV1Fixture(t, root, "555555555555555555555555555555555555555555555553", space)
		{
			raw, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			raw.SetMaxOpenConns(1)
			tx, err := raw.Begin()
			if err != nil {
				raw.Close()
				t.Fatal(err)
			}
			var org0, org1 int64
			if err := tx.QueryRow("SELECT organization FROM vector_members WHERE block=1 AND ordinal=0").Scan(&org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if err := tx.QueryRow("SELECT organization FROM vector_members WHERE block=1 AND ordinal=1").Scan(&org1); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			// Create a healthy 1-member active block #2 covering org1, while block #1 has ordinal 0 removed + vector_filter queued.
			if _, err := tx.Exec(`INSERT INTO vector_blocks(id,space,dimensions,state,header,digest,members)
 SELECT 2,space,dimensions,'active',header,digest,1 FROM vector_blocks WHERE id=1`); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT INTO vector_members(block,ordinal,organization) VALUES(2,0,?)", org1); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("UPDATE organizations SET state='retired' WHERE id=?", org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("DELETE FROM organization_heads WHERE organization=?", org0); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("DELETE FROM vector_members WHERE block=1 AND ordinal=0"); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('organization',?,'replaced'),('vector_filter','1','member_retired')", formatIntID(org0)); err != nil {
				_ = tx.Rollback()
				raw.Close()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			_, _ = raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			_ = raw.Close()
		}

		if _, err := MigrateDeployment(ctx, root, MigrateOptions{Budget: deploymentOptions().Budget}); err != nil {
			t.Fatalf("MigrateDeployment(covered neighbor) failed: %v", err)
		}
		st, err := OpenDeployment(ctx, root, deploymentOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		// org1 is covered by healthy active block #2 -> only the other 4 surviving neighbors go to vector_delta!
		if got := countTest(t, st, "SELECT count(*) FROM vector_delta WHERE space=?", space); got != 4 {
			t.Fatalf("expected 4 uncovered neighbors in vector_delta (org1 covered by block 2), got %d", got)
		}
		if got := countTest(t, st, "SELECT count(*) FROM vector_blocks WHERE id=2 AND state='active'"); got != 1 {
			t.Fatalf("expected healthy block 2 preserved active, got %d", got)
		}
		hits, _, err := st.VectorSearch(ctx, gen, space, vecs[2], nil, 20)
		if err != nil || len(hits) != 5 {
			t.Fatalf("expected 5 total hits (1 in block 2 + 4 in delta), got len=%d err=%v", len(hits), err)
		}
	})
}
