package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestVectorFailureStillAdvancesIndependentAssets(t *testing.T) {
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}}
	s, _, ctx := openTestStreamingCore(t, vec)
	var ids []string
	for _, text := range []string{"first asset", "second asset"} {
		m, err := s.Create(ctx, contract.CreateInput{Content: text})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	if ids[0] > ids[1] {
		ids[0], ids[1] = ids[1], ids[0]
	}
	failure := errors.New("model rejected this input")
	vec.calls.Store(0)
	vec.onEmbed = func(n int) error {
		if n == 1 {
			return failure
		}
		return nil
	}
	err := s.DrainShortVectors(ctx)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), ids[0]) {
		t.Fatalf("missing failed asset or original cause: %v", err)
	}
	for i, want := range []string{"indexing", "local_vector_ready"} {
		state, err := s.Organization(ids[i])
		if err != nil || state.Status != want {
			t.Fatalf("%s: got %v, %v; want %s", ids[i], state, err, want)
		}
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := s.Organization(ids[0])
	if err != nil || state.Status != "local_vector_ready" {
		t.Fatalf("recovered input still pending: %v, %v", state, err)
	}
}

type gatedPauseEmbedder struct {
	embedding.HashForTesting
	entered  chan struct{}
	release  <-chan struct{}
	once     sync.Once
	mu       sync.Mutex
	seenDocs map[string]int
	inFlight atomic.Int32
}

func (g *gatedPauseEmbedder) EmbedDocumentsBackground(ctx context.Context, docs []string) ([][]float32, error) {
	g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	if g.entered != nil {
		g.once.Do(func() { close(g.entered) })
	}
	if g.release != nil {
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	g.mu.Lock()
	if g.seenDocs == nil {
		g.seenDocs = make(map[string]int)
	}
	for _, d := range docs {
		g.seenDocs[d]++
	}
	g.mu.Unlock()
	return g.HashForTesting.EmbedDocuments(ctx, docs)
}

func TestUnit3ShortVectorSingleBatchGateNoDuplicateAndCancel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	vec := &gatedPauseEmbedder{
		HashForTesting: embedding.HashForTesting{Dimensions: 512},
		entered:        entered,
		release:        release,
	}
	s, db, _, ctx := openUnit2ProductionBudgetCore(t, vec)
	defer s.StopShortVectorWorker()

	docText := "单令牌门防重复推理与可取消排空验证样本 GateUnique001"
	made, err := s.Create(ctx, contract.CreateInput{Content: docText})
	if err != nil {
		t.Fatal(err)
	}

	s.StartShortVectorWorker()
	<-entered // Worker holds shortVecGate inside processShortVectorMicroBatchAt!

	// 1. A waiter whose context cancels MUST return promptly without hanging until release!
	cancelWaitCtx, cancelWait := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelWait()
	t0 := time.Now()
	errCanceled := s.DrainShortVectors(cancelWaitCtx)
	if errCanceled == nil || time.Since(t0) > 400*time.Millisecond {
		t.Fatalf("expected cancelled DrainShortVectors waiter to exit promptly on ctx.Done(), err=%v elapsed=%v", errCanceled, time.Since(t0))
	}

	// 2. Concurrent uncancelled DrainShortVectors (`maintain`) waits on the gate,
	// does NOT duplicate inference, and returns only after vector is published and 0 batches are in flight!
	drainDone := make(chan error, 1)
	go func() {
		drainDone <- s.DrainShortVectors(ctx)
	}()
	time.Sleep(25 * time.Millisecond)
	close(release)

	if err := <-drainDone; err != nil {
		t.Fatalf("DrainShortVectors failed: %v", err)
	}
	if inFlight := vec.inFlight.Load(); inFlight != 0 {
		t.Fatalf("expected 0 in-flight short-vector batches when DrainShortVectors returned, got %d", inFlight)
	}
	vec.mu.Lock()
	calls := vec.seenDocs[docText]
	vec.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected asset %s to be embedded exactly once across worker + DrainShortVectors, got %d", made.ID, calls)
	}
	hasVec, err := db.HasVectors(ctx)
	if err != nil || !hasVec {
		t.Fatalf("expected published vector after DrainShortVectors: hasVec=%v err=%v", hasVec, err)
	}
}

func TestReadDoesNotWaitForBackgroundVector(t *testing.T) {
	vec := &gatedPauseEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}, entered: make(chan struct{}), release: make(chan struct{})}
	s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)
	item, err := s.Create(ctx, contract.CreateInput{Content: "SlowColdLexical999"})
	if err != nil {
		t.Fatal(err)
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.DrainShortVectors(worker) }()
	defer func() { cancel(); <-done }()
	select {
	case <-vec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no background work")
	}
	query, end := context.WithTimeout(ctx, 2*time.Second)
	defer end()
	hits, err := s.Search(query, contract.SearchInput{Query: "SlowColdLexical999", Limit: 5})
	if err != nil || len(hits) == 0 || hits[0].ID != item.ID {
		t.Fatal("lexical search delayed", err)
	}
	r, err := s.Read(query, item.ID)
	if err != nil || r.Content != "SlowColdLexical999" {
		t.Fatal("exact read delayed", err)
	}
}

type barrierQueryEmbedder struct {
	embedding.HashForTesting
	arrived atomic.Int32
	bothIn  chan struct{}
	once    sync.Once
}

func (b *barrierQueryEmbedder) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	if b.arrived.Add(1) >= 2 {
		b.once.Do(func() { close(b.bothIn) })
	}
	select {
	case <-b.bothIn:
	case <-time.After(150 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.HashForTesting.EmbedQuery(ctx, q)
}

func TestUnit3DualSnapshotVisitQualifiersNoDeadlock(t *testing.T) {
	vec := &barrierQueryEmbedder{
		HashForTesting: embedding.HashForTesting{Dimensions: 512},
		bothIn:         make(chan struct{}),
	}
	s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)

	base, err := s.Create(ctx, contract.CreateInput{Content: "双读快照并发更正回调核验基准记录 DualSnapTarget777"})
	if err != nil {
		t.Fatal(err)
	}
	qual, err := s.Create(ctx, contract.CreateInput{
		Content: "针对基准记录的外部更正 DualSnapQualifier777",
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: base.ID,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DrainShortVectors(ctx); err != nil {
		t.Fatal(err)
	}

	// Run 8 rounds of simultaneous dual SearchPage calls (both occupying Store's 2 readers and calling VisitQualifiers).
	for round := 0; round < 8; round++ {
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for worker := 0; worker < 2; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				page, sErr := s.SearchPage(callCtx, contract.SearchInput{
					Query: "DualSnapTarget777 DualSnapQualifier777",
					Limit: 10,
				})
				if sErr != nil {
					errs <- sErr
					return
				}
				found := false
				for _, r := range page.Results {
					if r.ID == base.ID {
						found = true
						if r.UsableDirectly || len(r.Clarifications) == 0 || r.Clarifications[0].SourceID != qual.ID {
							errs <- fmt.Errorf("unexpected qualifier state on %+v", r)
							return
						}
					}
				}
				if !found {
					errs <- fmt.Errorf("missing base asset in dual snapshot search")
				}
			}()
		}
		wg.Wait()
		cancel()
		close(errs)
		for e := range errs {
			t.Fatalf("round %d dual snapshot search failed or deadlocked: %v", round, e)
		}
	}
}

func TestUnit3RebuildBackgroundAdapterSingleChunkYield(t *testing.T) {
	var batchSizes []int
	vec := &hookShortVecEmbedder{
		HashForTesting: embedding.HashForTesting{Dimensions: 512},
		onDocs: func(docs []string) {
			batchSizes = append(batchSizes, len(docs))
		},
	}
	adapter := workerWindowEmbedder{VectorCapability: vec, owner: &StreamingAssets{}, background: true}
	inputs := []string{"chunk-a", "chunk-b", "chunk-c", "chunk-d"}
	out, err := adapter.EmbedDocuments(context.Background(), inputs)
	if err != nil || len(out) != 4 {
		t.Fatalf("expected 4 embeddings, got len=%d err=%v", len(out), err)
	}
	if len(batchSizes) != 4 {
		t.Fatalf("expected 4 single-chunk background calls, got batchSizes=%v", batchSizes)
	}
	for i, sz := range batchSizes {
		if sz != 1 {
			t.Fatalf("call %d expected batch size 1, got %d", i, sz)
		}
	}
}

func TestUnit3ForegroundSearchBurstGraceAndFairness(t *testing.T) {
	var bgCalls atomic.Int32
	vec := &hookShortVecEmbedder{
		HashForTesting: embedding.HashForTesting{Dimensions: 512},
		onDocs: func(_ []string) {
			bgCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
		},
	}
	s, db, _, ctx := openUnit2ProductionBudgetCore(t, vec)
	defer s.StopShortVectorWorker()

	for i := 0; i < 12; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{
			Content: fmt.Sprintf("前台微突发尾窗防抢槽验证样本 BurstItem%02d", i+1),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Hold an active foreground search token and start background worker:
	// across back-to-back searches with 10ms gaps (within the search grace period), background yields!
	leaveFirst := s.beginForegroundSearch()
	s.StartShortVectorWorker()
	for i := 0; i < 6; i++ {
		if i == 0 {
			leaveFirst()
		}
		time.Sleep(10 * time.Millisecond) // Simulates 6-12ms cross-process stdio/HTTP gap
		leave := s.beginForegroundSearch()
		_, err := s.SearchPage(ctx, contract.SearchInput{Query: "BurstItem01", Limit: 5})
		leave()
		if err != nil {
			t.Fatal(err)
		}
	}
	callsDuringShortBurst := bgCalls.Load()
	if callsDuringShortBurst > 1 {
		t.Fatalf("expected <=1 background batch during <300ms tight search burst, got %d", callsDuringShortBurst)
	}
	if s.fgSearchActive.Load() != 0 {
		t.Fatalf("expected fgSearchActive==0 after burst, got %d", s.fgSearchActive.Load())
	}

	// Once the tail grace elapses, background worker automatically resumes and drains all 12 items!
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		cands, cErr := db.BaseVectorCandidates(ctx, 16, "", time.Now().UnixMilli())
		if cErr == nil && len(cands) == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	rem, err := db.BaseVectorCandidates(ctx, 16, "", time.Now().UnixMilli())
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected background worker to drain all 12 items after burst ended, rem=%d err=%v", len(rem), err)
	}
}

func TestUnit3SemanticWorkRestoreAndPackedBlockReclaim(t *testing.T) {
	vec := embedding.HashForTesting{Dimensions: 512}
	makeSub := func(w semantics.Work) semantics.Submission {
		return semantics.Submission{
			Schema:     semantics.SubmissionSchema,
			WorkID:     w.ID,
			AssetID:    w.Asset.ID,
			Revision:   w.Asset.Revision,
			Capability: semantics.Capability{ID: "offline-unit3", Version: "1"},
			Status:     semantics.SubmissionComplete,
			Analysis:   semantics.Analysis{Summary: w.Asset.Content},
		}
	}
	makeStreaming := func(st *boundedstore.Store, v contract.VectorCapability, dir string, b *resourcebudget.Budget) *StreamingAssets {
		sa := &StreamingAssets{
			Store:            st,
			Budget:           b,
			Scratch:          dir,
			DiskBytes:        256 * resourcebudget.MiB,
			Embedder:         v,
			KernelGeneration: "kern-u3",
		}
		sa.BindRelatedCleanup()
		return sa
	}

	// 1. Packed-block B1 -> B2 sequential semantic organization (exact Sample C blocker repro):
	t.Run("packed_block_B1_then_B2", func(t *testing.T) {
		s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)
		a1, err := s.Create(ctx, contract.CreateInput{Content: "用户咖啡偏好：冰美式不加糖奶，15:00 后禁咖啡因。"})
		if err != nil {
			t.Fatal(err)
		}
		_ = a1
		a2, err := s.Create(ctx, contract.CreateInput{Content: "生产数据库连接配置 portcfgx：主库监听端口为 5432。"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create(ctx, contract.CreateInput{
			Content:   "端口更正 portcfgx：原记录 5432 已停用，现统一迁移至新端口 5433。",
			Relations: []domain.ExplicitRelation{{Type: "qualifies", TargetID: a2.ID}},
		}); err != nil {
			t.Fatal(err)
		}
		b1, err := s.Create(ctx, contract.CreateInput{Content: "星海集群网关策略 deeptopicz：入口熔断策略参见仲裁手册与核心阈值规范文档。"})
		if err != nil {
			t.Fatal(err)
		}
		b2, err := s.Create(ctx, contract.CreateInput{
			Content:   "星海集群仲裁节点联动手册 B2 deeptopicz：与网关策略协同工作。",
			Relations: []domain.ExplicitRelation{{Type: "supports", TargetID: b1.ID}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Maintain(ctx, false); err != nil {
			t.Fatalf("Maintain(false) failed: %v", err)
		}
		for _, id := range []string{b1.ID, b2.ID} {
			works, wErr := s.SemanticWorkFor(ctx, []string{id})
			if wErr != nil || len(works) != 1 {
				t.Fatalf("SemanticWorkFor(%s) failed: err=%v len=%d", id, wErr, len(works))
			}
			st, sErr := s.SubmitSemantic(ctx, makeSub(works[0]))
			if sErr != nil || st.Status != "organized" {
				t.Fatalf("SubmitSemantic(%s) failed: err=%v st=%+v", id, sErr, st)
			}
			// Step partial maintenance between B1 and B2 to exercise staged reclaim window.
			_, _ = s.Store.Maintain(ctx)
		}
	})

	// 2. Fresh store WITHOUT maintain positive control:
	t.Run("fresh_store_without_maintain", func(t *testing.T) {
		s, _, _, ctx := openUnit2ProductionBudgetCore(t, vec)
		b1, err := s.Create(ctx, contract.CreateInput{Content: "新鲜库直接组织 B1：策略说明。"})
		if err != nil {
			t.Fatal(err)
		}
		b2, err := s.Create(ctx, contract.CreateInput{
			Content:   "新鲜库直接组织 B2：协同说明。",
			Relations: []domain.ExplicitRelation{{Type: "supports", TargetID: b1.ID}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{b1.ID, b2.ID} {
			works, wErr := s.SemanticWorkFor(ctx, []string{id})
			if wErr != nil || len(works) != 1 {
				t.Fatalf("SemanticWorkFor(%s) without maintain failed: err=%v len=%d", id, wErr, len(works))
			}
			st, sErr := s.SubmitSemantic(ctx, makeSub(works[0]))
			if sErr != nil || st.Status != "organized" {
				t.Fatalf("SubmitSemantic(%s) failed: err=%v st=%+v", id, sErr, st)
			}
		}
	})

	// 3. Ordinary backup restore positive control (derived_state_mode='empty', 0 generations,
	//    no prior write and no short-vector worker): SemanticWorkFor bootstraps generation cleanly.
	t.Run("ordinary_restore_immediate_semantic_work", func(t *testing.T) {
		ctx := context.Background()
		srcDir := t.TempDir()
		budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
		if err != nil {
			t.Fatal(err)
		}
		initial := contract.ControlState{
			Schema:                 contract.UserControlStateSchema,
			Revision:               1,
			ActiveComposition:      "comp-u3",
			ActiveKernelGeneration: "kern-u3",
			InformationControl:     &contract.InformationControlState{SystemID: "sys-restore-u3"},
		}
		dc := boundedstore.CurrentDataContract("hash-test", vec.Space().ID, vec.Space().Dimensions)
		srcStore, err := boundedstore.OpenDeployment(ctx, srcDir, boundedstore.DeploymentOptions{
			Options:      boundedstore.Options{Budget: budget, PauseMaintenance: true},
			VectorSpace:  vec.Space().ID,
			DataContract: &dc,
			Initialize: func(ctx context.Context, st *boundedstore.Store, _ string) error {
				if _, e := st.OpenControlAuthority(ctx, initial, boundedstore.ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc}); e != nil {
					return e
				}
				return st.InitializeDeploymentSpace(ctx, vec.Space().ID)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srcStore.Close()
		authSrc, err := srcStore.BeginAccess(contract.WithInformationSystem(ctx, "sys-restore-u3"), "", contract.ManagePermission)
		if err != nil {
			t.Fatal(err)
		}
		srcSvc := makeStreaming(srcStore, vec, filepath.Join(srcDir, "scratch"), budget)
		created, err := srcSvc.Create(authSrc, contract.CreateInput{Content: strings.Repeat("长资料备份恢复后直接语义组织验证内容。", 24)})
		if err != nil {
			t.Fatal(err)
		}
		archivePath := filepath.Join(t.TempDir(), "ordinary-backup.zip")
		if err := srcStore.ExportArchive(authSrc, archivePath); err != nil {
			t.Fatalf("ExportArchive failed: %v", err)
		}

		dstDir := t.TempDir()
		dstBudget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := boundedstore.RestoreArchive(ctx, archivePath, dstDir, boundedstore.Options{Budget: dstBudget, PauseMaintenance: true}); err != nil {
			t.Fatalf("RestoreArchive failed: %v", err)
		}
		dstStore, err := boundedstore.OpenDeployment(ctx, dstDir, boundedstore.DeploymentOptions{
			Options:      boundedstore.Options{Budget: dstBudget, PauseMaintenance: true},
			VectorSpace:  vec.Space().ID,
			DataContract: &dc,
		})
		if err != nil {
			t.Fatalf("OpenDeployment on restored store failed: %v", err)
		}
		defer dstStore.Close()
		authDst, err := dstStore.BeginAccess(contract.WithInformationSystem(ctx, "sys-restore-u3"), "", contract.ManagePermission)
		if err != nil {
			t.Fatal(err)
		}
		if genID, genSpace, gErr := dstStore.Generation(authDst); gErr != nil || genID == "" || genSpace != vec.Space().ID {
			t.Fatalf("expected OpenDeployment with VectorSpace on restored empty-derived store to auto-initialize active generation (§4.2.1 #2), got gen=%q space=%q err=%v", genID, genSpace, gErr)
		}
		dstSvc := makeStreaming(dstStore, vec, filepath.Join(dstDir, "scratch"), dstBudget)
		works, err := dstSvc.SemanticWorkFor(authDst, []string{created.ID})
		if err != nil || len(works) != 1 {
			t.Fatalf("expected restored store SemanticWorkFor to initialize generation and return work, got err=%v len=%d", err, len(works))
		}
		st, err := dstSvc.SubmitSemantic(authDst, makeSub(works[0]))
		if err != nil || st.Status != "organized" {
			t.Fatalf("SubmitSemantic on restored store failed: err=%v st=%+v", err, st)
		}
	})

	// 4. Abnormal store missing derived_state_mode with live_assets > 0 MUST fail closed:
	t.Run("abnormal_store_missing_derived_state_mode_fails_closed", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
		if err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(root, "ownward.sqlite")
		db, err := boundedstore.Open(ctx, dbPath, boundedstore.Options{Budget: budget, PauseMaintenance: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.PublishAccess(ctx, boundedstore.AccessHeader{System: "sys-abn", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		authCtx, err := db.BeginAccess(contract.WithInformationSystem(ctx, "sys-abn"), "", contract.ManagePermission)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		// Write one asset without embedder so no generation is created.
		noVecSvc := makeStreaming(db, nil, filepath.Join(root, "scratch"), budget)
		created, err := noVecSvc.Create(authCtx, contract.CreateInput{Content: "异常库无 derived_state_mode 拒建反例"})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()

		// Explicitly verify store_compat has no derived_state_mode row.
		rawDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = rawDB.ExecContext(ctx, "DELETE FROM store_compat WHERE key='derived_state_mode'")
		_ = rawDB.Close()

		db2, err := boundedstore.Open(ctx, dbPath, boundedstore.Options{Budget: budget, PauseMaintenance: true})
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()
		authCtx2, err := db2.BeginAccess(contract.WithInformationSystem(ctx, "sys-abn"), "", contract.ManagePermission)
		if err != nil {
			t.Fatal(err)
		}
		svc2 := makeStreaming(db2, vec, filepath.Join(root, "scratch"), budget)
		if _, err := svc2.SemanticWorkFor(authCtx2, []string{created.ID}); err == nil || !strings.Contains(err.Error(), "已有资产需通过派生世代构建接入") {
			t.Fatalf("expected abnormal store missing derived_state_mode to fail closed, got err=%v", err)
		}
	})
}
