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

type backgroundEmbedderAdapter struct {
	contract.VectorCapability
	owner *StreamingAssets
}

func (b backgroundEmbedderAdapter) EmbedDocuments(ctx context.Context, values []string) ([][]float32, error) {
	if len(values) <= 1 {
		out, err := embedDocumentsPriority(ctx, b.VectorCapability, values, true)
		if err == nil && len(values) > 0 && b.owner != nil {
			b.owner.recordBackgroundProgress()
		}
		return out, err
	}
	out := make([][]float32, 0, len(values))
	for i := range values {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i > 0 && b.owner != nil {
			for (b.owner.Budget != nil && b.owner.Budget.ForegroundWaiting()) || b.owner.shouldYieldBackgroundToSearch() {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(15 * time.Millisecond):
				}
			}
		}
		sub, err := embedDocumentsPriority(ctx, b.VectorCapability, values[i:i+1], true)
		if err != nil {
			return nil, err
		}
		if len(sub) != 1 {
			return nil, errors.New("本地向量能力返回数量无效")
		}
		if b.owner != nil {
			b.owner.recordBackgroundProgress()
		}
		out = append(out, sub[0])
	}
	return out, nil
}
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

func (s *StreamingAssets) rebuildStreaming(ctx context.Context) error {
	if !s.rebuildMu.TryLock() {
		return errors.New("已有重建正在进行")
	}
	defer s.rebuildMu.Unlock()
	if err := s.Store.CheckAccess(ctx); err != nil {
		return err
	}
	ctx = boundedstore.WithRebuildAccess(ctx)
	if err := s.Store.DrainMaintenance(ctx); err != nil {
		return err
	}
	if s.Embedder == nil {
		return s.Store.RebuildLexicalOnly(ctx)
	}

	var lexSession *boundedstore.LexicalRebuildSession
	defer func() {
		if lexSession != nil {
			_ = lexSession.Close()
		}
	}()
	ensureLexSession := func() error {
		if lexSession != nil && !lexSession.WasEvicted() {
			return nil
		}
		if lexSession != nil {
			_ = lexSession.Close()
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
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(sErr, boundedstore.ErrRebuildBusyRetryable) && !errors.Is(sErr, boundedstore.ErrSnapshotInterrupted) {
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
			page, err := s.Store.ScanSearchableAssets(ctx, cursor, 64*1024)
			if err != nil {
				if errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil {
					continue
				}
				return err
			}
			for _, m := range page.Items {
				if err := ctx.Err(); err != nil {
					return err
				}
				for (s.Budget != nil && s.Budget.ForegroundWaiting()) || s.shouldYieldBackgroundToSearch() {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(15 * time.Millisecond):
					}
				}
				if err := s.rebuildStreamingAsset(ctx, reuseOldGen, candGen, m); err != nil {
					// If an asset disappeared or read snapshot yielded to purge cleanup during Phase 1, Phase 2 catch-up handles it.
					if errors.Is(err, boundedstore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || (errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil) {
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
			delta, err := s.Store.ScanRebuildDelta(ctx, reuseOldGen, candGen)
			if err != nil {
				if errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil {
					evictedDuringCatchUp = true
					break
				}
				return err
			}
			lexRem, err := lexSession.CatchUpOnline(ctx, 16)
			if err != nil {
				if (lexSession.WasEvicted() && errors.Is(err, boundedstore.ErrRebuildBusyRetryable)) || (errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil) {
					evictedDuringCatchUp = true
					break
				}
				return err
			}
			if delta.WithinBarrierBudget() && lexRem <= 16 {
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
			_ = s.Store.UpdateRebuildCheckpoint(ctx, candGen, "catchup", "", round)
			// Drain the round in strictly bounded O(1)-memory batches.
			for {
				if err := s.applyRebuildDelta(ctx, reuseOldGen, candGen, delta); err != nil {
					if errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil {
						evictedDuringCatchUp = true
						break
					}
					return err
				}
				if !delta.HasMore {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := s.Store.CheckRuntimeDiskFloor(); err != nil {
					return err
				}
				delta, err = s.Store.ScanRebuildDelta(ctx, reuseOldGen, candGen)
				if err != nil {
					if errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil {
						evictedDuringCatchUp = true
						break
					}
					return err
				}
				if delta.TotalItems() == 0 {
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

		switchErr := s.executeRebuildBarrierSwitch(barrierCtx, lexSession, reuseOldGen, candGen)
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
		if errors.Is(switchErr, boundedstore.ErrRebuildBusyRetryable) || errors.Is(switchErr, boundedstore.ErrSnapshotInterrupted) || errors.Is(switchErr, context.Canceled) || errors.Is(switchErr, context.DeadlineExceeded) {
			barrierRetries++
			if barrierRetries > rebuildMaxBarrierRetries {
				return fmt.Errorf("%w: barrier switch retries exceeded: %v", boundedstore.ErrRebuildBusyRetryable, switchErr)
			}
			continue
		}
		return switchErr
	}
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
			if errors.Is(err, boundedstore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				_ = s.Store.RemoveRebuildAsset(ctx, candGen, m.ID)
				continue
			}
			return err
		}
	}
	return nil
}

func (s *StreamingAssets) executeRebuildBarrierSwitch(barrierCtx context.Context, lexSession *boundedstore.LexicalRebuildSession, oldGen, candGen string) error {
	delta, err := s.Store.ScanRebuildDelta(barrierCtx, oldGen, candGen)
	if err != nil {
		return err
	}
	if !delta.WithinBarrierBudget() {
		return boundedstore.ErrRebuildBusyRetryable
	}
	if err := s.applyRebuildDelta(barrierCtx, oldGen, candGen, delta); err != nil {
		return err
	}
	if err := lexSession.VerifyBarrierDelta(barrierCtx); err != nil {
		return err
	}
	beforeStamp, err := s.Store.RetrievalStamp(barrierCtx)
	if err != nil {
		return err
	}
	storeStamp, err := s.Store.StoreStamp(barrierCtx)
	if err != nil {
		return err
	}
	return s.Store.FinishRebuildCatchUp(barrierCtx, candGen, beforeStamp, storeStamp.DeletionEpoch)
}

func (s *StreamingAssets) rebuildStreamingAsset(ctx context.Context, old, next string, m contract.AssetMeta) error {
	s.deliveryMu.RLock()
	defer s.deliveryMu.RUnlock()
	inBarrier := s.Store.InRebuildBarrier(ctx)
	var release func()
	var e error
	if inBarrier {
		release, e = s.Budget.Acquire(ctx, rebuildAssetWorkspaceSize, false)
	} else {
		release, e = s.Budget.AcquireBackground(ctx, rebuildAssetWorkspaceSize)
	}
	if e != nil {
		return e
	}
	defer release()
	work, _ := resourcebudget.New(rebuildAssetWorkspaceSize, 0)
	ctx = resourcebudget.WithContext(ctx, work)

	targetSpace := s.Embedder.Space().ID
	r := derived.Record{AssetID: m.ID, AssetRevision: m.Revision, GeneratedAt: time.Now().UTC(), Provider: s.Embedder.Name(), Status: "pending", InputsKnown: true}
	var doc *streamjson.Document
	defer func() {
		if doc != nil {
			doc.Close()
		}
	}()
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
			reader.Close()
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

	// Only assets eligible under the canonical representation rule may invoke
	// embedding (long pending assets wait for semantic work).
	eligible := r.HasSemanticResult() || m.ContentBytes <= MaxRawEmbeddingBytes

	if eligible && len(r.Embedding) == 0 {
		rawShort := ""
		if !r.HasSemanticResult() && m.ContentBytes <= MaxRawEmbeddingBytes {
			reader, e := s.Store.OpenContentScope(ctx, m.ID, m.Revision, true)
			if e != nil {
				return e
			}
			data, readErr := io.ReadAll(io.LimitReader(reader, MaxRawEmbeddingBytes+1))
			closeErr := reader.Close()
			if e := errors.Join(readErr, closeErr); e != nil {
				return e
			}
			if int64(len(data)) <= MaxRawEmbeddingBytes {
				rawShort = string(data)
			}
		}
		embedCap := s.Embedder
		if !inBarrier {
			embedCap = backgroundEmbedderAdapter{VectorCapability: s.Embedder, owner: s}
		}
		vec, ok, e := EmbedCanonicalRepresentation(ctx, embedCap, r.HasSemanticResult(), r.Analysis, rawShort, m.ContentBytes)
		if e != nil {
			return e
		}
		if ok {
			r.Embedding = vec
		}
	}
	r.EmbeddingSpace = targetSpace
	if r.HasSemanticResult() {
		r.Status = "ready"
		r.Error = ""
		if r.SemanticReceipt.Status == semantics.SubmissionUncertain {
			r.Status = "uncertain"
			r.Error = r.SemanticReceipt.Uncertainty
		}
	} else if r.SemanticWorkReference != nil {
		copyRef := *r.SemanticWorkReference
		copyRef.Generation = next
		r.SemanticWorkReference = &copyRef
	}
	if !r.HasSemanticResult() {
		r.Status = "pending"
		if len(r.Embedding) == 0 {
			r.Error = "长信息等待语义结果生成检索表示"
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
	defer data.Close()
	stagedOrg, e := s.Store.StageOrganization(ctx, next, streamjson.RawSource{Node: data.Root()})
	if e != nil {
		return e
	}
	return s.Store.UpsertRebuildOrganization(ctx, stagedOrg)
}
