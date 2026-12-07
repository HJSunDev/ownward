package boundedstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/semanticstream"
)

func readStreamText(t *testing.T, ctx context.Context, txt semanticstream.Text) string {
	t.Helper()
	rc, err := txt.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return string(b)
	}
	return s
}

func TestV7CompactEncodingAndCrossChunkGraphText(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	gen, err := s.InitializeGeneration(ctx, "space-v7")
	if err != nil {
		t.Fatal(err)
	}

	// Build > 72 KiB multi-byte UTF-8 source content so analysis.organization crosses the 64 KiB chunk boundary.
	var contentBuilder strings.Builder
	for i := 0; i < 650; i++ {
		fmt.Fprintf(&contentBuilder, "段落 %04d 🚀 中文多字节存储架构与跨块字符边界验证：确保图谱证据单元与关系说明在 64KiB 分块切口处零截断、零偏移漂移。\n", i)
	}
	anchor1 := "核心锚点一 🧩：紧凑行标识与位平面无损压缩保持 100% 召回率与逐位一致。"
	anchor2 := "核心锚点二 🔬：跨块多字节 UTF-8 偏移在拆表后直接相对子树零基准寻址。"
	contentBuilder.WriteString(anchor1 + "\n" + anchor2 + "\n")
	largeContent := contentBuilder.String()

	putRetrievalAsset(t, s, domain.Information{ID: "asset-large", Revision: 1, Kind: domain.KindKnowledge, Content: largeContent})
	putRetrievalAsset(t, s, domain.Information{ID: "asset-empty-vec", Revision: 1, Kind: domain.KindKnowledge, Content: "待计算向量的资料正文"})
	putRetrievalAsset(t, s, domain.Information{ID: "asset-incomp", Revision: 1, Kind: domain.KindKnowledge, Content: "不可压缩高熵向量资料"})

	// Construct > 90 KiB organization subtree (<= 128 units) with multi-byte statement & grounded link meaning spanning chunk 0 -> chunk 1.
	var bigUnits []semantics.SemanticUnit
	lines := strings.Split(largeContent, "\n")
	for i := 0; i < 90; i++ {
		bigUnits = append(bigUnits, semantics.SemanticUnit{
			ID:        fmt.Sprintf("u-%03d", i),
			Statement: strings.Repeat("详细推理陈述与多字节符号验证🔍", 24) + fmt.Sprintf(" [%03d]", i),
			Selector:  domain.TextSelector{Exact: lines[i]},
		})
	}
	bigUnits = append(bigUnits,
		semantics.SemanticUnit{
			ID:        "u-anchor-1",
			Statement: strings.Repeat("跨分块边界超长单元说明🎯", 40),
			Selector:  domain.TextSelector{Exact: anchor1},
			Mentions: []semantics.Mention{
				{ID: "m-anchor-1", Name: "紧凑行标识", Role: "mechanism", Selector: domain.TextSelector{Exact: "紧凑行标识"}},
			},
		},
		semantics.SemanticUnit{
			ID:        "u-anchor-2",
			Statement: "目标锚点陈述",
			Selector:  domain.TextSelector{Exact: anchor2},
		},
	)
	orgVal, err := semantics.NormalizeOrganization(
		domain.Information{ID: "asset-large", Revision: 1, Content: largeContent},
		&semantics.Organization{
			Schema: semantics.OrganizationSchema,
			Units:  bigUnits,
			Links: []semantics.GroundedLink{
				{
					Type:    "supports",
					Meaning: strings.Repeat("跨 64KiB 边界的有据关系语义解释🌉——验证 OwnerMeaning 分页与 WriteGraphMeaning 完整还原。", 35),
					Source:  semantics.GraphEndpoint{AssetID: "asset-large", Revision: 1, UnitID: "u-anchor-1"},
					Target:  semantics.GraphEndpoint{AssetID: "asset-large", Revision: 1, UnitID: "u-anchor-2"},
				},
			},
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	vecLarge := deterministicTestVec(101)
	recLarge := derived.Record{
		Schema:         CurrentDerivedSchema,
		AssetID:        "asset-large",
		AssetRevision:  1,
		SourceEpoch:    1,
		GeneratedAt:    time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC),
		Provider:       "test-provider",
		Status:         "ready",
		InputsKnown:    true,
		InputAssets:    []semantics.CandidateReference{{ID: "asset-empty-vec", Revision: 1, SourceEpoch: 1}},
		EmbeddingSpace: "space-v7",
		Embedding:      vecLarge,
		Analysis: semantics.Analysis{
			Summary:      "超长多字节组织记录摘要",
			Cues:         []semantics.Cue{{Text: "紧凑行标识", Kind: "keyword"}},
			Topics:       []string{"sqlite-v7", "storage"},
			Contexts:     []semantics.InferredContext{{Key: "os", Value: "windows", Confidence: 1, Evidence: "test"}},
			Relations:    []semantics.Relation{{Type: "related_to", TargetID: "asset-empty-vec", TargetRevision: 1, Confidence: 0.9, Evidence: "ungrounded"}},
			Organization: orgVal,
		},
	}
	rawLargeJSON, err := json.Marshal(recLarge)
	if err != nil {
		t.Fatal(err)
	}
	vLarge, err := s.StageOrganization(ctx, gen, StringSource(string(rawLargeJSON)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, vLarge); err != nil {
		t.Fatal(err)
	}

	// Verify > 1 chunk in organization_chunks for asset-large.
	if chunks := countTest(t, s, "SELECT count(*) FROM organization_chunks WHERE organization=?", vLarge.ID); chunks < 2 {
		t.Fatalf("expected multi-chunk (>64KiB) organization subtree, got %d chunks", chunks)
	}

	// Stage & publish empty-vector record with explicit non-empty embedding_space and null organization.
	recEmpty := derived.Record{
		Schema:         CurrentDerivedSchema,
		AssetID:        "asset-empty-vec",
		AssetRevision:  1,
		GeneratedAt:    time.Date(2026, 11, 21, 10, 1, 0, 0, time.UTC),
		Provider:       "test-provider",
		Status:         "pending",
		EmbeddingSpace: "explicit-pending-space",
		Analysis:       semantics.Analysis{Summary: "无向量无组织子树记录"},
	}
	rawEmptyJSON, _ := json.Marshal(recEmpty)
	vEmpty, err := s.StageOrganization(ctx, gen, StringSource(string(rawEmptyJSON)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, vEmpty); err != nil {
		t.Fatal(err)
	}
	if chunks := countTest(t, s, "SELECT count(*) FROM organization_chunks WHERE organization=?", vEmpty.ID); chunks != 0 {
		t.Fatalf("expected 0 organization_chunks when organization==null, got %d", chunks)
	}
	hdrEmpty, err := s.RecordHeader(ctx, vEmpty)
	if err != nil {
		t.Fatal(err)
	}
	if hdrEmpty.EmbeddingSpace != "explicit-pending-space" || hdrEmpty.Analysis.Organization != nil {
		t.Fatalf("empty-vector header mismatch: %+v", hdrEmpty)
	}

	// Stage & publish incompressible high-entropy float32 vector (hits 2048-byte raw fallback!).
	incompVec := make([]float32, vectorDimensions)
	for i := range incompVec {
		sum := sha256.Sum256([]byte(fmt.Sprintf("high-entropy-%d", i)))
		bits := binary.LittleEndian.Uint32(sum[:4])
		bits = (bits & 0x807fffff) | 0x3f000000
		incompVec[i] = math.Float32frombits(bits)
	}
	recIncomp := derived.Record{
		Schema:         CurrentDerivedSchema,
		AssetID:        "asset-incomp",
		AssetRevision:  1,
		GeneratedAt:    time.Date(2026, 11, 21, 10, 2, 0, 0, time.UTC),
		Provider:       "test-provider",
		Status:         "ready",
		EmbeddingSpace: "space-v7",
		Embedding:      incompVec,
		Analysis:       semantics.Analysis{Summary: "高熵向量"},
	}
	rawIncompJSON, _ := json.Marshal(recIncomp)
	vIncomp, err := s.StageOrganization(ctx, gen, StringSource(string(rawIncompJSON)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishOrganization(ctx, vIncomp); err != nil {
		t.Fatal(err)
	}

	// Verify bit-exact RawEmbedding round-trip on BOTH compressed and raw-fallback vectors.
	gotLargeVec, err := s.RawEmbedding(ctx, vLarge)
	if err != nil || len(gotLargeVec) != vectorDimensions {
		t.Fatalf("RawEmbedding large failed: %v", err)
	}
	for i := range vecLarge {
		if math.Float32bits(gotLargeVec[i]) != math.Float32bits(vecLarge[i]) {
			t.Fatalf("compressed vector bit drift at dim %d", i)
		}
	}
	gotIncompVec, err := s.RawEmbedding(ctx, vIncomp)
	if err != nil || len(gotIncompVec) != vectorDimensions {
		t.Fatalf("RawEmbedding incomp failed: %v", err)
	}
	for i := range incompVec {
		if math.Float32bits(gotIncompVec[i]) != math.Float32bits(incompVec[i]) {
			t.Fatalf("raw-fallback vector bit drift at dim %d", i)
		}
	}

	// Verify OpenOrganization full streamed JSON reassembly parses cleanly back to derived.Record!
	rc, err := s.OpenOrganization(ctx, vLarge)
	if err != nil {
		t.Fatal(err)
	}
	reassembledBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	var reassembled derived.Record
	if err := json.Unmarshal(reassembledBytes, &reassembled); err != nil {
		t.Fatalf("OpenOrganization reassembled invalid JSON: %v", err)
	}
	if reassembled.AssetID != "asset-large" || reassembled.EmbeddingSpace != "space-v7" || reassembled.Analysis.Organization == nil || len(reassembled.Analysis.Organization.Units) != len(orgVal.Units) {
		t.Fatalf("OpenOrganization semantic mismatch: units=%d", len(reassembled.Analysis.Organization.Units))
	}

	// Verify WithUnit across 64KiB chunk boundary and NameSearch.
	foundAnchor := false
	if err := s.VisitUnits(ctx, gen, "asset-large", func(up UnitProjection) error {
		if up.ID != "" {
			return s.WithUnit(ctx, up, func(u semanticstream.Unit) error {
				idStr := readStreamText(t, ctx, u.ID)
				if idStr == "u-anchor-1" {
					stmt := readStreamText(t, ctx, u.Statement)
					if stmt != strings.Repeat("跨分块边界超长单元说明🎯", 40) {
						t.Fatalf("cross-chunk unit statement corrupted: len=%d", len(stmt))
					}
					foundAnchor = true
				}
				return nil
			})
		}
		return nil
	}); err != nil || !foundAnchor {
		t.Fatalf("VisitUnits/WithUnit failed: found=%v err=%v", foundAnchor, err)
	}

	nameHits, err := s.NameSearch(ctx, gen, "紧凑行标识", 5)
	if err != nil || len(nameHits) == 0 || nameHits[0].ID != "asset-large" {
		t.Fatalf("NameSearch failed: hits=%+v err=%v", nameHits, err)
	}

	// Verify VisitAdjacent (both ungrounded compact relation and grounded link meaning across chunk boundary)!
	if _, err := s.OpenControlAuthority(ctx, contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "c", ActiveKernelGeneration: "k"}); err != nil {
		t.Fatal(err)
	}

	var edges []Edge
	if err := s.VisitAdjacent(ctx, gen, "asset-large", 0, func(e Edge, valid bool) error {
		if valid {
			edges = append(edges, e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(edges) != 2 {
		t.Fatalf("expected 2 valid edges (1 ungrounded + 1 grounded), got %d", len(edges))
	}
	var meaningBuf bytes.Buffer
	if err := s.WriteGraphMeaning(ctx, &meaningBuf, edges[1].Meaning); err != nil {
		t.Fatal(err)
	}
	var decodedMeaning string
	if err := json.Unmarshal(meaningBuf.Bytes(), &decodedMeaning); err != nil || decodedMeaning != orgVal.Links[0].Meaning {
		t.Fatalf("WriteGraphMeaning mismatch: err=%v len=%d", err, len(decodedMeaning))
	}

	// Pack vectors into v7 binary header + 260B float32-radius filter pages and verify exact recall!
	if err := s.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}
	hits, stats, err := s.VectorSearch(ctx, gen, "space-v7", incompVec, nil, 5)
	if err != nil || len(hits) == 0 || hits[0].ID != "asset-incomp" || stats.Blocks != 1 || stats.CorruptFilters != 0 {
		t.Fatalf("VectorSearch after v7 pack failed: hits=%+v stats=%+v err=%v", hits, stats, err)
	}

	// Row 1 boundary: Corrupting a ROWID vector_filter_pages digest falls back cleanly (CorruptFilters > 0) with exact recall!
	if _, err := s.writer.ExecContext(ctx, "UPDATE vector_filter_pages SET digest=zeroblob(32)"); err != nil {
		t.Fatal(err)
	}
	fbHits, fbStats, err := s.VectorSearch(ctx, gen, "space-v7", incompVec, nil, 5)
	if err != nil || len(fbHits) == 0 || fbHits[0].ID != "asset-incomp" || fbStats.CorruptFilters == 0 {
		t.Fatalf("corrupt filter fallback failed: hits=%+v stats=%+v err=%v", fbHits, fbStats, err)
	}
}

func TestV7SameIDCompositeReclaimAndPausedRebuildForgetAndExternalReader(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	gen, err := s.InitializeGeneration(ctx, "space-1")
	if err != nil {
		t.Fatal(err)
	}

	// Part A: Same decimal ID ("1") in derived_reclaim for BOTH organization 1 AND vector_block 1!
	putRetrievalAsset(t, s, domain.Information{ID: "asset-1", Revision: 1, Content: "first content"})
	v1 := stagePublishSimpleVec(t, s, ctx, gen, "space-1", "asset-1", 1, deterministicTestVec(1))
	if v1.ID != "1" {
		t.Fatalf("expected first organization ID to be '1', got %q", v1.ID)
	}
	if _, err := s.PackVectors(ctx, "space-1", true); err != nil {
		t.Fatal(err)
	}
	if countTest(t, s, "SELECT count(*) FROM vector_blocks WHERE id=1 AND state='active'") != 1 {
		t.Fatalf("expected first vector_block ID to be 1")
	}

	v2 := stagePublishSimpleVec(t, s, ctx, gen, "space-1", "asset-1", 1, deterministicTestVec(2))
	if _, err := s.PackVectors(ctx, "space-1", true); err != nil {
		t.Fatal(err)
	}
	if both := countTest(t, s, "SELECT count(*) FROM derived_reclaim WHERE id='1' AND kind IN ('organization','vector_block')"); both != 2 {
		t.Fatalf("expected composite PK to hold BOTH ('organization','1') and ('vector_block','1'), got %d", both)
	}
	if err := s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if countTest(t, s, "SELECT count(*) FROM organizations WHERE id=1") != 0 || countTest(t, s, "SELECT count(*) FROM vector_blocks WHERE id=1") != 0 {
		t.Fatalf("composite derived_reclaim did not physically delete both org 1 and block 1")
	}
	_ = v2

	// Part B: Paused rebuild candidate generation + Forget WITHOUT resuming rebuild -> zero residual rows!
	putRetrievalAsset(t, s, domain.Information{ID: "asset-secret", Revision: 1, Content: "top secret ephemeral note"})
	_ = stagePublishSimpleVec(t, s, ctx, gen, "space-1", "asset-secret", 1, deterministicTestVec(9))
	rbState, _, err := s.BeginOrResumeRebuild(ctx, RebuildProvenance{
		SourceGeneration: gen,
		Space:            "space-2",
		DerivedSchema:    CurrentDerivedSchema,
		DerivedLayout:    CurrentDerivedLayout,
		KernelGeneration: "kern-rb",
	})
	if err != nil {
		t.Fatal(err)
	}
	candV := stageSimpleVecOnly(t, s, ctx, rbState.Generation, "space-2", "asset-secret", 1, deterministicTestVec(19))
	if err := s.UpsertRebuildOrganization(ctx, candV); err != nil {
		t.Fatal(err)
	}

	auth, err := s.OpenControlAuthority(ctx, contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "c", ActiveKernelGeneration: "k"})
	if err != nil {
		t.Fatal(err)
	}
	ctrl := informationcontrol.New(auth)
	manageCtx, _, err := ctrl.Begin(ctx, contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	manageCtx, err = s.BeginAccess(manageCtx, "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Purge(manageCtx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "purge-secret-op",
		Scope:       contract.PurgeScopeAsset,
		Targets:     []contract.PurgeTarget{{ID: "asset-secret", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	ctrl.NotifyChanged()
	if err := s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}

	for _, checkQ := range []string{
		"SELECT count(*) FROM assets WHERE id='asset-secret'",
		"SELECT count(*) FROM organizations WHERE asset='asset-secret'",
		"SELECT count(*) FROM vectors WHERE organization IN (?,?)",
	} {
		var n int64
		if strings.Contains(checkQ, "(?,?)") {
			n = countTest(t, s, checkQ, candV.ID, "3")
		} else {
			n = countTest(t, s, checkQ)
		}
		if n != 0 {
			t.Fatalf("forgotten asset left %d residual rows for query: %s", n, checkQ)
		}
	}

	// Part C: Genuine WAL watermark (walOrdinary) + external SQLite reader snapshot:
	// 1) Observably triggers draining=true and blocks ordinary write at TRUNCATE checkpoint;
	// 2) Short-deadline ordinary write cancels cleanly with DeadlineExceeded while controlWork reserve succeeds;
	// 3) Closing external snapshot wakes blocked writer via 50ms backoff and truncates WAL below walOrdinary!
	controlCtx := workContext(ctx, controlWork)
	if err := s.write(controlCtx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "CREATE TABLE wal_ext_probe(data BLOB NOT NULL)")
		return e
	}); err != nil {
		t.Fatal(err)
	}
	extDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(s.path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer extDB.Close()
	extTx, err := extDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var dummy int
	if err := extTx.QueryRowContext(ctx, "SELECT count(*) FROM store_meta").Scan(&dummy); err != nil {
		t.Fatal(err)
	}
	blob512k := bytes.Repeat([]byte("w"), 512*1024)
	for s.walBytes()+walTransactionReserve < walOrdinary {
		if err := s.write(controlCtx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "INSERT INTO wal_ext_probe VALUES(?)", blob512k)
			return e
		}); err != nil {
			t.Fatal(err)
		}
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- s.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value WHERE key='run_epoch'")
			return e
		})
	}()

	// Wait until admitWrite observably enters draining=true at scheduler.go:286 and blocks on external snapshot.
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.readerMu.Lock()
		dr := s.draining
		s.readerMu.Unlock()
		if dr {
			break
		}
		if time.Now().After(deadline) {
			_ = extTx.Rollback()
			t.Fatalf("ordinary write did not enter WAL draining state (walBytes=%d)", s.walBytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case earlyErr := <-doneCh:
		_ = extTx.Rollback()
		t.Fatalf("expected ordinary write to block while external snapshot held WAL past walOrdinary, returned early: %v", earlyErr)
	case <-time.After(80 * time.Millisecond):
	}

	// Verify continuous external reader occupancy allows clean context cancellation!
	shortCtx, cancelShort := context.WithTimeout(ctx, 120*time.Millisecond)
	errShort := s.write(shortCtx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(shortCtx, "UPDATE store_meta SET value=value WHERE key='run_epoch'")
		return e
	})
	cancelShort()
	if !errors.Is(errShort, context.DeadlineExceeded) {
		_ = extTx.Rollback()
		t.Fatalf("expected DeadlineExceeded under sustained external snapshot, got %v", errShort)
	}

	// Verify controlWork reserve remains unblocked!
	if err := s.write(controlCtx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value WHERE key='run_epoch'")
		return e
	}); err != nil {
		_ = extTx.Rollback()
		t.Fatalf("controlWork blocked by ordinary WAL watermark: %v", err)
	}

	// Release external snapshot -> 50ms backoff wakes ordinary writer, truncates WAL, and clears draining!
	if err := extTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case wErr := <-doneCh:
		if wErr != nil {
			t.Fatalf("admitWrite after external reader release returned error: %v", wErr)
		}
	case <-time.After(3 * time.Second):
		s.setDraining(false)
		t.Fatalf("admitWrite deadlocked waiting on external reader release!")
	}
	if s.walBytes()+walTransactionReserve >= walOrdinary {
		t.Fatalf("WAL failed to truncate after external reader release: walBytes=%d", s.walBytes())
	}
}

func deterministicTestVec(seed int) []float32 {
	out := make([]float32, vectorDimensions)
	st := uint64(seed + 1)
	var norm float64
	for i := range out {
		st ^= st << 13
		st ^= st >> 7
		st ^= st << 17
		v := float32(int64(st%2_000_001)-1_000_000) / 1_000_000
		out[i] = v
		norm += float64(v) * float64(v)
	}
	div := float32(math.Sqrt(norm))
	for i := range out {
		out[i] /= div
	}
	return out
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum)
}

func stageSimpleVecOnly(t *testing.T, s *Store, ctx context.Context, gen, space, asset string, rev uint64, vec []float32) OrganizationVersion {
	t.Helper()
	rec := derived.Record{
		Schema:         CurrentDerivedSchema,
		AssetID:        asset,
		AssetRevision:  rev,
		GeneratedAt:    time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
		Provider:       "test",
		Status:         "ready",
		EmbeddingSpace: space,
		Embedding:      vec,
		Analysis:       semantics.Analysis{Summary: "summary-" + asset},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.StageOrganization(ctx, gen, StringSource(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func stagePublishSimpleVec(t *testing.T, s *Store, ctx context.Context, gen, space, asset string, rev uint64, vec []float32) OrganizationVersion {
	t.Helper()
	v := stageSimpleVecOnly(t, s, ctx, gen, space, asset, rev, vec)
	if err := s.PublishOrganization(ctx, v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestV7PackAllVectorsNearlyFullBlockAndQueryPlans(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	// 1. Verify EXPLAIN QUERY PLAN uses partial covering indexes (ZERO SCAN on organizations / vector_blocks)!
	for _, tc := range []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "recoverStage-organizations",
			sql:  "EXPLAIN QUERY PLAN SELECT CAST(id AS TEXT) FROM organizations o WHERE o.state<>'active' AND o.state IN ('staging','ready') AND NOT EXISTS(SELECT 1 FROM derived_reclaim r WHERE r.kind='organization' AND r.id=CAST(o.id AS TEXT)) AND NOT EXISTS(SELECT 1 FROM staging_owners w WHERE w.kind='organization' AND w.id=CAST(o.id AS TEXT)) LIMIT 1",
			want: "SEARCH o USING COVERING INDEX organization_state",
		},
		{
			name: "recoverStage-vector_blocks",
			sql:  "EXPLAIN QUERY PLAN SELECT CAST(id AS TEXT) FROM vector_blocks o WHERE o.state<>'active' AND o.state IN ('staging','ready') AND NOT EXISTS(SELECT 1 FROM derived_reclaim r WHERE r.kind='vector_block' AND r.id=CAST(o.id AS TEXT)) AND NOT EXISTS(SELECT 1 FROM staging_owners w WHERE w.kind='vector_block' AND w.id=CAST(o.id AS TEXT)) LIMIT 1",
			want: "SEARCH o USING COVERING INDEX block_state",
		},
		{
			name: "invalidation-nonactive-branch",
			sql:  "EXPLAIN QUERY PLAN SELECT o3.id FROM organizations o3 WHERE o3.state<>'active' AND o3.state IN ('staging','ready') AND o3.asset='a1'",
			want: "SEARCH o3 USING INDEX organization_state",
		},
	} {
		rows, err := s.writer.QueryContext(ctx, tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var a, b, c int
			var detail string
			if err = rows.Scan(&a, &b, &c, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		_ = rows.Close()
		joined := strings.Join(details, " | ")
		if strings.Contains(joined, "SCAN o") || !strings.Contains(joined, tc.want) {
			t.Fatalf("%s query plan regression: got %q, want %q", tc.name, joined, tc.want)
		}
	}

	// 2. Pack 991 vectors, then add 2 more (993 > 992) -> PackAllVectors MUST drain vector_delta to 0!
	gen, err := s.InitializeGeneration(ctx, "packing")
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 512*4)
	binary.LittleEndian.PutUint32(raw, 0x3f800000)
	d := sha256.Sum256(raw)
	encVec := encodeVectorBytes(raw)
	seedRange := func(lo, hi int) {
		t.Helper()
		tx, e := s.writer.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if _, e = tx.Exec("INSERT OR IGNORE INTO payloads(id,operation,state,digest,content_bytes,details_bytes) VALUES('p','op','published','d',1,2)"); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("WITH RECURSIVE nums(n) AS (SELECT ? UNION ALL SELECT n+1 FROM nums WHERE n<?) INSERT INTO assets(id,revision,created,updated,kind,payload) SELECT printf('a%04d',n),1,'2026','2026','knowledge','p' FROM nums", lo, hi); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id) SELECT g.seq,a.id,1,'','active','ready','' FROM assets a,generations g WHERE g.id=? AND NOT EXISTS(SELECT 1 FROM organizations o WHERE o.asset=a.id)", gen); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO vectors SELECT o.id,?,? FROM organizations o WHERE NOT EXISTS(SELECT 1 FROM vectors v WHERE v.organization=o.id)", encVec, d[:]); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO vector_delta SELECT v.organization,'packing' FROM vectors v WHERE NOT EXISTS(SELECT 1 FROM vector_members m WHERE m.organization=v.organization)"); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	seedRange(1, 991)
	if _, err := s.PackVectors(ctx, "packing", true); err != nil {
		t.Fatal(err)
	}
	seedRange(992, 993)
	if err := s.PackAllVectors(ctx); err != nil {
		t.Fatal(err)
	}
	if rem := countTest(t, s, "SELECT count(*) FROM vector_delta"); rem != 0 {
		t.Fatalf("PackAllVectors left %d vector_delta rows behind", rem)
	}
	if blocks := countTest(t, s, "SELECT count(*) FROM vector_blocks WHERE state='active'"); blocks != 2 {
		t.Fatalf("expected 2 active blocks (992 + 1), got %d", blocks)
	}
}

func TestV7AssignGenerationPubSeqLinearComplexityAndQueryPlan(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	b := testCompatBudget(t)
	dc := CurrentDataContract("test-cap", "emb_space_1", 4)
	s, err := OpenDeployment(ctx, root, DeploymentOptions{
		Options: Options{Budget: b, PauseMaintenance: true},
		Initialize: func(ctx context.Context, st *Store, _ string) error {
			_, e := st.OpenControlAuthority(ctx, testControlInitial("comp-v7", "kern-v7"), ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc})
			return e
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Verify EXPLAIN QUERY PLAN uses INTEGER PRIMARY KEY lookup (zero correlated subquery scan).
	var plans []string
	rows, err := s.writer.QueryContext(ctx, `EXPLAIN QUERY PLAN WITH ordered AS (
 SELECT id, row_number() OVER (ORDER BY asset) AS rn
 FROM organizations
 WHERE gen_id=1 AND state='active'
)
UPDATE organizations
SET pub_seq=0+ordered.rn
FROM ordered
WHERE organizations.id=ordered.id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a, bCol, c int
		var detail string
		if err := rows.Scan(&a, &bCol, &c, &detail); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	rows.Close()
	joinedPlan := strings.Join(plans, " | ")
	if strings.Contains(joinedPlan, "CORRELATED SCALAR SUBQUERY") || !strings.Contains(joinedPlan, "INTEGER PRIMARY KEY") {
		t.Fatalf("unexpected query plan for assignGenerationPubSeqTx: %s", joinedPlan)
	}

	// Benchmark 20,000 active organizations: O(N) UPDATE...FROM must finish in well under 2 seconds!
	var genSeq int64
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES('gen-20k','emb_space_1','building')"); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id='gen-20k'").Scan(&genSeq); e != nil {
			return e
		}
		stmt, e := tx.PrepareContext(ctx, "INSERT INTO organizations(gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,1,'snap','active','ready','w',0,0)")
		if e != nil {
			return e
		}
		defer stmt.Close()
		for i := 0; i < 20_000; i++ {
			if _, e := stmt.ExecContext(ctx, genSeq, fmt.Sprintf("asset-%06d", i)); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	if err := s.write(ctx, func(tx *sql.Tx) error {
		return assignGenerationPubSeqTx(ctx, tx, genSeq)
	}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(t0)
	if elapsed > 2*time.Second {
		t.Fatalf("assignGenerationPubSeqTx on 20k rows took %v (> 2s, O(N^2) regression!)", elapsed)
	}
	var minSeq, maxSeq, cnt int64
	if err := s.writer.QueryRowContext(ctx, "SELECT count(DISTINCT pub_seq), min(pub_seq), max(pub_seq) FROM organizations WHERE gen_id=?", genSeq).Scan(&cnt, &minSeq, &maxSeq); err != nil {
		t.Fatal(err)
	}
	if cnt != 20_000 || maxSeq-minSeq != 19_999 || minSeq <= 0 {
		t.Fatalf("unexpected pub_seq assignment: cnt=%d min=%d max=%d", cnt, minSeq, maxSeq)
	}
}

func TestVectorSearchMultiBatch66BlocksExactRecall(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	gen, err := s.InitializeGeneration(ctx, "space-66")
	if err != nil {
		t.Fatal(err)
	}

	baseNoise := make([]float32, vectorDimensions)
	baseNoise[0] = 1.0
	unique65 := make([]float32, vectorDimensions)
	unique65[250] = 1.0
	unique66 := make([]float32, vectorDimensions)
	unique66[500] = 1.0

	// Pack 66 distinct active vector blocks (>32 and >64 batch boundaries):
	// block 1 holds 50 members (so batch 1 has >64 coarse candidates and exercises
	// headFineCache + tailSlice), and blocks 65 & 66 hold unique target vectors.
	for b := 1; b <= 66; b++ {
		membersInBlock := 1
		if b == 1 {
			membersInBlock = 50
		}
		for m := 0; m < membersInBlock; m++ {
			aid := fmt.Sprintf("blk-asset-%03d-%02d", b, m)
			if membersInBlock == 1 {
				aid = fmt.Sprintf("blk-asset-%03d", b)
			}
			putRetrievalAsset(t, s, domain.Information{ID: aid, Revision: 1, Content: fmt.Sprintf("block %d member %d", b, m)})
			v := append([]float32(nil), baseNoise...)
			v[(b+m)%200+1] += 0.05
			if b == 65 {
				v = append([]float32(nil), unique65...)
				v[0] = 0.15
			} else if b == 66 {
				v = append([]float32(nil), unique66...)
				v[0] = 0.15
			}
			stagePublishSimpleVec(t, s, ctx, gen, "space-66", aid, 1, v)
		}
		if packed, err := s.PackVectors(ctx, "space-66", true); err != nil || packed != membersInBlock {
			t.Fatalf("PackVectors %d failed: packed=%d err=%v", b, packed, err)
		}
		if _, err := s.writer.ExecContext(ctx, "UPDATE vector_blocks SET state='hold' WHERE space='space-66' AND state='active'"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.writer.ExecContext(ctx, "UPDATE vector_blocks SET state='active' WHERE space='space-66' AND state='hold'"); err != nil {
		t.Fatal(err)
	}

	var activeBlocks int
	if err := s.writer.QueryRowContext(ctx, "SELECT count(*) FROM vector_blocks WHERE space='space-66' AND state='active'").Scan(&activeBlocks); err != nil {
		t.Fatal(err)
	}
	if activeBlocks != 66 {
		t.Fatalf("expected 66 active blocks, got %d", activeBlocks)
	}

	q65 := append([]float32(nil), unique65...)
	q65[0] = 0.15
	q66 := append([]float32(nil), unique66...)
	q66[0] = 0.15
	for _, limit := range []int{5, 200} {
		for _, tc := range []struct {
			query []float32
			want  string
		}{
			{q65, "blk-asset-065"},
			{q66, "blk-asset-066"},
		} {
			hits, st, err := s.VectorSearch(ctx, gen, "space-66", tc.query, nil, limit)
			if err != nil {
				t.Fatalf("VectorSearch(%s, limit=%d) failed: %v", tc.want, limit, err)
			}
			if len(hits) == 0 || hits[0].ID != tc.want || st.Blocks != 66 || st.CorruptFilters != 0 {
				t.Fatalf("VectorSearch(%s, limit=%d) unexpected hits=%+v stats=%+v", tc.want, limit, hits, st)
			}
		}
	}
}
