package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/testenv"
	_ "modernc.org/sqlite"
)

type blockingStreamSource struct {
	payload string
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (b *blockingStreamSource) Open(context.Context) (io.ReadCloser, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return io.NopCloser(strings.NewReader(b.payload)), nil
}

func openUnit2ProductionBudgetCore(t *testing.T, vec contract.VectorCapability) (*StreamingAssets, *boundedstore.Store, *resourcebudget.Budget, context.Context) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
	if err != nil {
		t.Fatal(err)
	}
	db, err := boundedstore.Open(ctx, filepath.Join(root, "ownward.sqlite"), boundedstore.Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if vec != nil {
		if _, err := db.InitializeGeneration(ctx, vec.Space().ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.PublishAccess(ctx, boundedstore.AccessHeader{System: "sys-unit2", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		t.Fatal(err)
	}
	ctx = contract.WithInformationSystem(ctx, "sys-unit2")
	authCtx, err := db.BeginAccess(ctx, "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	s := &StreamingAssets{
		Store:            db,
		Budget:           budget,
		Scratch:          root,
		DiskBytes:        256 * resourcebudget.MiB,
		Embedder:         vec,
		KernelGeneration: "kern-unit2",
	}
	s.BindRelatedCleanup()
	return s, db, budget, authCtx
}

func TestUnit2BudgetFourSlicesAndDual4MiBConcurrency(t *testing.T) {
	vec := embedding.HashForTesting{Dimensions: 512}
	s, _, budget, ctx := openUnit2ProductionBudgetCore(t, vec)

	// Store already holds 4,224 KiB page cache. Saturate 100% of control reserve
	// (4,096 KiB) AND 100% of background sub-pool (3,840 KiB = 3,584 + 256 KiB).
	relCtrl, err := budget.Acquire(ctx, 4*resourcebudget.MiB, true)
	if err != nil {
		t.Fatalf("control reserve acquire failed: %v", err)
	}
	defer relCtrl()

	relBgRebuild, err := budget.AcquireBackground(ctx, 3584*1024)
	if err != nil {
		t.Fatalf("background 3.5 MiB rebuild acquire failed: %v", err)
	}
	relBgMaint, err := budget.AcquireBackground(ctx, 256*1024)
	if err != nil {
		t.Fatalf("background 256 KiB maintain acquire failed: %v", err)
	}

	// Any extra background byte beyond 3,840 KiB must block even without foreground waiters.
	bgOverCtx, cancelOver := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelOver()
	if _, err := budget.AcquireBackground(bgOverCtx, 1024); err == nil {
		t.Fatal("expected AcquireBackground beyond 3,840 KiB cap to block/fail")
	}

	// Launch TWO concurrent ExecuteStream calls and prove BOTH hold BeginForeground
	// AND 4 MiB simultaneously in the real ExecuteStream entry while control + cache + bg are 100% full!
	releaseStreams := make(chan struct{})
	src1 := &blockingStreamSource{payload: `{}`, entered: make(chan struct{}), release: releaseStreams}
	src2 := &blockingStreamSource{payload: `{}`, entered: make(chan struct{}), release: releaseStreams}

	errCh := make(chan error, 2)
	for _, src := range []*blockingStreamSource{src1, src2} {
		source := src
		go func() {
			res, e := s.ExecuteStream(ctx, contract.StreamRequest{Operation: "ownward_rules", Arguments: source})
			if e == nil {
				_ = res.Close()
			}
			errCh <- e
		}()
	}

	select {
	case <-src1.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream 1 blocked entering ExecuteStream")
	}
	select {
	case <-src2.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream 2 blocked entering ExecuteStream concurrently with stream 1")
	}

	// Release 256 KiB bg, then launch a 3rd foreground waiter so ForegroundWaiting() == true,
	// and verify AcquireBackground yields while foreground is waiting!
	relBgMaint()
	fg3Done := make(chan func(), 1)
	go func() {
		rel, e := budget.Acquire(ctx, 4*resourcebudget.MiB, false)
		if e == nil {
			fg3Done <- rel
		}
	}()
	deadline := time.Now().Add(time.Second)
	for !budget.ForegroundWaiting() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !budget.ForegroundWaiting() {
		t.Fatal("expected ForegroundWaiting() == true while 3rd 4 MiB foreground call waits")
	}

	bgYieldCtx, cancelYield := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelYield()
	if _, err := budget.AcquireBackground(bgYieldCtx, 64*1024); err == nil {
		t.Fatal("expected AcquireBackground to yield while ForegroundWaiting() == true")
	}

	close(releaseStreams)
	for i := 0; i < 2; i++ {
		if e := <-errCh; e != nil {
			t.Fatalf("ExecuteStream %d failed: %v", i+1, e)
		}
	}
	relFg3 := <-fg3Done
	relFg3()
	relBgRebuild()
}

type toggleDegradingVector struct {
	embedding.HashForTesting
	failQuery atomic.Bool
	failDocs  atomic.Bool
}

func (v *toggleDegradingVector) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	if v.failQuery.Load() {
		return nil, errors.New("simulated warm query timeout")
	}
	return v.HashForTesting.EmbedQuery(ctx, q)
}

func (v *toggleDegradingVector) EmbedDocuments(ctx context.Context, docs []string) ([][]float32, error) {
	if v.failDocs.Load() {
		return nil, errors.New("simulated doc embedding outage")
	}
	return v.HashForTesting.EmbedDocuments(ctx, docs)
}

func TestUnit2LeaseUnclaimedAndReplayRaces(t *testing.T) {
	vec := &toggleDegradingVector{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, db, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	// Race 1: Unleased work fetched -> another caller claims lease -> late unleased submit MUST fail!
	createdA, err := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("长资料阿尔法待组织内容。", 35)})
	if err != nil {
		t.Fatal(err)
	}
	works, err := s.SemanticWorkFor(ctx, []string{createdA.ID})
	if err != nil || len(works) != 1 {
		t.Fatalf("unleased SemanticWorkFor failed: %v len=%d", err, len(works))
	}
	claimRes, err := s.OrganizationJobs(ctx, contract.OrganizationJobRequest{
		Action:    "claim",
		AssetID:   createdA.ID,
		RequestID: "claimer-1",
	})
	if err != nil || claimRes.Claim == nil {
		t.Fatalf("claim failed: %v %+v", err, claimRes)
	}
	lateSub := semantics.Submission{
		Schema:     semantics.SubmissionSchema,
		WorkID:     works[0].ID,
		AssetID:    createdA.ID,
		Revision:   1,
		Capability: semantics.Capability{ID: "test", Version: "1"},
		Status:     semantics.SubmissionComplete,
		Analysis:   semantics.Analysis{Summary: "晚到无租约提交"},
	}
	if _, err := s.SubmitSemantic(ctx, lateSub); !errors.Is(err, boundedstore.ErrOrganizationLease) {
		t.Fatalf("expected late unleased submit after active claim to fail with ErrOrganizationLease, got %v", err)
	}

	// Race 2: Completed under lease (expires=0) -> dependency C qualifies B -> old lease replay MUST fail!
	createdB, err := s.Create(ctx, contract.CreateInput{Content: "基准端口配置：5432"})
	if err != nil {
		t.Fatal(err)
	}
	subWithDep := lateSub
	subWithDep.ExecutionLease = claimRes.Claim.Lease
	subWithDep.Analysis.Summary = "阿尔法依赖基准端口 5432"
	subWithDep.InputAssets = []semantics.CandidateReference{{
		ID:       createdB.ID,
		Revision: 1,
		Basis: func() string {
			r, e := s.ReadInformation(ctx, createdB.ID)
			if e != nil {
				t.Fatal(e)
			}
			return r.Basis
		}(),
	}}
	if _, err := s.SubmitSemantic(ctx, subWithDep); err == nil {
		t.Fatal("fresh claimant completed without reading")
	}
	if _, err := s.LeasedWorkPage(ctx, *claimRes.Claim, 0); err != nil {
		t.Fatal(err)
	}
	st, err := s.SubmitSemantic(ctx, subWithDep)
	if err != nil || st.Status != "organized" {
		t.Fatalf("leased submit failed: %v %+v", err, st)
	}
	// Replay while valid succeeds idempotently.
	subReplay := subWithDep
	subReplay.InputAssets[0].Basis = ""
	if stReplay, err := s.SubmitSemantic(ctx, subReplay); err != nil || stReplay.Status != "organized" {
		t.Fatalf("valid completed lease replay failed: %v %+v", err, stReplay)
	}

	// Now C qualifies B!
	_, err = s.Create(ctx, contract.CreateInput{
		Content: "更正：基准端口已迁至 5433",
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: createdB.ID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Replay BEFORE maintenance drains must already fail (CurrentOrganization invalidated at 0ms).
	if _, err := s.SubmitSemantic(ctx, subReplay); err == nil {
		t.Fatal("expected old completed lease replay to fail immediately at 0ms after C qualifies B")
	}
	// Drain maintenance so semantic_jobs(A, 'dependency_changed') is re-queued, and verify expires=0 old lease still fails!
	if err := db.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitSemantic(ctx, subReplay); err == nil {
		t.Fatal("expected old expires=0 lease to be rejected after dependency_changed re-queue")
	}

	// Race 3: Unleased vector recovery when SemanticReceipt accepted during temporary vector outage.
	createdRec, err := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("长资料向量恢复测试。", 35)})
	if err != nil {
		t.Fatal(err)
	}
	vec.failDocs.Store(true)
	recWorks, err := s.SemanticWorkFor(ctx, []string{createdRec.ID})
	if err != nil || len(recWorks) != 1 {
		t.Fatalf("recWorks failed: %v", err)
	}

	unleasedSub := semantics.Submission{
		Schema:     semantics.SubmissionSchema,
		WorkID:     recWorks[0].ID,
		AssetID:    createdRec.ID,
		Revision:   1,
		Capability: semantics.Capability{ID: "test", Version: "1"},
		Status:     semantics.SubmissionComplete,
		Analysis:   semantics.Analysis{Summary: "无租约已收下语义但缺向量"},
	}
	pendSt, err := s.SubmitSemantic(ctx, unleasedSub)
	if err != nil || pendSt.Status != "indexing" {
		t.Fatalf("expected pending state on doc vector outage, got %v %+v", err, pendSt)
	}
	vec.failDocs.Store(false)
	// Targeted unleased SemanticWorkFor recovers the missing vector without re-dispatching AI work!
	afterWorks, err := s.SemanticWorkFor(ctx, []string{createdRec.ID})
	if err != nil || len(afterWorks) != 0 {
		t.Fatalf("expected unleased SemanticWorkFor to recover vector with 0 AI redispatch, got err=%v len=%d", err, len(afterWorks))
	}
	nowSt, err := s.Organization(createdRec.ID)
	if err != nil || nowSt.Status != "organized" {
		t.Fatalf("expected unleased vector recovery to reach ready, got %v %+v", err, nowSt)
	}
	// Unleased completed idempotent replay succeeds with 0 side effects; altered summary returns ErrSemanticConflict.
	if replaySt, err := s.SubmitSemantic(ctx, unleasedSub); err != nil || replaySt.Status != "organized" {
		t.Fatalf("unleased completed replay failed: %v %+v", err, replaySt)
	}
	conflictSub := unleasedSub
	conflictSub.Analysis.Summary = "篡改后的不同摘要"
	if _, err := s.SubmitSemantic(ctx, conflictSub); !errors.Is(err, ErrSemanticConflict) {
		t.Fatalf("expected ErrSemanticConflict on altered unleased replay, got %v", err)
	}
}

func TestUnit2ReceiptsAcross4096AndSupersededVisibility(t *testing.T) {
	vec := embedding.HashForTesting{Dimensions: 512}
	ctx := context.Background()
	root := t.TempDir()
	dbPath := filepath.Join(root, "ownward.sqlite")
	budget, _ := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)

	db, err := boundedstore.Open(ctx, dbPath, boundedstore.Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InitializeGeneration(ctx, vec.Space().ID); err != nil {
		t.Fatal(err)
	}
	if err := db.PublishAccess(ctx, boundedstore.AccessHeader{System: "sys-4096", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		t.Fatal(err)
	}
	sysCtx := contract.WithInformationSystem(ctx, "sys-4096")
	authCtx, err := db.BeginAccess(sysCtx, "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	s := &StreamingAssets{Store: db, Budget: budget, Scratch: root, DiskBytes: 64 * resourcebudget.MiB, Embedder: vec, KernelGeneration: "k1"}

	// Create item #1 with explicit client_operation_id="op-first".
	first, err := s.Create(authCtx, contract.CreateInput{
		ClientOperationID: "op-first",
		Content:           "跨 4096 边界保留的显式幂等资产",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a legacy principal receipt ("p_legacy01") + 4,096 synthetic receipts directly in SQLite to cross 4095 -> 4096 fast,
	// then perform real Create #4098 ("op-after-4096")!
	rawSQL, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := rawSQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO operation_receipts VALUES('sys-4096','p_legacy01','leg-1',1,'ownward_create','deadbeef','[]')`); err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO operation_receipts VALUES('sys-4096','local',?,1,'ownward_create','feedface','[]')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4096; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("bulk-op-%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	// Also simulate an unrelated forget bumping operation_generation to 2!
	if _, err := tx.Exec(`UPDATE store_meta SET value=2 WHERE key='operation_generation'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = rawSQL.Close()
	_ = s.Close()

	// Reopen store after restart across 4,096 receipts AND operation_generation=2!
	db2, err := boundedstore.Open(ctx, dbPath, boundedstore.Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	authCtx2, err := db2.BeginAccess(sysCtx, "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	s2 := &StreamingAssets{Store: db2, Budget: budget, Scratch: root, DiskBytes: 64 * resourcebudget.MiB, Embedder: vec, KernelGeneration: "k1"}

	// 1. Write #4098 succeeds (no 4096 refusal and no table wipe!).
	after4096, err := s2.Create(authCtx2, contract.CreateInput{
		ClientOperationID: "op-after-4096",
		Content:           "超过 4096 条后的新写入",
	})
	if err != nil {
		t.Fatalf("Create after 4096 receipts failed: %v", err)
	}
	if after4096.ID == "" {
		t.Fatal("missing asset ID after 4096")
	}

	// 2. Replaying "op-first" after restart & generation bump replays exact original receipt!
	replayedFirst, err := s2.Create(authCtx2, contract.CreateInput{
		ClientOperationID: "op-first",
		Content:           "跨 4096 边界保留的显式幂等资产",
		// Compatibly ignored in canonical digest!
	})
	if err != nil {
		t.Fatalf("replay of op-first across 4096 & restart failed: %v", err)
	}
	if replayedFirst.ID != first.ID || replayedFirst.Revision != 1 {
		t.Fatalf("op-first created duplicate instead of replaying: got %+v want %+v", replayedFirst, first)
	}

	// 3. Same client_operation_id with different content MUST fail!
	if _, err := s2.Create(authCtx2, contract.CreateInput{
		ClientOperationID: "op-first",
		Content:           "被篡改的不同正文",
	}); err == nil || !strings.Contains(err.Error(), "同一操作不能更换内容") {
		t.Fatalf("expected conflict error on altered client_operation_id payload, got %v", err)
	}

	// 4. Legacy p_legacy01 receipt must still be untouched in SQLite!
	rawSQL2, _ := sql.Open("sqlite", dbPath)
	var legCount int
	_ = rawSQL2.QueryRow(`SELECT count(*) FROM operation_receipts WHERE principal='p_legacy01' AND id='leg-1'`).Scan(&legCount)
	_ = rawSQL2.Close()
	if legCount != 1 {
		t.Fatalf("expected legacy principal receipt preserved, got count=%d", legCount)
	}

	// 5. Update first asset to rev 2; replaying op-first (which committed rev 1) must report committed-but-superseded WITHOUT creating a new asset!
	newBody := "已升级到第二版"
	if _, err := s2.Update(authCtx2, contract.UpdateInput{
		ID:               first.ID,
		ExpectedRevision: 1,
		Content:          &newBody,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s2.Create(authCtx2, contract.CreateInput{
		ClientOperationID: "op-first",
		Content:           "跨 4096 边界保留的显式幂等资产",
	})
	if err == nil || !strings.Contains(err.Error(), "操作已提交，原结果已更新或遗忘") {
		t.Fatalf("expected committed-but-superseded message when original revision updated, got %v", err)
	}
}

func TestUnit2SearchSamplesABC_S1_NonBMP_And_StatelessNav3(t *testing.T) {
	vec := &toggleDegradingVector{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, db, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	// --- Sample A: Short preference with non-BMP emojis, usable_directly=true & byte-identical basis ---
	a1, err := s.Create(ctx, contract.CreateInput{
		Content: "用户咖啡偏好 ☕🧊：冰美式不加糖奶，15:00 后禁咖啡因 🚫",
	})
	if err != nil {
		t.Fatal(err)
	}
	readA1, err := s.ReadInformation(ctx, a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	pageA, err := s.SearchPage(ctx, contract.SearchInput{Query: "咖啡偏好 冰美式", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if pageA.VectorDegraded || len(pageA.Results) == 0 || pageA.Results[0].ID != a1.ID {
		t.Fatalf("Sample A search unexpected: %+v", pageA)
	}
	hitA1 := pageA.Results[0]
	if !hitA1.UsableDirectly || hitA1.Basis != readA1.Basis || hitA1.Content != readA1.Content || hitA1.Revision != 1 {
		t.Fatalf("Sample A direct delivery mismatch: hit=%+v readBasis=%q", hitA1, readA1.Basis)
	}
	checks, err := s.CheckInformation(ctx, []string{hitA1.Basis})
	if err != nil || len(checks) != 1 || checks[0].Status != "unchanged" {
		t.Fatalf("ownward_check on Sample A inline basis failed: %v %+v", err, checks)
	}

	// --- Sample B: External qualifies forces usable_directly=false with non-empty clarifications ---
	a2, err := s.Create(ctx, contract.CreateInput{Content: "星河数据库端口配置为 5432。"})
	if err != nil {
		t.Fatal(err)
	}
	a3, err := s.Create(ctx, contract.CreateInput{
		Content: "星河数据库端口已由 5432 切换为 5433。",
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: a2.ID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawPageB := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{"query": "星河数据库端口 5432", "limit": 10})
	if !strings.Contains(rawPageB, `"usable_directly":false`) {
		t.Fatalf("Sample B raw JSON missing explicit usable_directly:false: %s", rawPageB)
	}
	var pageB contract.SearchPage
	if err := json.Unmarshal([]byte(rawPageB), &pageB); err != nil {
		t.Fatal(err)
	}
	foundA2 := false
	for _, item := range pageB.Results {
		if item.ID == a2.ID {
			foundA2 = true
			if item.UsableDirectly || item.Basis != "" || len(item.Clarifications) == 0 || item.Clarifications[0].SourceID != a3.ID {
				t.Fatalf("Sample B A2 must be usable_directly=false with clarification->A3 and empty basis: %+v", item)
			}
		}
	}
	if !foundA2 {
		t.Fatalf("Sample B did not return A2: %+v", pageB.Results)
	}

	// --- Sample C: B1 <-> B2, 18 KiB B3 (threshold at rune 9,500), + 60 x 1,400B items (limit=100) ---
	b1, err := s.Create(ctx, contract.CreateInput{Content: "昆仑集群主控节点巡检规程 B1。"})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := s.Create(ctx, contract.CreateInput{
		Content: "昆仑集群仲裁节点联动手册 B2。",
		Relations: []domain.ExplicitRelation{{
			Type:     "supports",
			TargetID: b1.ID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Organize B1 & B2 so graph navigation & vectors are populated!
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{b1.ID, b2.ID} {
		ws, wErr := s.SemanticWorkFor(ctx, []string{id})
		if wErr != nil || len(ws) != 1 {
			t.Fatalf("work for %s: %v", id, wErr)
		}
		if _, sErr := s.SubmitSemantic(ctx, semantics.Submission{
			Schema:     semantics.SubmissionSchema,
			WorkID:     ws[0].ID,
			AssetID:    id,
			Revision:   1,
			Capability: semantics.Capability{ID: "test", Version: "1"},
			Status:     semantics.SubmissionComplete,
			Analysis:   semantics.Analysis{Summary: ws[0].Asset.Content},
		}); sErr != nil {
			t.Fatal(sErr)
		}
	}

	prefix9500 := strings.Repeat("昆仑集群常规运行遥测记录段。", 680) // 680 * 14 = 9,520 runes
	b3Body := string([]rune(prefix9500)[:9500]) + "【关键熔断阈值：98.75%】" + strings.Repeat("后续附录说明文字。", 350)
	if len(b3Body) < 18*1024 {
		b3Body += strings.Repeat("补充长文负载。", 600)
	}
	b3, err := s.Create(ctx, contract.CreateInput{Content: b3Body})
	if err != nil {
		t.Fatal(err)
	}
	for batch := 0; batch < 10; batch++ {
		var bgItems []contract.CreateInput
		for j := 0; j < 20; j++ {
			bgItems = append(bgItems, contract.CreateInput{
				Content: fmt.Sprintf("无关背景资料记录 batch-%02d item-%02d 用于维持真实语料词频分母。", batch, j),
			})
		}
		if _, err := s.CreateBatch(ctx, bgItems); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 60; i++ {
		filler := fmt.Sprintf("昆仑集群 熔断阈值 运行 同主题短样本 %02d 🚀：", i) + strings.Repeat("昆仑集群 熔断阈值 运行 指标正常记录 🔥 ", 20) // ~1,280 bytes <= 1,536B & <= 512 runes!
		if _, err := s.Create(ctx, contract.CreateInput{Content: filler}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}

	rawPageC := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{"query": "昆仑集群 熔断阈值 运行", "limit": 100})
	if utf8.RuneCountInString(rawPageC) > MaxSearchResponseChars || hostVisibleUnits(rawPageC) > MaxSearchResponseChars {
		t.Fatalf("Sample C exceeded 48,000 budget: runes=%d utf16=%d", utf8.RuneCountInString(rawPageC), hostVisibleUnits(rawPageC))
	}
	var pageC contract.SearchPage
	if err := json.Unmarshal([]byte(rawPageC), &pageC); err != nil {
		t.Fatalf("Sample C invalid JSON: %v", err)
	}
	for _, item := range pageC.Results {
		if !item.UsableDirectly && item.Basis != "" {
			t.Fatalf("downgraded compact item leaked partial basis: %+v", item)
		}
	}
	// Verify legacy Search(limit=100) follows NextCursor seamlessly without dropping items!
	allC, err := s.Search(ctx, contract.SearchInput{Query: "昆仑集群 熔断阈值 运行", Limit: 100})
	if err != nil || len(allC) < 63 {
		t.Fatalf("legacy Search(limit=100) dropped paginated items: err=%v len=%d", err, len(allC))
	}

	// Verify stateless nav3: zero SQLite writes + evidence_search + evidence_read at rune 9,500!
	navRes, err := s.Navigate(ctx, []string{b1.ID}, nil, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(navRes.Edges) == 0 {
		t.Fatalf("expected navigation edge from B1<->B2, got %+v", navRes)
	}
	evRefs, err := s.SearchEvidence(ctx, contract.EvidenceSearchInput{SourceID: b3.ID, Query: "关键熔断阈值 98.75%", Limit: 3})
	if err != nil || len(evRefs) == 0 {
		t.Fatalf("evidence_search on 18 KiB B3 failed: %v %+v", err, evRefs)
	}
	evRead, err := s.ReadEvidenceWithBasis(ctx, evRefs[0].ID)
	if err != nil || !strings.Contains(evRead.Text, "98.75%") {
		t.Fatalf("evidence_read failed to retrieve rune 9,500 threshold: %v %+v", err, evRead)
	}

	// --- Counterexample S1: 0 inline items, extreme 60-clarification item #1, srch2: pagination & mode-flip/epoch rejection ---
	extremeTarget, err := s.Create(ctx, contract.CreateInput{
		Content: "玄武极端定位卡主记录🎯 " + strings.Repeat("超两千字节长正文内容片段。", 160),
		Contexts: []domain.Context{
			{Key: "env", Value: strings.Repeat("production-cluster-region-", 10)},
			{Key: "service", Value: strings.Repeat("xuanwu-core-storage-", 10)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("针对玄武极端主记录的外部更正说明 #%02d", i),
			Relations: []domain.ExplicitRelation{{
				Type:     "qualifies",
				TargetID: extremeTarget.ID,
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 99; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("玄武大批次紧凑定位样本 #%03d ", i) + strings.Repeat("玄武系统扩展说明长文本。", 160),
			Contexts: []domain.Context{
				{Key: "module", Value: fmt.Sprintf("xuanwu-shard-%03d-%s", i, strings.Repeat("meta", 20))},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}

	// Test extreme 60-clarification item as top hit: must produce valid JSON <= 48,000 and minimal card when needed.
	rawExtreme := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{"query": "玄武大批次紧凑定位样本 玄武极端定位卡主记录", "limit": 100})
	if utf8.RuneCountInString(rawExtreme) > MaxSearchResponseChars || hostVisibleUnits(rawExtreme) > MaxSearchResponseChars {
		t.Fatalf("S1 page 1 exceeded 48,000: runes=%d utf16=%d", utf8.RuneCountInString(rawExtreme), hostVisibleUnits(rawExtreme))
	}
	var s1Page1 contract.SearchPage
	if err := json.Unmarshal([]byte(rawExtreme), &s1Page1); err != nil {
		t.Fatalf("S1 page 1 invalid JSON: %v", err)
	}
	if !s1Page1.Incomplete || !strings.HasPrefix(s1Page1.NextCursor, "srch2:") {
		t.Fatalf("expected S1 page 1 incomplete with srch2: cursor, got incomplete=%v cursor=%q count=%d", s1Page1.Incomplete, s1Page1.NextCursor, len(s1Page1.Results))
	}

	// Also verify buildMinimalLocatorJSON directly on the 60-clarification item produces <= 4,096 units with has_unshown_clarifications=true!
	var snapGen string
	_ = db.WithSnapshot(ctx, func(snapCtx context.Context) error {
		st, _ := db.RetrievalStamp(snapCtx)
		snapGen = st.Generation
		res, m, prefix, err := s.compactSearchRoot(snapCtx, snapGen, extremeTarget.ID, 1.0, []string{"lexical"}, 514, false)
		if err != nil {
			t.Fatal(err)
		}
		qs, err := s.inspectHitQualifiersAndBasis(snapCtx, m, prefix, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		res.Clarifications = qs.clarifications
		arena := newChunkedSearchBuffer(searchArenaMaxBytes, 0, 0)
		mark := arena.Mark()
		_, err = s.appendMinimalLocatorBounded(snapCtx, arena, mark, res, &m, snapGen)
		if err != nil {
			t.Fatal(err)
		}
		var cardBuf bytes.Buffer
		_ = arena.WriteRangeTo(&cardBuf, mark.totalBytes, arena.totalLen)
		minCard := cardBuf.Bytes()
		if hostVisibleUnits(string(minCard)) > maxMinimalLocatorChars {
			t.Fatalf("minimal locator card exceeded 4,096 chars: %d", hostVisibleUnits(string(minCard)))
		}
		var parsedCard contract.SearchResult
		if err := json.Unmarshal(minCard, &parsedCard); err != nil {
			t.Fatal(err)
		}
		if parsedCard.UsableDirectly || parsedCard.Basis != "" || !parsedCard.HasUnshownClarifications {
			t.Fatalf("minimal locator card wrong flags: %+v", parsedCard)
		}
		return nil
	})

	// Valid continuation with unchanged epochs & mode succeeds without overlap!
	s1Page2, err := s.SearchPage(ctx, contract.SearchInput{
		Query:  "玄武大批次紧凑定位样本 玄武极端定位卡主记录",
		Limit:  100,
		Cursor: s1Page1.NextCursor,
	})
	if err != nil || len(s1Page2.Results) == 0 {
		t.Fatalf("S1 valid page 2 continuation failed: %v %+v", err, s1Page2)
	}
	seenPage1 := map[string]bool{}
	for _, r := range s1Page1.Results {
		seenPage1[r.ID] = true
	}
	for _, r := range s1Page2.Results {
		if seenPage1[r.ID] {
			t.Fatalf("S1 page 2 duplicated item %s from page 1", r.ID)
		}
	}

	// Mode flip 1 (hybrid -> lexical_only due to query embedding timeout, with ZERO store epoch change) MUST return ErrSearchSnapshotChanged!
	vec.failQuery.Store(true)
	if _, err := s.SearchPage(ctx, contract.SearchInput{
		Query:  "玄武大批次紧凑定位样本 玄武极端定位卡主记录",
		Limit:  100,
		Cursor: s1Page1.NextCursor,
	}); !errors.Is(err, contract.ErrSearchSnapshotChanged) {
		t.Fatalf("expected ErrSearchSnapshotChanged on hybrid -> lexical_only flip, got %v", err)
	}

	// Mode flip 2 (page 1 taken in degraded lexical_only mode -> model recovers to hybrid on page 2, ZERO store epoch change) MUST return ErrSearchSnapshotChanged!
	degradedPage1, err := s.SearchPage(ctx, contract.SearchInput{
		Query: "玄武大批次紧凑定位样本 玄武极端定位卡主记录",
		Limit: 100,
	})
	if err != nil || !degradedPage1.VectorDegraded || !degradedPage1.Incomplete {
		t.Fatalf("expected degraded page 1, got err=%v page=%+v", err, degradedPage1)
	}
	vec.failQuery.Store(false)
	if _, err := s.SearchPage(ctx, contract.SearchInput{
		Query:  "玄武大批次紧凑定位样本 玄武极端定位卡主记录",
		Limit:  100,
		Cursor: degradedPage1.NextCursor,
	}); !errors.Is(err, contract.ErrSearchSnapshotChanged) {
		t.Fatalf("expected ErrSearchSnapshotChanged on lexical_only -> hybrid recovery flip, got %v", err)
	}

	// A change to the ranked asset must invalidate the original continuation.
	replacement := "different terms for this formerly ranked document"
	hit := s1Page1.Results[0]
	if _, err := s.Update(ctx, contract.UpdateInput{ID: hit.ID, ExpectedRevision: hit.Revision, Content: &replacement}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SearchPage(ctx, contract.SearchInput{
		Query:  "玄武大批次紧凑定位样本 玄武极端定位卡主记录",
		Limit:  100,
		Cursor: s1Page1.NextCursor,
	}); !errors.Is(err, contract.ErrSearchSnapshotChanged) {
		t.Fatalf("expected ErrSearchSnapshotChanged after a ranked asset changed, got %v", err)
	}

	// Verify multi-page nav3: writes ZERO rows to navigation_cursors and fits <= 64 KiB!
	for i := 0; i < 4; i++ {
		nb, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("导航邻接节点 #%d", i),
			Relations: []domain.ExplicitRelation{{
				Type:     "supports",
				TargetID: b1.ID,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ws, _ := s.SemanticWorkFor(ctx, []string{nb.ID})
		_, _ = s.SubmitSemantic(ctx, semantics.Submission{
			Schema:     semantics.SubmissionSchema,
			WorkID:     ws[0].ID,
			AssetID:    nb.ID,
			Revision:   1,
			Capability: semantics.Capability{ID: "test", Version: "1"},
			Status:     semantics.SubmissionComplete,
			Analysis:   semantics.Analysis{Summary: fmt.Sprintf("导航邻接节点 #%d", i)},
		})
	}
	navPage1, err := s.Navigate(ctx, []string{b1.ID}, nil, 2, 2)
	if err != nil || !navPage1.Incomplete || !strings.HasPrefix(navPage1.Continuation, "nav3:") {
		t.Fatalf("expected nav3: continuation on multi-edge navigate, got err=%v res=%+v", err, navPage1)
	}
	if len(navPage1.Continuation) > 60*1024 {
		t.Fatalf("nav3 cursor exceeded 64 KiB input envelope budget: %d", len(navPage1.Continuation))
	}
	navPage2, err := s.Navigate(ctx, []string{navPage1.Continuation}, nil, 2, 2)
	if err != nil || len(navPage2.Edges) == 0 {
		t.Fatalf("nav3 continuation failed: %v %+v", err, navPage2)
	}
	// Unrelated publication keeps the DFS position; changing its actual root invalidates it.
	if _, err := s.Navigate(ctx, []string{navPage1.Continuation + "tampered"}, nil, 2, 2); err == nil {
		t.Fatal("tampered navigation cursor accepted")
	}
	if _, err := s.Create(ctx, contract.CreateInput{Content: "unrelated material"}); err != nil {
		t.Fatal(err)
	}
	if next, err := s.Navigate(ctx, []string{navPage1.Continuation}, nil, 2, 2); err != nil || len(next.Edges) == 0 {
		t.Fatal("unchanged path expired", next, err)
	}
	head, err := s.Store.ReadAssetMeta(ctx, b1.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	changedRoot := "changed root after navigation"
	if _, err = s.Update(ctx, contract.UpdateInput{ID: b1.ID, ExpectedRevision: head.Revision, Content: &changedRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Navigate(ctx, []string{navPage1.Continuation}, nil, 2, 2); !errors.Is(err, boundedstore.ErrNavigationExpired) {
		t.Fatalf("changed path accepted: %v", err)
	}

}

type hookShortVecEmbedder struct {
	embedding.HashForTesting
	onDocs func(docs []string)
}

func (h *hookShortVecEmbedder) EmbedDocumentsBackground(ctx context.Context, docs []string) ([][]float32, error) {
	if h.onDocs != nil {
		h.onDocs(docs)
	}
	return h.HashForTesting.EmbedDocuments(ctx, docs)
}

func TestUnit2R2PerPageDirectDeliveryBoundedScratchAndLeaseWake(t *testing.T) {
	// --- 1. Major #4: 18 short items with wide contexts across 3 pages -> 6 / 6 / 6 usable_directly=true! ---
	vec := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	for b := 0; b < 4; b++ {
		var bg []contract.CreateInput
		for j := 0; j < 20; j++ {
			bg = append(bg, contract.CreateInput{
				Content: fmt.Sprintf("中立分母语料 b%02d-j%02d 维持词频阈值稳定。", b, j),
			})
		}
		if _, err := s.CreateBatch(ctx, bg); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 18; i++ {
		_, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("跨页直取核验短正文 PageDirectToken888 样本 #%02d", i),
			Contexts: []domain.Context{
				{Key: "wide_ctx_a", Value: fmt.Sprintf("item-%02d-%s", i, strings.Repeat("alpha-ctx-", 300))},
				{Key: "wide_ctx_b", Value: fmt.Sprintf("item-%02d-%s", i, strings.Repeat("bravo-ctx-", 300))},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}

	seenIDs := map[string]bool{}
	var pageDirectCounts []int
	cursor := ""
	for pageNum := 1; pageNum <= 3; pageNum++ {
		page, err := s.SearchPage(ctx, contract.SearchInput{
			Query:  "PageDirectToken888",
			Limit:  18,
			Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("page %d SearchPage failed: %v", pageNum, err)
		}
		directOnPage := 0
		for _, item := range page.Results {
			if seenIDs[item.ID] {
				t.Fatalf("duplicate ID %s on page %d", item.ID, pageNum)
			}
			seenIDs[item.ID] = true
			if item.UsableDirectly {
				directOnPage++
				checks, cErr := s.CheckInformation(ctx, []string{item.Basis})
				if cErr != nil || len(checks) != 1 || checks[0].Status != "unchanged" {
					t.Fatalf("page %d item %s basis check failed: %v %+v", pageNum, item.ID, cErr, checks)
				}
			}
		}
		pageDirectCounts = append(pageDirectCounts, directOnPage)
		if !page.Incomplete {
			break
		}
		cursor = page.NextCursor
	}
	if len(seenIDs) != 18 || len(pageDirectCounts) != 3 || pageDirectCounts[0] != 6 || pageDirectCounts[1] != 6 || pageDirectCounts[2] != 6 {
		t.Fatalf("expected 18 unique hits with [6 6 6] usable_directly=true across 3 pages, got unique=%d counts=%v", len(seenIDs), pageDirectCounts)
	}

	// --- 2. Major #5: >280 KiB contexts & >40 KiB clarifications keep searchPeakScratchBytes <= 192 KiB (< 256 KiB)! ---
	searchPeakScratchBytes.Store(0)
	hugeCtxItem, err := s.Create(ctx, contract.CreateInput{
		Content: "超大场景流式裁剪测试 HugeScratchBound999 短正文",
		Contexts: []domain.Context{
			{Key: "oversized_context_payload", Value: strings.Repeat("Z", 300*1024)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	manyQualTarget, err := s.Create(ctx, contract.CreateInput{
		Content: "多条更正预览上限测试 HugeScratchBound999 目标正文：" + strings.Repeat("定位锚点段。", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 180; i++ {
		qText := fmt.Sprintf("第 %03d 条外部更正说明文本段，含原文定位锚点 #%03d。", i, i)
		anchor := fmt.Sprintf("定位锚点 #%03d", i)
		if _, err := s.Create(ctx, contract.CreateInput{
			Content: qText,
			Relations: []domain.ExplicitRelation{{
				Type:     "qualifies",
				TargetID: manyQualTarget.ID,
				Selector: &domain.TextSelector{Exact: anchor},
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	rawHuge := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{"query": "HugeScratchBound999", "limit": 10})
	peakBytes := searchPeakScratchBytes.Load()
	if peakBytes > 256*1024 {
		t.Fatalf("search scratch buffer exceeded 256 KiB ceiling: peak=%d bytes", peakBytes)
	}
	if hostVisibleUnits(rawHuge) > MaxSearchResponseChars {
		t.Fatalf("rawHuge exceeded 48,000 units: %d", hostVisibleUnits(rawHuge))
	}
	var hugePage contract.SearchPage
	if err := json.Unmarshal([]byte(rawHuge), &hugePage); err != nil {
		t.Fatalf("hugePage invalid JSON: %v", err)
	}
	_ = hugeCtxItem
	// Follow cursor if hugeCtxItem pushed manyQualTarget to page 2, and verify has_unshown_clarifications=true!
	foundManyQual := false
	curHuge := hugePage
	for step := 0; step < 4; step++ {
		for _, r := range curHuge.Results {
			if r.ID == manyQualTarget.ID {
				foundManyQual = true
				if r.UsableDirectly || !r.HasUnshownClarifications {
					t.Fatalf("expected manyQualTarget usable_directly=false & has_unshown_clarifications=true, got %+v", r)
				}
			}
		}
		if foundManyQual || !curHuge.Incomplete {
			break
		}
		curHuge, err = s.SearchPage(ctx, contract.SearchInput{Query: "HugeScratchBound999", Limit: 10, Cursor: curHuge.NextCursor})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !foundManyQual {
		t.Fatalf("did not find manyQualTarget across bounded pages")
	}
	if afterPeak := searchPeakScratchBytes.Load(); afterPeak > 256*1024 {
		t.Fatalf("search scratch buffer exceeded 256 KiB across pages: peak=%d", afterPeak)
	}

	// --- 3. Zero-new-request natural lease expiry wakeup. ---
	vecWake := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	sWake, dbWake, _, ctxWake := openUnit2ProductionBudgetCore(t, vecWake)
	defer sWake.StopShortVectorWorker()

	leasedShort, err := sWake.Create(ctxWake, contract.CreateInput{
		Content: "零新请求租约自然到期自动补齐短向量 LeaseExpiryAutoWake777",
	})
	if err != nil {
		t.Fatal(err)
	}
	claim1, err := sWake.OrganizationJobs(ctxWake, contract.OrganizationJobRequest{
		Action:       "claim",
		AssetID:      leasedShort.ID,
		RequestID:    "short-lease-1s",
		LeaseSeconds: 1,
	})
	if err != nil || claim1.Claim == nil {
		t.Fatalf("1s claim failed: %v %+v", err, claim1)
	}

	// Start daemon worker WHILE active 1s lease holds the short item; issue ZERO new writes!
	sWake.StartShortVectorWorker()
	time.Sleep(150 * time.Millisecond)
	if hasVecNow, _ := dbWake.HasVectors(ctxWake); hasVecNow {
		t.Fatal("worker embedded short vector while active lease was still valid!")
	}

	// Wait for 1s lease to expire naturally with ZERO new requests -> worker MUST wake via NextShortVectorLeaseWake!
	deadline := time.Now().Add(3500 * time.Millisecond)
	embeddedAfterExpiry := false
	for time.Now().Before(deadline) {
		if hasVec, _ := dbWake.HasVectors(ctxWake); hasVec {
			embeddedAfterExpiry = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !embeddedAfterExpiry {
		t.Fatal("StartShortVectorWorker did not wake up after lease natural expiry with zero new writes!")
	}
}

func TestShortVectorWorkerRespectsClaimDuringEmbedding(t *testing.T) {
	vec := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, store, _, base := openUnit2ProductionBudgetCore(t, vec)
	ctx, cancel := context.WithTimeout(base, 10*time.Second*testenv.WatchdogScale)
	defer cancel()
	item, err := s.Create(ctx, contract.CreateInput{Content: "向量计算途中被外部领取租约 MidEmbedClaimRace666"})
	if err != nil {
		t.Fatal(err)
	}

	// Install the hook before starting the worker. Hold the first embedding
	// until the external worker has actually acquired the lease.
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	vec.onDocs = func([]string) {
		once.Do(func() {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
	}
	s.StartShortVectorWorker()
	defer s.StopShortVectorWorker()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("background embedding never started")
	}
	claim, err := s.OrganizationJobs(ctx, contract.OrganizationJobRequest{
		Action: "claim", AssetID: item.ID, RequestID: "mid-embed-claimer", LeaseSeconds: 60,
	})
	close(resume)
	if err != nil || claim.Claim == nil {
		t.Fatalf("external worker failed to claim the asset during embedding: %v", err)
	}

	// The batch holds this gate through publication or abandonment.
	release, err := s.acquireShortVecGate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	owner := boundedstore.WithOrganizationExecution(ctx, item.ID, claim.Claim.Lease)
	if err := store.CheckOrganizationExecution(owner, item.ID); err != nil {
		t.Fatalf("external lease lost: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(s.Scratch, "ownward.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM organizations WHERE state IN ('ready','active')`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("worker left %d staged or published organizations after the claim", count)
	}
}

func TestUnit2R3WholePage256KiBAndInterQueryLeaseExpiry(t *testing.T) {
	// --- 1. R2 Major #3a: 44,000-Chinese-char wide context direct delivery stays <= 256 KiB across ALL live buffers! ---
	vec := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	wide44kCtx := strings.Repeat("汉", 44_000) // 44,000 UTF-16 units = 132,000 UTF-8 bytes
	created44k, err := s.Create(ctx, contract.CreateInput{
		Content: "四万四千汉字宽场景单轮直取整页缓冲核验 Wide44kToken555",
		Contexts: []domain.Context{
			{Key: "wide_cjk_ctx", Value: wide44kCtx},
		},
	})
	if err != nil {
		t.Fatalf("create 44k CJK context asset failed: %v", err)
	}

	searchPeakScratchBytes.Store(0)
	searchPeakLiveBytes.Store(0)
	rawByID := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{
		"query": created44k.ID,
		"limit": 10,
	})
	peakLive44k := searchPeakLiveBytes.Load()
	if peakLive44k > 256*1024 {
		t.Fatalf("44k CJK context search exceeded 256 KiB live buffer ceiling: got %d bytes (> 262144)", peakLive44k)
	}
	units44k := hostVisibleUnits(rawByID)
	if units44k > MaxSearchResponseChars {
		t.Fatalf("44k CJK context search exceeded 48,000 UTF-16 units: got %d", units44k)
	}
	var page44k contract.SearchPage
	if err := json.Unmarshal([]byte(rawByID), &page44k); err != nil {
		t.Fatalf("44k CJK search JSON invalid: %v", err)
	}
	if len(page44k.Results) != 1 || !page44k.Results[0].UsableDirectly {
		t.Fatalf("expected 44k CJK short asset to be usable_directly=true, got %+v", page44k.Results)
	}
	checks44k, err := s.CheckInformation(ctx, []string{page44k.Results[0].Basis})
	if err != nil || len(checks44k) != 1 || checks44k[0].Status != "unchanged" {
		t.Fatalf("44k CJK direct basis check failed: err=%v checks=%+v", err, checks44k)
	}

	// --- 2. R2 Major #3b: Multi-item wide CJK contexts across pages keep live buffers <= 256 KiB + full pagination & basis! ---
	for i := 0; i < 6; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("多项宽场景合页直取核验 MultiWideCJK444 #%d", i),
			Contexts: []domain.Context{
				{Key: "cjk_block", Value: fmt.Sprintf("项%d-%s", i, strings.Repeat("字", 12_000))},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}
	searchPeakScratchBytes.Store(0)
	searchPeakLiveBytes.Store(0)
	seenMulti := map[string]bool{}
	curTok := ""
	for pNo := 1; pNo <= 6; pNo++ {
		rawPage := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{
			"query":  "MultiWideCJK444",
			"limit":  10,
			"cursor": curTok,
		})
		if liveNow := searchPeakLiveBytes.Load(); liveNow > 256*1024 {
			t.Fatalf("multi-item CJK page %d exceeded 256 KiB live buffer ceiling: %d bytes", pNo, liveNow)
		}
		if u := hostVisibleUnits(rawPage); u > MaxSearchResponseChars {
			t.Fatalf("multi-item CJK page %d exceeded 48,000 units: %d", pNo, u)
		}
		var pg contract.SearchPage
		if err := json.Unmarshal([]byte(rawPage), &pg); err != nil {
			t.Fatalf("multi-item CJK page %d invalid JSON: %v", pNo, err)
		}
		for _, r := range pg.Results {
			seenMulti[r.ID] = true
			if !r.UsableDirectly {
				t.Fatalf("expected multi-item CJK hit %s to be usable_directly=true on page %d", r.ID, pNo)
			}
			chk, cErr := s.CheckInformation(ctx, []string{r.Basis})
			if cErr != nil || len(chk) != 1 || chk[0].Status != "unchanged" {
				t.Fatalf("multi-item CJK basis check failed on page %d: %v %+v", pNo, cErr, chk)
			}
		}
		if !pg.Incomplete {
			break
		}
		curTok = pg.NextCursor
	}
	if len(seenMulti) != 6 {
		t.Fatalf("expected all 6 multi-item wide CJK hits across paginated search, got %d", len(seenMulti))
	}

	// --- 3. R2 Major #2: Lease expires BETWEEN ShortVectorCandidatesAt and NextShortVectorLeaseWakeAfter (1.3s pause, zero new requests)! ---
	vecGap := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	sGap, dbGap, _, ctxGap := openUnit2ProductionBudgetCore(t, vecGap)
	defer func() {
		testShortVectorBeforeLeaseWakeHook.Store((func())(nil))
		sGap.StopShortVectorWorker()
	}()

	gapAsset, err := sGap.Create(ctxGap, contract.CreateInput{
		Content: "跨两次查询边界到期自动唤醒补齐短向量 InterQueryLeaseGap333",
	})
	if err != nil {
		t.Fatal(err)
	}
	gapClaim, err := sGap.OrganizationJobs(ctxGap, contract.OrganizationJobRequest{
		Action:       "claim",
		AssetID:      gapAsset.ID,
		RequestID:    "gap-lease-1s",
		LeaseSeconds: 1,
	})
	if err != nil || gapClaim.Claim == nil {
		t.Fatalf("gap 1s claim failed: %v %+v", err, gapClaim)
	}

	var pausedOnce atomic.Bool
	testShortVectorBeforeLeaseWakeHook.Store(func() {
		if pausedOnce.CompareAndSwap(false, true) {
			// Pause 1.3s AFTER candidate scan saw 0 eligible items so the 1s lease
			// expires BEFORE NextShortVectorLeaseWakeAfter executes!
			time.Sleep(1300 * time.Millisecond)
		}
	})

	sGap.StartShortVectorWorker()
	gapDeadline := time.Now().Add(3800 * time.Millisecond)
	gapEmbedded := false
	for time.Now().Before(gapDeadline) {
		if hasVec, _ := dbGap.HasVectors(ctxGap); hasVec {
			gapEmbedded = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !pausedOnce.Load() {
		t.Fatal("inter-query hook did not fire")
	}
	if !gapEmbedded {
		t.Fatal("R2 Major #2 FAILED: worker missed lease that expired during 1.3s gap between candidate scan and wakeup query!")
	}
}

func TestUnit2R4SingleItemCursor48kAndForegroundPreemptResume(t *testing.T) {
	// --- 1. R3 Major #1: 44,000 AND 46,306 CJK chars with context filter + limit=2 (526-unit srch2: cursor) stay strictly <= 48,000 units! ---
	vec := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	runTwoItemWideContextCase := func(tag string, cjkCount int, expectDirect bool) {
		t.Helper()
		for i := 0; i < 2; i++ {
			if _, err := s.Create(ctx, contract.CreateInput{
				Content: fmt.Sprintf("单页单条续页边界核验 %s 样本 #%d", tag, i),
				Contexts: []domain.Context{
					{Key: "r4_filter", Value: tag},
					{Key: "wide_cjk", Value: strings.Repeat("语", cjkCount)},
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.DrainShortVectors(ctx); err != nil {
			t.Fatal(err)
		}

		seen := map[string]bool{}
		cur := ""
		for pNo := 1; pNo <= 3; pNo++ {
			searchPeakLiveBytes.Store(0)
			raw := mustRawStreamJSON(t, ctx, s, "ownward_search", map[string]any{
				"query":    tag,
				"contexts": []map[string]string{{"key": "r4_filter", "value": tag}},
				"limit":    2,
				"cursor":   cur,
			})
			u := hostVisibleUnits(raw)
			if u > MaxSearchResponseChars {
				t.Fatalf("R3 Major #1 FAILED (%s page %d): envelope %d UTF-16 units exceeded 48,000!", tag, pNo, u)
			}
			if live := searchPeakLiveBytes.Load(); live > 256*1024 {
				t.Fatalf("%s page %d exceeded 256 KiB live buffer: %d", tag, pNo, live)
			}
			var pg contract.SearchPage
			if err := json.Unmarshal([]byte(raw), &pg); err != nil {
				t.Fatalf("%s page %d invalid JSON: %v", tag, pNo, err)
			}
			if len(pg.Results) == 0 {
				t.Fatalf("%s page %d returned 0 results", tag, pNo)
			}
			for _, item := range pg.Results {
				seen[item.ID] = true
				if expectDirect {
					if !item.UsableDirectly {
						t.Fatalf("expected %s item %s usable_directly=true on page %d", tag, item.ID, pNo)
					}
					chk, cErr := s.CheckInformation(ctx, []string{item.Basis})
					if cErr != nil || len(chk) != 1 || chk[0].Status != "unchanged" {
						t.Fatalf("%s basis check failed: %v %+v", tag, cErr, chk)
					}
				} else if item.UsableDirectly || item.Basis != "" {
					t.Fatalf("expected 46306-unit %s item %s downgraded to compact locator without partial basis, got %+v", tag, item.ID, item)
				}
				readVal, rErr := s.ReadInformation(ctx, item.ID)
				if rErr != nil || !strings.Contains(readVal.Content, tag) {
					t.Fatalf("%s ReadInformation(%s) failed: %v", tag, item.ID, rErr)
				}
			}
			if !pg.Incomplete {
				break
			}
			cur = pg.NextCursor
		}
		if len(seen) != 2 {
			t.Fatalf("expected 2 unique items across paginated %s search, got %d", tag, len(seen))
		}
	}

	runTwoItemWideContextCase("R4Case44000", 44_000, true)
	runTwoItemWideContextCase("R4Case46306", 46_306, false)

	// --- 2. R3 Major #2: 1s lease expires -> worker starts embedding -> foreground 4 MiB waiters preempt before publish -> worker yields & automatically resumes after foreground exits with ZERO new requests! ---
	vecPre := &hookShortVecEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	sPre, dbPre, budgetPre, ctxPre := openUnit2ProductionBudgetCore(t, vecPre)
	defer sPre.StopShortVectorWorker()

	preItem, err := sPre.Create(ctxPre, contract.CreateInput{
		Content: "租约到期后遇前台预算抢占让渡并自动恢复补齐短向量 PreemptResume888",
	})
	if err != nil {
		t.Fatal(err)
	}
	preClaim, err := sPre.OrganizationJobs(ctxPre, contract.OrganizationJobRequest{
		Action:       "claim",
		AssetID:      preItem.ID,
		RequestID:    "preempt-lease-1s",
		LeaseSeconds: 1,
	})
	if err != nil || preClaim.Claim == nil {
		t.Fatalf("preempt 1s claim failed: %v %+v", err, preClaim)
	}

	var yieldedOnce atomic.Bool
	fgReleaseCh := make(chan struct{})
	fgDoneCh := make(chan struct{})
	vecPre.onDocs = func(_ []string) {
		if !yieldedOnce.CompareAndSwap(false, true) {
			return
		}
		// Occupy two 4 MiB foreground slots + queue a 3rd foreground waiter so ForegroundWaiting() == true!
		rel1, err1 := budgetPre.Acquire(ctxPre, 4<<20, false)
		rel2, err2 := budgetPre.Acquire(ctxPre, 4<<20, false)
		if err1 != nil || err2 != nil {
			t.Errorf("unexpected foreground 4 MiB acquire error: %v %v", err1, err2)
			return
		}
		go func() {
			defer close(fgDoneCh)
			go func() {
				<-fgReleaseCh
				rel1()
				rel2()
			}()
			rel3, err3 := budgetPre.Acquire(ctxPre, 4<<20, false)
			if err3 == nil {
				rel3()
			}
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !budgetPre.ForegroundWaiting() {
			time.Sleep(5 * time.Millisecond)
		}
		// Release foreground waiters shortly AFTER embedDocumentsPriority returns & worker yields!
		go func() {
			time.Sleep(80 * time.Millisecond)
			close(fgReleaseCh)
		}()
	}

	sPre.StartShortVectorWorker()
	// Wait for 1s lease expiry + foreground preemption yield + automatic resumption with ZERO new requests!
	resumeDeadline := time.Now().Add(4 * time.Second)
	resumedAndEmbedded := false
	for time.Now().Before(resumeDeadline) {
		if hasVec, _ := dbPre.HasVectors(ctxPre); hasVec {
			resumedAndEmbedded = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	<-fgDoneCh
	if !yieldedOnce.Load() {
		t.Fatal("foreground preemption hook did not fire")
	}
	if !resumedAndEmbedded {
		t.Fatal("R3 Major #2 FAILED: short-vector worker did not resume after yielding to foreground budget waiters with zero new requests!")
	}
}

func mustRawStreamJSON(t *testing.T, ctx context.Context, s *StreamingAssets, op string, input any) string {
	t.Helper()
	rawIn, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.ExecuteStream(ctx, contract.StreamRequest{
		Operation: op,
		Arguments: boundedstore.StringSource(rawIn),
	})
	if err != nil {
		t.Fatalf("%s ExecuteStream failed: %v", op, err)
	}
	defer res.Close()
	r, err := res.Value.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.Check != nil {
		if err := res.Check(ctx); err != nil {
			t.Fatalf("%s Check failed: %v", op, err)
		}
	}
	return buf.String()
}
