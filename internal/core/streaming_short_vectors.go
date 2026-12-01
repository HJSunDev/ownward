package core

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
)

var testShortVectorBeforeLeaseWakeHook atomic.Value // optional func() for deterministic inter-query expiry testing

const (
	shortVectorMicroBatchMax  = 1
	shortVectorWorkerBudget   = 512 * 1024
	cliSearchCatchUpMaxItems  = 8
	cliSearchCatchUpSoftLimit = 400 * time.Millisecond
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

// StartShortVectorWorker starts the background <=2-item short-vector worker.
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
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	s.shortVecCancel = cancel
	s.shortVecWake = wake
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
			after := ""
			hadErr := false
			for {
				if ctx.Err() != nil {
					return
				}
				if (s.Budget != nil && s.Budget.ForegroundWaiting()) || s.shouldYieldBackgroundToSearch() {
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
					break
				}
				if published > 0 {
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
				if expiry, ok, wErr := s.Store.NextShortVectorLeaseWakeAfter(ctx, MaxRawEmbeddingBytes, scanStartMilli); wErr != nil {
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
	s.shortVecWake = nil
	s.shortVecMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *StreamingAssets) wakeShortVectors() {
	if s == nil {
		return
	}
	s.shortVecMu.Lock()
	wake := s.shortVecWake
	s.shortVecMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// DrainShortVectors synchronously drains pending <=320B short vectors through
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
		yieldedInSweep := false
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			nextAfter, count, published, yielded, err := s.processShortVectorMicroBatch(ctx, after, shortVectorMicroBatchMax, true)
			if err != nil {
				return err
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
		if publishedInSweep == 0 && !yieldedInSweep {
			return nil
		}
	}
}

// CatchUpShortVectors performs bounded on-demand short-vector catch-up for
// daemonless CLI first-page searches under a single monotonic softWindow
// deadline from entry (never delaying lexical search for slow warmup).
func (s *StreamingAssets) CatchUpShortVectors(ctx context.Context, maxItems int, softWindow time.Duration) {
	if s == nil || s.Embedder == nil || s.Store == nil || maxItems <= 0 || softWindow <= 0 {
		return
	}
	s.shortVecMu.Lock()
	daemonRunning := s.shortVecCancel != nil && !s.shortVecStopped
	s.shortVecMu.Unlock()
	if daemonRunning {
		return
	}
	catchCtx, cancel := context.WithTimeout(boundedstore.WithRebuildAccess(ctx), softWindow)
	defer cancel()
	if _, err := s.Store.InitializeGeneration(catchCtx, s.Embedder.Space().ID); err != nil {
		return
	}
	processed := 0
	after := ""
	for processed < maxItems && catchCtx.Err() == nil {
		batchLimit := min(shortVectorMicroBatchMax, maxItems-processed)
		nextAfter, count, published, yielded, err := s.processShortVectorMicroBatch(catchCtx, after, batchLimit, true)
		if err != nil {
			return
		}
		if yielded {
			processed += published
			after = nextAfter
			select {
			case <-catchCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if count == 0 {
			return
		}
		if published > 0 {
			processed += published
		} else {
			processed += count
		}
		after = nextAfter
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

	if _, err := s.Store.InitializeGeneration(ctx, s.Embedder.Space().ID); err != nil {
		return afterAsset, 0, 0, false, err
	}
	var release func()
	if s.Budget != nil {
		var err error
		if background {
			release, err = s.Budget.AcquireBackground(ctx, shortVectorWorkerBudget)
		} else {
			release, err = s.Budget.Acquire(ctx, shortVectorWorkerBudget, false)
		}
		if err != nil {
			return afterAsset, 0, 0, false, err
		}
		defer release()
	}

	candidates, err := s.Store.ShortVectorCandidatesAt(ctx, MaxRawEmbeddingBytes, min(limit, shortVectorMicroBatchMax), afterAsset, nowMilli)
	if err != nil || len(candidates) == 0 {
		return afterAsset, 0, 0, false, err
	}
	nextAfter := candidates[len(candidates)-1].Meta.ID

	type embedItem struct {
		cand boundedstore.ShortVectorCandidate
		text string
	}
	var validItems []embedItem
	var texts []string
	targetSpace := s.Embedder.Space().ID
	for _, cand := range candidates {
		if cand.Space != targetSpace {
			continue
		}
		r, oErr := s.Store.OpenContent(ctx, cand.Meta.ID, cand.Meta.Revision)
		if oErr != nil {
			if errors.Is(oErr, boundedstore.ErrNotFound) || errors.Is(oErr, sql.ErrNoRows) {
				continue
			}
			return afterAsset, 0, 0, false, oErr
		}
		data, rErr := io.ReadAll(io.LimitReader(r, MaxRawEmbeddingBytes+1))
		cErr := r.Close()
		if rErr == nil && cErr != nil {
			rErr = cErr
		}
		if rErr != nil {
			if errors.Is(rErr, boundedstore.ErrNotFound) || errors.Is(rErr, sql.ErrNoRows) {
				continue
			}
			return afterAsset, 0, 0, false, rErr
		}
		if int64(len(data)) > MaxRawEmbeddingBytes {
			continue
		}
		rawText := string(data)
		if strings.TrimSpace(rawText) == "" {
			continue
		}
		validItems = append(validItems, embedItem{cand: cand, text: rawText})
		texts = append(texts, rawText)
	}
	if len(texts) == 0 {
		return nextAfter, len(candidates), 0, false, nil
	}

	vectors, err := embedDocumentsPriority(ctx, s.Embedder, texts, background)
	if err != nil {
		return nextAfter, len(candidates), 0, false, err
	}
	if len(vectors) != len(validItems) {
		return nextAfter, len(candidates), 0, false, errors.New("本地向量能力返回数量无效")
	}

	published := 0
	for i, item := range validItems {
		if err := ctx.Err(); err != nil {
			return nextAfter, i, published, false, err
		}
		if background && s.Budget != nil && s.Budget.ForegroundWaiting() {
			// Preserve `after` BEFORE the first unpublished item (`validItems[i]`)
			// so the next scan resumes cleanly at `validItems[i]` without skipping it!
			resumeAfter := afterAsset
			if i > 0 {
				resumeAfter = validItems[i-1].cand.Meta.ID
			}
			return resumeAfter, i, published, true, nil
		}
		didPub, pErr := s.publishShortVectorIfUnchanged(ctx, item.cand, vectors[i])
		if pErr != nil {
			resumeAfter := afterAsset
			if i > 0 {
				resumeAfter = validItems[i-1].cand.Meta.ID
			}
			return resumeAfter, i, published, false, pErr
		}
		if didPub {
			published++
		}
	}
	return nextAfter, len(candidates), published, false, nil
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
	leaseCheckCtx := boundedstore.WithOrganizationExecution(ctx, cand.Meta.ID, "")
	if err := s.Store.CheckOrganizationExecution(leaseCheckCtx, cand.Meta.ID); err != nil {
		return false, nil
	}
	curGen, curSpace, err := s.Store.Generation(ctx)
	if err != nil || curGen != cand.Generation || curSpace != cand.Space {
		return false, nil
	}
	curMeta, err := s.Store.ReadAssetMeta(ctx, cand.Meta.ID, cand.Meta.Revision)
	if err != nil || curMeta.Revision != cand.Meta.Revision {
		return false, nil
	}
	curEpoch, err := s.Store.SourceEpoch(ctx, cand.Meta.ID)
	if err != nil || curEpoch != cand.SourceEpoch {
		return false, nil
	}
	if curOrg, cErr := s.Store.CurrentOrganization(ctx, curGen, cand.Meta.ID); cErr == nil {
		if curOrg.WorkID != "" || curOrg.ID != cand.ExpectedHeadID {
			return false, nil
		}
		if hdr, hErr := s.Store.RecordHeader(ctx, curOrg); hErr == nil && hdr.HasSemanticResult() {
			return false, nil
		}
	} else if !errors.Is(cErr, sql.ErrNoRows) && !errors.Is(cErr, boundedstore.ErrNotFound) {
		return false, cErr
	}

	rec := derived.Record{
		AssetID:        cand.Meta.ID,
		AssetRevision:  cand.Meta.Revision,
		SourceEpoch:    cand.SourceEpoch,
		GeneratedAt:    time.Now().UTC(),
		Provider:       s.Embedder.Name(),
		Status:         "pending",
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
		_ = s.Store.AbandonStagedOrganization(ctx, staged)
		return false, nil
	}
	// Re-verify no external lease was claimed while staging, AND pass leaseCheckCtx
	// into PublishOrganization so checkOrganizationExecution runs inside the SQLite write tx!
	if err := s.Store.CheckOrganizationExecution(leaseCheckCtx, cand.Meta.ID); err != nil {
		_ = s.Store.AbandonStagedOrganization(ctx, staged)
		return false, nil
	}
	if err := s.Store.PublishOrganization(leaseCheckCtx, staged); err != nil {
		_ = s.Store.AbandonStagedOrganization(ctx, staged)
		if isBenignShortVectorPublishSkip(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
