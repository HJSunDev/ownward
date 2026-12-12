package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

var testShortVectorBeforeLeaseWakeHook atomic.Value // optional func() for deterministic inter-query expiry testing

const (
	shortVectorMicroBatchMax = 1
	shortVectorWorkerBudget  = 512 * 1024
)

func embedDocumentsPriority(ctx context.Context, embedder contract.VectorCapability, values []string, background bool) ([][]float32, error) {
	if background {
		if bg, ok := embedder.(interface {
			EmbedDocumentsBackground(context.Context, []string) ([][]float32, error)
		}); ok {
			return bg.EmbedDocumentsBackground(ctx, values)
		}
	}
	return embedder.EmbedDocuments(ctx, values)
}

// StartShortVectorWorker processes one asset at a time, yielding between windows.
// It is invoked ONLY by long-lived daemon runtimes (never one-shot CLI invocations).
func (s *StreamingAssets) StartShortVectorWorker() {
	if s == nil || s.Embedder == nil || s.Store == nil {
		return
	}
	s.shortVecMu.Lock()
	if s.shortVecStopped || s.shortVecCancel != nil {
		s.shortVecMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(boundedstore.WithRebuildAccess(context.Background()))
	wake := s.Store.BaseVectorWake()
	done := make(chan struct{})
	s.shortVecCancel = cancel
	s.shortVecDone = done
	s.shortVecMu.Unlock()

	go func() {
		defer close(done)
		if warmer, ok := s.Embedder.(interface{ Warmup(context.Context) error }); ok {
			if hasVec, err := s.Store.HasVectors(ctx); err == nil && hasVec {
				_ = warmer.Warmup(ctx)
			}
		}
		backoff := time.Duration(0)
		resumeAfter := ""
		var nextLeaseWait time.Duration
		for {
			if backoff > 0 {
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			} else if nextLeaseWait > 0 {
				timer := time.NewTimer(nextLeaseWait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-wake:
					timer.Stop()
				case <-timer.C:
				}
			} else {
				select {
				case <-ctx.Done():
					return
				case <-wake:
				}
			}
			nextLeaseWait = 0
			scanStartMilli := time.Now().UnixMilli()
			after := resumeAfter
			hadErr := false
			for {
				if ctx.Err() != nil {
					return
				}
				if s.Budget != nil && s.Budget.ForegroundWaiting() {
					select {
					case <-ctx.Done():
						return
					case <-time.After(15 * time.Millisecond):
					}
					continue
				}
				nowMilli := max(scanStartMilli, time.Now().UnixMilli())
				nextAfter, count, published, yielded, batchErr := s.processShortVectorMicroBatchAt(ctx, after, shortVectorMicroBatchMax, true, nowMilli)
				if batchErr != nil {
					if ctx.Err() != nil {
						return
					}
					if isAssetVectorFailure(batchErr) {
						resumeAfter = nextAfter
					}
					hadErr = true
					break
				}
				if yielded {
					after = nextAfter
					select {
					case <-ctx.Done():
						return
					case <-time.After(15 * time.Millisecond):
					}
					continue
				}
				if count == 0 {
					if resumeAfter != "" {
						// Revisit earlier failures only after later assets had their turn.
						resumeAfter, after = "", ""
						continue
					}
					break
				}
				if published > 0 {
					backoff = 0
					s.recordBackgroundProgress()
				}
				after = nextAfter
			}
			if hadErr {
				if backoff == 0 {
					backoff = 200 * time.Millisecond
				} else {
					backoff = min(2*time.Second, backoff*2)
				}
			} else {
				backoff = 0
				if hook, ok := testShortVectorBeforeLeaseWakeHook.Load().(func()); ok && hook != nil {
					hook()
				}
				if expiry, ok, wErr := s.Store.NextBaseVectorLeaseWake(ctx, scanStartMilli); wErr != nil {
					if ctx.Err() == nil {
						backoff = 200 * time.Millisecond
					}
				} else if ok {
					remaining := time.Until(expiry)
					if remaining <= 0 {
						// Lease expired between candidate scan and wakeup query: re-scan immediately!
						nextLeaseWait = 5 * time.Millisecond
					} else {
						nextLeaseWait = remaining + 20*time.Millisecond
					}
				}
			}
		}
	}()
	s.wakeShortVectors()
}

func (s *StreamingAssets) StopShortVectorWorker() {
	if s == nil {
		return
	}
	s.shortVecMu.Lock()
	s.shortVecStopped = true
	cancel := s.shortVecCancel
	done := s.shortVecDone
	s.shortVecCancel = nil
	s.shortVecDone = nil
	s.shortVecMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *StreamingAssets) wakeShortVectors() {
	if s != nil && s.Store != nil {
		s.Store.NotifyBaseVectorWork()
	}
}

// DrainShortVectors synchronously drains pending body vectors through
// the shared cancellable single-batch gate and verifies emptiness from after=""
// before returning, guaranteeing zero duplicate or residual in-flight worker batch.
func (s *StreamingAssets) DrainShortVectors(ctx context.Context) error {
	if s == nil || s.Embedder == nil || s.Store == nil {
		return nil
	}
	if _, err := s.Store.InitializeGeneration(ctx, s.Embedder.Space().ID); err != nil {
		return err
	}
	for {
		after := ""
		publishedInSweep := 0
		var firstFailure error
		yieldedInSweep := false
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			nextAfter, count, published, yielded, err := s.processShortVectorMicroBatch(ctx, after, shortVectorMicroBatchMax, true)
			if err != nil {
				if !isAssetVectorFailure(err) {
					return errors.Join(firstFailure, err)
				}
				if firstFailure == nil {
					firstFailure = err
				}
			}
			publishedInSweep += published
			if yielded {
				yieldedInSweep = true
				after = nextAfter
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(15 * time.Millisecond):
				}
				continue
			}
			if count == 0 {
				break
			}
			after = nextAfter
		}
		if firstFailure != nil {
			return firstFailure
		}
		if publishedInSweep == 0 && !yieldedInSweep {
			return nil
		}
	}
}

func (s *StreamingAssets) processShortVectorMicroBatch(ctx context.Context, afterAsset string, limit int, background bool) (string, int, int, bool, error) {
	return s.processShortVectorMicroBatchAt(ctx, afterAsset, limit, background, time.Now().UnixMilli())
}

func (s *StreamingAssets) processShortVectorMicroBatchAt(ctx context.Context, afterAsset string, limit int, background bool, nowMilli int64) (string, int, int, bool, error) {
	if s.Embedder == nil || limit <= 0 {
		return afterAsset, 0, 0, false, nil
	}
	releaseGate, err := s.acquireShortVecGate(ctx)
	if err != nil {
		return afterAsset, 0, 0, false, err
	}
	defer releaseGate()

	var next string
	var count, published int
	var yielded bool
	err = s.Store.WithVectorPublicationRoom(ctx, background, func(phase context.Context) error {
		var err error
		next, count, published, yielded, err = s.fillVectorBatch(phase, afterAsset, limit, background, nowMilli)
		return err
	})
	return next, count, published, yielded, err
}

func (s *StreamingAssets) fillVectorBatch(ctx context.Context, afterAsset string, limit int, background bool, nowMilli int64) (string, int, int, bool, error) {
	if _, err := s.Store.InitializeGeneration(ctx, s.Embedder.Space().ID); err != nil {
		return afterAsset, 0, 0, false, err
	}
	// The reader and accumulator stay admitted between model calls. The
	// remaining workspace is returned at each window boundary for frontends.
	const readerBudget = 128 * 1024
	if s.Budget != nil {
		release, e := s.vectorBudget(ctx, readerBudget, background)
		if e != nil {
			return afterAsset, 0, 0, false, e
		}
		defer release()
	}
	embedder := workerWindowEmbedder{VectorCapability: s.Embedder, owner: s, background: background, bytes: shortVectorWorkerBudget - readerBudget}

	candidates, err := s.Store.BaseVectorCandidates(ctx, min(limit, shortVectorMicroBatchMax), afterAsset, nowMilli)
	if err != nil || len(candidates) == 0 {
		return afterAsset, 0, 0, false, err
	}
	nextAfter := afterAsset
	published := 0
	for i, c := range candidates {
		if background && s.Budget != nil && s.Budget.ForegroundWaiting() {
			return nextAfter, i, published, true, nil
		}
		if c.Space == s.Embedder.Space().ID {
			ok, e := s.fillVector(ctx, c, embedder, readerBudget)
			if e != nil {
				if isAssetVectorFailure(e) {
					return c.Cursor, i + 1, published, false, e
				}
				return nextAfter, i, published, false, e
			}
			if ok {
				published++
			}
		}
		nextAfter = c.Cursor
	}
	return nextAfter, len(candidates), published, false, nil
}

// 从读取原文到发布或弃置，整个候选只有一个持有者。
func (s *StreamingAssets) fillVector(ctx context.Context, c boundedstore.ShortVectorCandidate, embedder workerWindowEmbedder, readerBudget int64) (bool, error) {
	defer s.holdCalculation(c.Meta.ID)()
	readerWork, _ := resourcebudget.New(readerBudget, 0)
	v, e := s.computeBase(resourcebudget.WithContext(ctx, readerWork), c, embedder)
	if e != nil {
		if isBenignShortVectorPublishSkip(e) {
			return false, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, &assetVectorFailure{asset: c.Meta.ID, cause: e}
	}
	release, e := s.vectorBudget(ctx, shortVectorWorkerBudget-readerBudget, embedder.background)
	if e != nil {
		return false, e
	}
	defer release()
	leaf, _ := resourcebudget.New(shortVectorWorkerBudget, 0)
	return s.publishShortVectorIfUnchanged(resourcebudget.WithContext(ctx, leaf), c, v)
}

// The cursor returned alongside this error has advanced past the failed asset.
// Errors from admission, enumeration and publication retain their own scope.
type assetVectorFailure struct {
	asset string
	cause error
}

func (e *assetVectorFailure) Error() string {
	return fmt.Sprintf("资料 %s 的本地向量计算失败：%v", e.asset, e.cause)
}

func (e *assetVectorFailure) Unwrap() error { return e.cause }

func isAssetVectorFailure(err error) bool {
	var item *assetVectorFailure
	return errors.As(err, &item)
}

type workerWindowEmbedder struct {
	contract.VectorCapability
	owner      *StreamingAssets
	background bool
	bytes      int64
}

func (s *StreamingAssets) vectorBudget(ctx context.Context, n int64, background bool) (func(), error) {
	if s.Budget == nil || n == 0 {
		return func() {}, nil
	}
	if background {
		return s.Budget.AcquireBackground(ctx, n)
	}
	return s.Budget.Acquire(ctx, n, false)
}

// 新写入与重建共用逐窗调度。重建已预留整项工作区，无须再为单窗申请。
func (e workerWindowEmbedder) EmbedDocuments(ctx context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, 0, len(inputs))
	for i := range inputs {
		for e.background && e.owner.shouldYieldBackgroundToSearch() {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := e.owner.vectorBudget(ctx, e.bytes, e.background)
		if err != nil {
			return nil, err
		}
		v, err := embedDocumentsPriority(ctx, e.VectorCapability, inputs[i:i+1], e.background)
		release()
		if err != nil {
			return nil, err
		}
		if len(v) != 1 {
			return nil, errors.New("本地向量能力返回数量无效")
		}
		if e.background {
			e.owner.recordBackgroundProgress()
		}
		out = append(out, v[0])
	}
	return out, nil
}

func isBenignShortVectorPublishSkip(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, boundedstore.ErrOrganizationLease) || errors.Is(err, boundedstore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "派生结果已被替换") || strings.Contains(msg, "语义来源已变化") || strings.Contains(msg, "语义来源纪元已变化")
}

func (s *StreamingAssets) publishShortVectorIfUnchanged(ctx context.Context, cand boundedstore.ShortVectorCandidate, vector []float32) (bool, error) {
	// Re-verify lease, asset revision, source_epoch, active generation, and
	// expected organization head so a slow background inference never overwrites
	// a newly claimed lease, prepared work, or accepted semantic receipt.
	if cur, e := s.Store.CurrentOrganizationScope(ctx, cand.Generation, cand.Meta.ID, true); e == nil {
		if cur.ID != cand.ExpectedHeadID || cur.Revision != cand.Meta.Revision {
			return false, nil
		}
		ok, err := s.Store.AttachBaseVector(ctx, cur, cand, vector)
		if isBenignShortVectorPublishSkip(err) {
			return false, nil
		}
		return ok, err
	} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
		return false, e
	}
	m, err := s.Store.ReadAssetMetaScope(ctx, cand.Meta.ID, cand.Meta.Revision, true)
	if errors.Is(err, boundedstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	epoch, err := s.Store.SourceEpoch(ctx, m.ID)
	if err != nil {
		return false, err
	}
	if epoch != cand.SourceEpoch || m.LifecycleState != cand.Meta.LifecycleState || m.ContentSHA256 != cand.Meta.ContentSHA256 {
		return false, nil
	}
	leaseCheckCtx := ctx
	if cand.Meta.LifecycleState != "archived" {
		leaseCheckCtx = boundedstore.WithOrganizationExecution(ctx, cand.Meta.ID, "")
	}
	if err := s.Store.CheckOrganizationExecution(leaseCheckCtx, cand.Meta.ID); err != nil {
		return false, nil
	}
	curGen, curSpace, err := s.Store.Generation(ctx)
	if err != nil || curGen != cand.Generation || curSpace != cand.Space {
		return false, err
	}
	rec := derived.Record{
		AssetID:        cand.Meta.ID,
		AssetRevision:  cand.Meta.Revision,
		SourceEpoch:    cand.SourceEpoch,
		GeneratedAt:    time.Now().UTC(),
		Provider:       s.Embedder.Name(),
		Status:         "local_vector_ready",
		BodyVector:     true,
		InputsKnown:    true,
		EmbeddingSpace: cand.Space,
		Embedding:      vector,
	}
	data, err := marshalDerivedRecordBytes(rec)
	if err != nil {
		return false, err
	}
	staged, err := s.Store.StageOrganization(ctx, cand.Generation, boundedstore.StringSource(data))
	if err != nil {
		return false, err
	}
	if staged.Expected != cand.ExpectedHeadID {
		return false, s.Store.AbandonStagedOrganization(ctx, staged)
	}
	// Re-verify no external lease was claimed while staging, AND pass leaseCheckCtx
	// into PublishOrganization so checkOrganizationExecution runs inside the SQLite write tx!
	if err := s.Store.CheckOrganizationExecution(leaseCheckCtx, cand.Meta.ID); err != nil {
		return false, s.Store.AbandonStagedOrganization(ctx, staged)
	}
	if err := s.Store.PublishOrganization(leaseCheckCtx, staged); err != nil {
		if ce := s.Store.AbandonStagedOrganization(ctx, staged); ce != nil {
			return false, errors.Join(err, ce)
		}
		if isBenignShortVectorPublishSkip(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// 同一时刻只有一个保底向量工作者。租约在分窗计算中途到达时，复用正在计算的同版正文，不留跨请求缓存。
type bodyVectorWork struct {
	candidate boundedstore.ShortVectorCandidate
	done      chan struct{}
	vector    []float32
}

func (s *StreamingAssets) computeBase(ctx context.Context, c boundedstore.ShortVectorCandidate, embedder workerWindowEmbedder) ([]float32, error) {
	work := &bodyVectorWork{candidate: c, done: make(chan struct{})}
	s.shortVecMu.Lock()
	s.computingBody = work
	s.shortVecMu.Unlock()
	v, e := s.baseVector(ctx, c.Meta, embedder)
	s.shortVecMu.Lock()
	if e == nil {
		work.vector = v
	}
	s.computingBody = nil
	close(work.done)
	s.shortVecMu.Unlock()
	return v, e
}

func (s *StreamingAssets) organizationBase(ctx context.Context, m contract.AssetMeta, generation, head string) ([]float32, error) {
	s.shortVecMu.Lock()
	work := s.computingBody
	s.shortVecMu.Unlock()
	if work != nil {
		c := work.candidate
		if c.Meta.ID == m.ID && c.Meta.Revision == m.Revision && c.Meta.ContentSHA256 == m.ContentSHA256 &&
			c.Generation == generation && c.ExpectedHeadID == head && c.Space == s.Embedder.Space().ID {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-work.done:
			}
			epoch, e := s.Store.SourceEpoch(ctx, m.ID)
			if e != nil {
				return nil, e
			}
			if epoch == c.SourceEpoch && len(work.vector) > 0 {
				return append([]float32(nil), work.vector...), nil
			}
		}
	}
	return s.baseVector(ctx, m, s.Embedder)
}
