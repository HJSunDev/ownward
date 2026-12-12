package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const (
	rebuildMaxCatchUpRounds   = 8
	rebuildMaxBarrierRetries  = 2
	rebuildBarrierTimeout     = 10 * time.Second
	rebuildAssetWorkspaceSize = 3584 * 1024 // 3.500 MiB <= 3.750 MiB backgroundMax
)

func (s *StreamingAssets) RebuildStatus(ctx context.Context) (*boundedstore.RebuildState, error) {
	return s.Store.RebuildStatus(ctx)
}

// CancelRebuild abandons an interrupted rebuild candidate and queues cleanup.
func (s *StreamingAssets) CancelRebuild(ctx context.Context) (bool, error) {
	if !s.rebuildMu.TryLock() {
		return false, errors.New("已有重建正在执行，请待当前批次结束后取消")
	}
	defer s.rebuildMu.Unlock()
	return s.Store.AbandonActiveRebuild(ctx)
}

func (s *StreamingAssets) rebuildStreaming(ctx context.Context) (failure error) {
	if s.Embedder == nil {
		return s.Store.RebuildLexicalOnly(ctx)
	}

	var lexSession *boundedstore.LexicalRebuildSession
	defer func() {
		if lexSession != nil {
			if err := lexSession.Close(); err != nil {
				failure = errors.Join(failure, err)
			}
		}
	}()
	ensureLexSession := func() error {
		if lexSession != nil && !lexSession.WasEvicted() {
			return nil
		}
		if lexSession != nil {
			if err := lexSession.Close(); err != nil {
				return err
			}
			lexSession = nil
		}
		var sErr error
		for attempt := 0; attempt <= rebuildMaxBarrierRetries; attempt++ {
			lexSession, sErr = s.Store.NewLexicalRebuildSession(ctx)
			if sErr == nil {
				sErr = lexSession.VerifyAndRepairOnline(ctx)
				if sErr == nil {
					return nil
				}
			}
			if lexSession != nil {
				closeErr := lexSession.Close()
				lexSession = nil
				if closeErr != nil {
					return errors.Join(sErr, closeErr)
				}
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !rebuildOnly(sErr, boundedstore.ErrRebuildBusyRetryable, boundedstore.ErrSnapshotInterrupted) {
				return sErr
			}
		}
		return sErr
	}
	if err := ensureLexSession(); err != nil {
		return err
	}

	targetSpace := s.Embedder.Space().ID
	oldGen, _, e := s.Store.Generation(ctx)
	if errors.Is(e, sql.ErrNoRows) {
		// Legitimate empty-derived store (fresh or stripped ordinary backup restore):
		// build a full staged candidate generation from source_generation="" and
		// activate it atomically in FinishRebuildCatchUp.
		oldGen = ""
	} else if e != nil {
		return e
	}
	compatibleDerived, cErr := s.Store.IsCurrentDerivedContract(ctx)
	if cErr != nil {
		return cErr
	}
	reuseOldGen := oldGen
	if !compatibleDerived {
		reuseOldGen = ""
	}

	prov := boundedstore.RebuildProvenance{
		SourceGeneration: oldGen,
		Space:            targetSpace,
		DerivedSchema:    boundedstore.CurrentDerivedSchema,
		DerivedLayout:    boundedstore.CurrentDerivedLayout,
		KernelGeneration: s.KernelGeneration,
	}
	state, _, err := s.Store.BeginOrResumeRebuild(ctx, prov)
	if err != nil {
		return err
	}
	candGen := state.Generation

	// Phase 1: Online bulk scan from durable cursor (never blocks ordinary writes).
	if state.Phase == "bulk" {
		cursor := state.Cursor
		processed := 0
		for {
			if err := ctx.Err(); err != nil {
				return err // Keep durable rebuild_state checkpoint for resume!
			}
			if processed%64 == 0 {
				if err := s.Store.CheckRuntimeDiskFloor(); err != nil {
					return err
				}
			}
			page, err := s.Store.ScanRebuildAssets(ctx, cursor, 64*1024)
			if err != nil {
				if ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrSnapshotInterrupted) {
					continue
				}
				return err
			}
			for _, m := range page.Items {
				if err := ctx.Err(); err != nil {
					return err
				}
				for s.Budget != nil && s.Budget.ForegroundWaiting() {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(15 * time.Millisecond):
					}
				}
				if err := s.rebuildStreamingAsset(ctx, reuseOldGen, candGen, m); err != nil {
					if ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrNotFound, sql.ErrNoRows, boundedstore.ErrSnapshotInterrupted) {
						continue
					}
					return err
				}
				s.recordBackgroundProgress()
				processed++
				if processed%16 == 0 {
					if err := s.Store.UpdateRebuildCheckpoint(ctx, candGen, "bulk", m.ID, 0); err != nil {
						return err
					}
				}
			}
			if len(page.Items) > 0 {
				cursor = page.Items[len(page.Items)-1].ID
				if err := s.Store.UpdateRebuildCheckpoint(ctx, candGen, "bulk", cursor, 0); err != nil {
					return err
				}
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
		}
		if err := s.Store.UpdateRebuildCheckpoint(ctx, candGen, "catchup", "", 1); err != nil {
			return err
		}
	}

	// Phase 2 & Phase 3: Bounded online catch-up rounds + brief workAdmission-first barrier.
	barrierRetries := 0
	for {
		if err := ensureLexSession(); err != nil {
			return err
		}
		var before boundedstore.RetrievalStamp
		var deletionEpoch uint64
		var lexicalDocs, lexicalTerms int64
		prevTotal := -1
		stagnant := 0
		converged := false
		evictedDuringCatchUp := false
		for round := 1; round <= rebuildMaxCatchUpRounds; round++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.Store.CheckRuntimeDiskFloor(); err != nil {
				return err
			}
			before, err = s.Store.RetrievalStamp(ctx)
			if err != nil {
				return err
			}
			observed, err := s.Store.StoreStamp(ctx)
			if err != nil {
				return err
			}
			deletionEpoch = observed.DeletionEpoch
			delta, err := s.Store.ScanRebuildDelta(ctx, reuseOldGen, candGen)
			if err != nil {
				if ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrSnapshotInterrupted) {
					evictedDuringCatchUp = true
					break
				}
				return err
			}
			lexRem, err := lexSession.CatchUpOnline(ctx)
			if err != nil {
				if (lexSession.WasEvicted() && rebuildOnly(err, boundedstore.ErrRebuildBusyRetryable)) || (ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrSnapshotInterrupted)) {
					evictedDuringCatchUp = true
					break
				}
				return err
			}
			if delta.TotalItems() == 0 && lexRem == 0 {
				// Verification and corpus totals are computed online. The short switch
				// accepts this evidence only for the exact asset, derived and purge epochs.
				lexicalDocs, lexicalTerms, err = s.Store.LexicalRebuildTotals(ctx)
				if err != nil {
					return err
				}
				converged = true
				break
			}
			total := max(delta.TotalItems(), lexRem)
			if prevTotal >= 0 && total >= prevTotal {
				stagnant++
				if stagnant >= 2 {
					return fmt.Errorf("%w: round=%d total=%d upserts=%d removals=%d bytes=%d fanout=%d", boundedstore.ErrRebuildBusyRetryable, round, total, delta.TotalUpserts, delta.TotalRemovals, delta.ContentBytes, delta.DependencyFanout)
				}
			} else {
				stagnant = 0
			}
			prevTotal = total
			if err := s.Store.UpdateRebuildCheckpoint(ctx, candGen, "catchup", "", round); err != nil {
				return err
			}
			// 本轮只消化开始时的工作量。差异未减少时直接回到轮间停滞判断。
			for remaining := delta.TotalItems(); remaining > 0; {
				if err := s.applyRebuildDelta(ctx, reuseOldGen, candGen, delta); err != nil {
					if ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrSnapshotInterrupted) {
						evictedDuringCatchUp = true
						break
					}
					return err
				}
				remaining -= len(delta.Upserts) + len(delta.Removals)
				if !delta.HasMore || remaining <= 0 {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := s.Store.CheckRuntimeDiskFloor(); err != nil {
					return err
				}
				prior := delta.TotalItems()
				delta, err = s.Store.ScanRebuildDelta(ctx, reuseOldGen, candGen)
				if err != nil {
					if ctx.Err() == nil && rebuildOnly(err, boundedstore.ErrSnapshotInterrupted) {
						evictedDuringCatchUp = true
						break
					}
					return err
				}
				if delta.TotalItems() == 0 || delta.TotalItems() >= prior {
					break
				}
			}
			if evictedDuringCatchUp {
				break
			}
		}
		if evictedDuringCatchUp {
			barrierRetries++
			if barrierRetries > rebuildMaxBarrierRetries {
				return fmt.Errorf("%w: lexical workspace yielded retries exceeded", boundedstore.ErrRebuildBusyRetryable)
			}
			continue
		}
		if !converged {
			return fmt.Errorf("%w: max catchup rounds reached", boundedstore.ErrRebuildBusyRetryable)
		}

		// Phase 3: Acquire workAdmission FIRST, then pause direct ordinary writes
		// (never blocking controlWork revocations/forgets; bounded by 10s timeout).
		timeoutCtx, cancelTimeout := context.WithTimeout(ctx, rebuildBarrierTimeout)
		barrierCtx, releaseBarrier, err := s.Store.BeginRebuildBarrier(timeoutCtx, candGen)
		if err != nil {
			cancelTimeout()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: barrier acquire: %v", boundedstore.ErrRebuildBusyRetryable, err)
		}

		switchErr := s.Store.FinishRebuildCatchUp(barrierCtx, candGen, before, deletionEpoch, lexicalDocs, lexicalTerms)
		releaseBarrier()
		cancelTimeout()

		if switchErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only retry barrier when preempted by controlWork (forget/revocation),
		// barrier timeout, or transient epoch drift; never mask genuine errors.
		if rebuildOnly(switchErr, boundedstore.ErrRebuildBusyRetryable, boundedstore.ErrSnapshotInterrupted, context.Canceled, context.DeadlineExceeded) {
			barrierRetries++
			if barrierRetries > rebuildMaxBarrierRetries {
				return fmt.Errorf("%w: barrier switch retries exceeded: %v", boundedstore.ErrRebuildBusyRetryable, switchErr)
			}
			continue
		}
		return switchErr
	}
}

// Join(err, nil) 仍包装原错误。只有单因链可重试，不能连同退役或关闭失败一起消化。
func rebuildOnly(err error, allowed ...error) bool {
	var group interface{ Unwrap() []error }
	if errors.As(err, &group) {
		causes := group.Unwrap()
		return len(causes) == 1 && rebuildOnly(causes[0], allowed...)
	}
	for _, target := range allowed {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (s *StreamingAssets) applyRebuildDelta(ctx context.Context, oldGen, candGen string, delta boundedstore.RebuildDeltaSummary) error {
	for _, assetID := range delta.Removals {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.Store.RemoveRebuildAsset(ctx, candGen, assetID); err != nil {
			return err
		}
	}
	for i, m := range delta.Upserts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i%64 == 0 {
			if err := s.Store.CheckRuntimeDiskFloor(); err != nil {
				return err
			}
		}
		if err := s.rebuildStreamingAsset(ctx, oldGen, candGen, m); err != nil {
			if rebuildOnly(err, boundedstore.ErrNotFound, sql.ErrNoRows) {
				if err := s.Store.RemoveRebuildAsset(ctx, candGen, m.ID); err != nil {
					return err
				}
				continue
			}
			return err
		}
	}
	return nil
}

func (s *StreamingAssets) rebuildStreamingAsset(ctx context.Context, old, next string, m contract.AssetMeta) (failure error) {
	release, e := s.Budget.AcquireBackground(ctx, rebuildAssetWorkspaceSize)
	if e != nil {
		return e
	}
	defer release()
	work, _ := resourcebudget.New(rebuildAssetWorkspaceSize, 0)
	ctx = resourcebudget.WithContext(ctx, work)

	var source boundedstore.RebuildSource
	targetSpace := s.Embedder.Space().ID
	r := derived.Record{AssetID: m.ID, AssetRevision: m.Revision, GeneratedAt: time.Now().UTC(), Provider: s.Embedder.Name(), Status: "indexing", InputsKnown: true}
	var doc *streamjson.Document
	releaseInputs, err := s.captureInputs(ctx, func(ctx context.Context) error {
		var err error
		if _, err = s.Store.ReadAssetMetaScope(ctx, m.ID, m.Revision, true); err != nil {
			return err
		}
		source, err = s.Store.ObserveRebuildSource(ctx, old, m.ID)
		if err != nil {
			return err
		}
		if old != "" {
			v, e := s.Store.CurrentOrganizationScope(ctx, old, m.ID, true)
			if e == nil {
				r, e = s.Store.RecordHeader(ctx, v)
				if e != nil {
					return e
				}
				reader, e := s.Store.OpenOrganization(ctx, v)
				if e != nil {
					return e
				}
				doc, e = streamjson.Parse(ctx, s.Scratch, reader, work, s.DiskBytes)
				e = errors.Join(e, reader.Close())
				if e != nil {
					return e
				}
				// Reuse existing vectors when exact space match OR verified CompatibleSpace.
				if embedding.CompatibleSpace(r.EmbeddingSpace, targetSpace) {
					r.Embedding, e = s.Store.RawEmbedding(ctx, v)
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
				}
			} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
				return e
			}
		}
		return nil
	})
	defer releaseInputs(&failure)
	defer func() {
		if doc != nil {
			resourcebudget.CloseInto(&failure, doc.Close)
		}
	}()
	if err != nil {
		return err
	}
	if old != "" {
		blocked, e := s.Store.OrganizationBlockReason(ctx, m.ID, m.Revision, old)
		if e != nil {
			return e
		}
		if blocked != "" || r.HasSemanticResult() && r.SemanticReceipt.Status == semantics.SubmissionUncertain {
			// A new generation gets a new work incarnation and quota. Only a proven
			// raw body vector can survive the abandoned semantic judgment.
			base := r.Embedding
			if !r.BodyVector {
				base = nil
			}
			epoch := r.SourceEpoch
			r = derived.Record{AssetID: m.ID, AssetRevision: m.Revision, SourceEpoch: epoch, GeneratedAt: time.Now().UTC(), Provider: s.Embedder.Name(), InputsKnown: true, Embedding: base, BodyVector: len(base) > 0}
			if doc != nil {
				if err := resourcebudget.CloseOwned(doc.Close); err != nil {
					return err
				}
				doc = nil
			}
		}
	}

	if len(r.Embedding) == 0 {
		embedCap := workerWindowEmbedder{VectorCapability: s.Embedder, owner: s, background: true}
		if r.HasSemanticResult() && r.SemanticReceipt.Status == semantics.SubmissionComplete {
			r.Embedding, _, err = EmbedCanonicalRepresentation(ctx, embedCap, true, r.Analysis, "", 0)
		} else {
			r.Embedding, err = s.baseVector(ctx, m, embedCap)
			r.BodyVector = err == nil
		}
		if err != nil {
			return err
		}
	}
	r.EmbeddingSpace = targetSpace
	r.Status = "local_vector_ready"
	if r.HasSemanticResult() {
		r.Status = "organized"
		r.Error = ""
		if r.SemanticReceipt.Status == semantics.SubmissionUncertain {
			r.Status = "local_vector_ready"
			r.Error = r.SemanticReceipt.Uncertainty
		}
	} else if r.SemanticWorkReference != nil {
		copyRef := *r.SemanticWorkReference
		copyRef.Generation = next
		r.SemanticWorkReference = &copyRef
	}
	if !r.HasSemanticResult() {
		r.Status = "local_vector_ready"
		if len(r.Embedding) == 0 {
			r.Status = "indexing"
			r.Error = "本地向量仍待计算"
		} else {
			r.Error = ""
		}
	}
	writeOrg := func(w io.Writer) error {
		if doc != nil {
			a, ok, e := doc.Root().Field("analysis")
			if e != nil {
				return e
			}
			if ok {
				n, ok, e := a.Field("organization")
				if e != nil {
					return e
				}
				if ok {
					return n.Copy(w)
				}
			}
		}
		_, e := io.WriteString(w, "null")
		return e
	}
	data, e := streamjson.Build(ctx, s.Scratch, work, s.DiskBytes, func(w io.Writer) error { return s.writeWithOrganization(ctx, w, r, writeOrg) })
	if e != nil {
		return e
	}
	defer resourcebudget.CloseInto(&failure, data.Close)
	stagedOrg, e := s.Store.StageOrganization(ctx, next, streamjson.RawSource{Node: data.Root()})
	if e != nil {
		return e
	}
	if err := s.Store.UpsertRebuildOrganization(ctx, stagedOrg, source); err != nil {
		return errors.Join(err, s.Store.AbandonStagedOrganization(ctx, stagedOrg))
	}
	return nil
}
