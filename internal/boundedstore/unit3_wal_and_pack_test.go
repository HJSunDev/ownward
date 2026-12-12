package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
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

func TestUnit3PurgeTruncateRetryAfterBlockingReader(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()
	s.leaseObservationReadyAt = time.Time{}
	if err := s.PublishAccess(ctx, AccessHeader{System: "sys-fgt", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		t.Fatal(err)
	}
	mgmtCtx, err := s.BeginAccess(contract.WithInformationSystem(ctx, "sys-fgt"), "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, s, domain.Information{ID: "secret-1", Revision: 1, Content: "must erase completely"})
	drainTest(t, s)

	// Hold an external SQLite read snapshot so TRUNCATE checkpoint in finishPurge initially returns !ok!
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

	purgeRec, err := s.Purge(mgmtCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "secret-1", ExpectedRevision: 1}},
	})
	if err != nil {
		_ = extTx.Rollback()
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.readerMu.Lock()
		fp := s.purgeRetryPending
		s.readerMu.Unlock()
		if fp {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	s.readerMu.Lock()
	armed := s.purgeRetryPending
	s.readerMu.Unlock()
	if !armed {
		_ = extTx.Rollback()
		t.Fatal("expected purgeRetryPending=true while external reader blocked finishPurge TRUNCATE")
	}

	// Release external reader with ZERO new calls: background retry MUST complete purge!
	_ = extTx.Rollback()
	deadline = time.Now().Add(3 * time.Second)
	var finalState string
	for time.Now().Before(deadline) {
		freshCtx, aErr := s.BeginAccess(contract.WithInformationSystem(ctx, "sys-fgt"), "", contract.ReadPermission)
		if aErr == nil {
			stRec, sErr := s.Purge(freshCtx, contract.PurgeRequest{
				Action:      contract.PurgeActionStatus,
				OperationID: purgeRec.OperationID,
			})
			if sErr == nil && stRec.State == "completed" {
				finalState = stRec.State
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalState != "completed" {
		t.Fatalf("expected purge state='completed' after reader release, got %q", finalState)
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

func TestTailPackInterleaving(t *testing.T) {
	for _, scenario := range []string{"retired", "arrival", "write-failure", "cleanup-failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			s := retrievalStore(t)
			stopMaintenance(s)
			gen, err := s.InitializeGeneration(ctx, "tail")
			if err != nil {
				t.Fatal(err)
			}
			add := func(id string, seed int) {
				putRetrievalAsset(t, s, domain.Information{ID: id, Revision: 1, Content: "tail " + id})
				stageAndPublishTestVector(t, ctx, s, gen, "tail", id, 1, seed)
			}
			add("a", 1)
			add("b", 2)
			if err = s.PackAllVectors(ctx); err != nil {
				t.Fatal(err)
			}
			var change string
			switch scenario {
			case "retired", "cleanup-failure":
				stageAndPublishTestVector(t, ctx, s, gen, "tail", "a", 1, 3)
				// 更新使 a 的旧组织退役，模拟回收在读完旧块之后救援 b 并退役旧块。
				change = `INSERT OR IGNORE INTO vector_delta SELECT id,'tail' FROM organizations WHERE asset='b' AND state='active';
      INSERT OR IGNORE INTO derived_reclaim SELECT 'vector_block',CAST(id AS TEXT),'test' FROM vector_blocks WHERE state='active';
      UPDATE vector_blocks SET state='retired' WHERE state='active';`
			case "arrival":
				add("c", 3)
				add("d", 4)
				// 此批只看到 c，准备发布时 d 才进入增量。全库待处理计数仍为一。
				if _, err = s.writer.ExecContext(ctx, "DELETE FROM vector_delta WHERE organization IN (SELECT id FROM organizations WHERE asset='d')"); err != nil {
					t.Fatal(err)
				}
				change = `INSERT INTO vector_delta SELECT id,'tail' FROM organizations WHERE asset='d' AND state='active';`
			case "write-failure":
				add("c", 3)
				change = `SELECT RAISE(ABORT,'injected write failure');`
			}
			// 只在第一次选块与激活之间插入，重选时不再干预。
			if _, err = s.writer.ExecContext(ctx, "CREATE TEMP TRIGGER interleave AFTER INSERT ON vector_blocks WHEN NEW.id=2 BEGIN "+change+" END"); err != nil {
				t.Fatal(err)
			}
			if scenario == "cleanup-failure" {
				if _, err = s.writer.ExecContext(ctx, "CREATE TEMP TRIGGER refuseCleanup BEFORE INSERT ON derived_reclaim WHEN NEW.reason='aborted' BEGIN SELECT RAISE(ABORT,'injected cleanup failure'); END"); err != nil {
					t.Fatal(err)
				}
			}
			err = s.PackAllVectors(ctx)
			if scenario == "cleanup-failure" {
				if err == nil || !strings.Contains(err.Error(), "injected cleanup failure") {
					t.Fatalf("lost cleanup error: %v", err)
				}
				return
			}
			if scenario == "write-failure" {
				if err == nil || !strings.Contains(err.Error(), "injected write failure") {
					t.Fatalf("lost failure: %v", err)
				}
				if countTest(t, s, "SELECT count(*) FROM vector_delta") != 1 {
					t.Fatal("lost delta after failure")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if n := countTest(t, s, `SELECT count(*) FROM organizations o WHERE o.state='active' AND NOT EXISTS(SELECT 1 FROM vector_delta WHERE organization=o.id)
     AND NOT EXISTS(SELECT 1 FROM vector_members m JOIN vector_blocks b ON b.id=m.block WHERE b.state='active' AND m.organization=o.id)`); n != 0 {
				t.Fatal("unreachable vectors", n)
			}
			if err = s.PackAllVectors(ctx); err != nil {
				t.Fatal(err)
			}
			drainTest(t, s)
			if countTest(t, s, "SELECT count(*) FROM vector_delta") != 0 || countTest(t, s, "SELECT count(*) FROM vector_blocks WHERE state!='active'") != 0 {
				t.Fatal("tail not drained")
			}
		})
	}
}
