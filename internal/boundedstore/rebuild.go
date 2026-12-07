package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

var (
	ErrRebuildBusyRetryable  = errors.New("持续写入导致派生重建暂未收敛，已保留断点进度，请稍后重试")
	ErrInsufficientDiskSpace = errors.New("可用磁盘空间不足，已中止操作并保留原资料")
)

// RebuildProvenance binds a resumable rebuild candidate to the exact source
// generation, vector space, derived schema/layout, and kernel identity.
type RebuildProvenance struct {
	SourceGeneration string `json:"source_generation"`
	Space            string `json:"space"`
	DerivedSchema    string `json:"derived_schema"`
	DerivedLayout    int    `json:"derived_layout"`
	KernelGeneration string `json:"kernel_generation"`
}

type RebuildState struct {
	Generation       string `json:"generation"`
	SourceGeneration string `json:"source_generation"`
	Space            string `json:"space"`
	DerivedSchema    string `json:"derived_schema"`
	DerivedLayout    int    `json:"derived_layout"`
	KernelGeneration string `json:"kernel_generation"`
	Phase            string `json:"phase"`
	Cursor           string `json:"cursor"`
	Round            int    `json:"round"`
	UpdatedAt        int64  `json:"updated_at"`
}

const (
	RebuildDeltaBatchUpserts  = 128
	RebuildDeltaBatchRemovals = 256
)

// RebuildDeltaSummary measures all 5 categories of concurrent drift between
// the active generation / live_assets and the building candidate generation.
// Upserts and Removals are strictly bounded to O(1) batch caps while scalar
// totals reflect the full corpus drift for convergence decisions.
type RebuildDeltaSummary struct {
	Upserts          []contract.AssetMeta
	Removals         []string
	TotalUpserts     int
	TotalRemovals    int
	ContentBytes     int64
	DependencyFanout int
	HasMore          bool
}

func (d RebuildDeltaSummary) TotalItems() int {
	return d.TotalUpserts + d.TotalRemovals
}

func (d RebuildDeltaSummary) WithinBarrierBudget() bool {
	return !d.HasMore && d.TotalItems() <= 16 && d.ContentBytes <= 256*1024 && d.DependencyFanout <= 64
}

// BeginRebuild durably owns the candidate so an interrupted process cannot
// leave an unreachable generation. The current generation remains active.
func (s *Store) BeginRebuild(ctx context.Context, space string) (string, error) {
	id, e := newID()
	if e != nil {
		return "", e
	}
	e = s.write(ctx, func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'building')", id, space); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO staging_owners(kind,id,epoch) SELECT 'generation',?,value FROM store_meta WHERE key='run_epoch'", id)
		return e
	})
	return id, e
}

// BeginOrResumeRebuild resumes an existing rebuild candidate when all five
// provenance fields match, or abandons stale progress and creates a fresh
// durable candidate registered in rebuild_state.
func (s *Store) BeginOrResumeRebuild(ctx context.Context, prov RebuildProvenance) (RebuildState, bool, error) {
	if prov.Space == "" {
		return RebuildState{}, false, errors.New("重建缺少目标向量空间")
	}
	if prov.DerivedSchema == "" {
		prov.DerivedSchema = CurrentDerivedSchema
	}
	if prov.DerivedLayout <= 0 {
		prov.DerivedLayout = CurrentDerivedLayout
	}
	if s.path != "" {
		if info, err := os.Stat(s.path); err == nil {
			need := uint64(info.Size()) + 320*uint64(resourcebudget.MiB)
			if err := resourcebudget.CheckFree(s.path, need); err != nil {
				return RebuildState{}, false, fmt.Errorf("%w: %v", ErrInsufficientDiskSpace, err)
			}
		}
	}

	var existing RebuildState
	var existingGenState string
	found := false
	err := s.view(ctx, func(q queryer) error {
		e := q.QueryRowContext(ctx, `SELECT r.generation,r.source_generation,r.space,r.derived_schema,r.derived_layout,r.kernel_generation,r.phase,r.cursor,r.round,r.updated_at,coalesce(g.state,'')
 FROM rebuild_state r LEFT JOIN generations g ON g.id=r.generation WHERE r.singleton=1`).Scan(
			&existing.Generation, &existing.SourceGeneration, &existing.Space,
			&existing.DerivedSchema, &existing.DerivedLayout, &existing.KernelGeneration,
			&existing.Phase, &existing.Cursor, &existing.Round, &existing.UpdatedAt, &existingGenState,
		)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		found = true
		return nil
	})
	if err != nil {
		return RebuildState{}, false, err
	}

	if found {
		if existingGenState == "building" &&
			existing.SourceGeneration == prov.SourceGeneration &&
			existing.Space == prov.Space &&
			existing.DerivedSchema == prov.DerivedSchema &&
			existing.DerivedLayout == prov.DerivedLayout &&
			existing.KernelGeneration == prov.KernelGeneration {
			return existing, true, nil
		}
		// Provenance mismatch or non-building candidate: abandon stale state first.
		if _, aErr := s.AbandonActiveRebuild(ctx); aErr != nil {
			return RebuildState{}, false, aErr
		}
	}

	id, err := newID()
	if err != nil {
		return RebuildState{}, false, err
	}
	now := time.Now().UnixMilli()
	state := RebuildState{
		Generation:       id,
		SourceGeneration: prov.SourceGeneration,
		Space:            prov.Space,
		DerivedSchema:    prov.DerivedSchema,
		DerivedLayout:    prov.DerivedLayout,
		KernelGeneration: prov.KernelGeneration,
		Phase:            "bulk",
		Cursor:           "",
		Round:            0,
		UpdatedAt:        now,
	}
	err = s.write(withSuppressMaintainWake(withBookkeepingSeq(ctx)), func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'building')", id, prov.Space); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO staging_owners(kind,id,epoch) SELECT 'generation',?,value FROM store_meta WHERE key='run_epoch'", id); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO rebuild_state(singleton,generation,source_generation,space,derived_schema,derived_layout,kernel_generation,phase,cursor,round,updated_at)
 VALUES(1,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation,source_generation=excluded.source_generation,space=excluded.space,derived_schema=excluded.derived_schema,derived_layout=excluded.derived_layout,kernel_generation=excluded.kernel_generation,phase=excluded.phase,cursor=excluded.cursor,round=excluded.round,updated_at=excluded.updated_at`,
			state.Generation, state.SourceGeneration, state.Space, state.DerivedSchema, state.DerivedLayout, state.KernelGeneration, state.Phase, state.Cursor, state.Round, state.UpdatedAt)
		return e
	})
	return state, false, err
}

func (s *Store) UpdateRebuildCheckpoint(ctx context.Context, generation, phase, cursor string, round int) error {
	return s.write(withSuppressMaintainWake(withBookkeepingSeq(ctx)), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE rebuild_state SET phase=?,cursor=?,round=?,updated_at=? WHERE singleton=1 AND generation=?", phase, cursor, round, time.Now().UnixMilli(), generation)
		return e
	})
}

func (s *Store) RebuildStatus(ctx context.Context) (*RebuildState, error) {
	var st RebuildState
	found := false
	err := s.view(ctx, func(q queryer) error {
		e := q.QueryRowContext(ctx, `SELECT generation,source_generation,space,derived_schema,derived_layout,kernel_generation,phase,cursor,round,updated_at FROM rebuild_state WHERE singleton=1`).Scan(
			&st.Generation, &st.SourceGeneration, &st.Space, &st.DerivedSchema, &st.DerivedLayout, &st.KernelGeneration,
			&st.Phase, &st.Cursor, &st.Round, &st.UpdatedAt,
		)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &st, nil
}

func (s *Store) AbandonActiveRebuild(ctx context.Context) (bool, error) {
	st, err := s.RebuildStatus(ctx)
	if err != nil || st == nil {
		return false, err
	}
	err = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		var active bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE generation=?)", st.Generation).Scan(&active); e != nil {
			return e
		}
		if !active {
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('generation',?,'abandoned_rebuild')", st.Generation); e != nil {
				return e
			}
			s.bumpVectorDepletion()
			if _, e := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='generation' AND id=?", st.Generation); e != nil {
				return e
			}
		}
		_, e := tx.ExecContext(ctx, "DELETE FROM rebuild_state WHERE singleton=1")
		return e
	})
	return err == nil, err
}

func (s *Store) AbandonRebuild(ctx context.Context, id string) error {
	return s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		var active bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE generation=?)", id).Scan(&active); e != nil {
			return e
		}
		if active {
			return errors.New("不能丢弃活动世代")
		}
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('generation',?,'abandoned_rebuild')", id); e != nil {
			return e
		}
		s.bumpVectorDepletion()
		if _, e := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='generation' AND id=?", id); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "DELETE FROM rebuild_state WHERE singleton=1 AND generation=?", id)
		return e
	})
}

// InstallRebuildOrganization builds the complete candidate mapping before
// dependency validation, including cycles. Each transaction owns one record.
func (s *Store) InstallRebuildOrganization(ctx context.Context, v OrganizationVersion) error {
	return s.UpsertRebuildOrganization(ctx, v)
}

// UpsertRebuildOrganization idempotently installs or supersedes an asset's
// candidate organization inside a building generation (retiring any earlier
// candidate organization for the same asset cleanly).
func (s *Store) UpsertRebuildOrganization(ctx context.Context, v OrganizationVersion) error {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return sql.ErrNoRows
	}
	header, e := s.RecordHeader(ctx, v)
	if e != nil {
		return e
	}
	if e := s.boundDelta(ctx); e != nil {
		return e
	}
	needWake := false
	err = s.write(withSuppressMaintainWake(ctx), func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		var genSeq int64
		var genSpace string
		var valid bool
		e := tx.QueryRowContext(ctx, `SELECT g.seq,g.space,EXISTS(
 SELECT 1 FROM organizations o
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE o.id=? AND o.gen_id=g.seq AND o.asset=? AND o.revision=? AND o.state='ready'
) FROM generations g WHERE g.id=? AND g.state='building'`, orgID, v.Asset, v.Revision, v.Generation).Scan(&genSeq, &genSpace, &valid)
		if errors.Is(e, sql.ErrNoRows) || !valid {
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			return errors.New("重建输入或候选状态已变化")
		}
		if e != nil {
			return e
		}
		retiredPrev := false
		var prevOrgID int64
		if e := tx.QueryRowContext(ctx, "SELECT id FROM organizations WHERE gen_id=? AND asset=? AND state='active'", genSeq, v.Asset).Scan(&prevOrgID); e == nil && prevOrgID != orgID {
			retiredPrev = true
			if e := s.retireOrganization(ctx, tx, prevOrgID); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "DELETE FROM vector_delta WHERE organization=?", prevOrgID); e != nil {
				return e
			}
		} else if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var pubSeq int64
		if e := tx.QueryRowContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='pub_seq' RETURNING value").Scan(&pubSeq); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "UPDATE organizations SET state='active',pub_seq=? WHERE id=?", pubSeq, orgID); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM organization_heads WHERE gen_id=? AND asset=?", genSeq, v.Asset); e != nil {
			return e
		}
		resVec, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO vector_delta(organization,space) SELECT ?,? WHERE EXISTS(SELECT 1 FROM vectors WHERE organization=?)", orgID, genSpace, orgID)
		if e != nil {
			return e
		}
		addedDelta, _ := resVec.RowsAffected()
		if retiredPrev || !s.isSpaceDepletionCleanAt(genSpace, s.vecDepleteSeq.Load()) {
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_pack',?,'rebuild')", genSpace); e != nil {
				return e
			}
			needWake = true
		} else if addedDelta > 0 {
			resPack, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT 'vector_pack',?,'rebuild' WHERE (SELECT count(*) FROM vector_delta WHERE space=?)>=256", genSpace, genSpace)
			if e != nil {
				return e
			}
			if n, _ := resPack.RowsAffected(); n > 0 {
				needWake = true
			}
		}
		if !header.HasSemanticResult() {
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO semantic_jobs(asset,revision,reason) SELECT id,revision,'rebuild' FROM live_assets WHERE id=? AND revision=?", v.Asset, v.Revision); e != nil {
				return e
			}
		}
		return nil
	})
	if err == nil && needWake {
		s.wakeMaintenance()
	}
	return err
}

// RemoveRebuildAsset removes a deleted or forgotten asset from a building
// candidate generation so catch-up never retains non-live entries.
func (s *Store) RemoveRebuildAsset(ctx context.Context, generation, asset string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var orgID int64
		err := tx.QueryRowContext(ctx, "SELECT o.id FROM generations g JOIN organizations o ON o.gen_id=g.seq AND o.asset=? AND o.state='active' WHERE g.id=?", asset, generation).Scan(&orgID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.retireOrganization(ctx, tx, orgID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM vector_delta WHERE organization=?", orgID)
		return err
	})
}

// ScanRebuildDelta scans live_assets, oldGen, and candGen in bounded pages to
// identify all 5 categories of concurrent drift and measure total byte/fanout
// convergence work. Memory usage is strictly O(1): no cross-page seen maps,
// and returned Upserts/Removals slices are capped at RebuildDeltaBatchUpserts
// and RebuildDeltaBatchRemovals while exact scalar totals cover the full corpus.
func (s *Store) ScanRebuildDelta(ctx context.Context, oldGen, candGen string) (RebuildDeltaSummary, error) {
	var out RebuildDeltaSummary

	var candGenSeq, oldGenSeq int64
	if err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", candGen).Scan(&candGenSeq); e != nil {
			return e
		}
		if oldGen != "" {
			if e := q.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", oldGen).Scan(&oldGenSeq); e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
		}
		return nil
	}); err != nil {
		return out, err
	}

	// 1) Single-pass ordered scan over searchable_assets (active + archived).
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		page, err := s.ScanSearchableAssets(ctx, cursor, 64*1024)
		if err != nil {
			return out, err
		}
		for _, m := range page.Items {
			var need bool
			var fanout int
			err := s.view(ctx, func(q queryer) error {
				var candOrgID int64
				var candSnapshot, candStatus, candWorkID string
				var candRev uint64
				var candSeq int64
				cErr := q.QueryRowContext(ctx, `SELECT id,revision,snapshot,status,work_id,pub_seq
 FROM organizations
 WHERE gen_id=? AND asset=? AND state='active'`, candGenSeq, m.ID).Scan(&candOrgID, &candRev, &candSnapshot, &candStatus, &candWorkID, &candSeq)
				if errors.Is(cErr, sql.ErrNoRows) {
					need = true
				} else if cErr != nil {
					return cErr
				} else if candRev != m.Revision {
					need = true
				}
				if !need && oldGenSeq > 0 {
					var oldOrgID int64
					var oldSnapshot, oldStatus, oldWorkID string
					var oldRev uint64
					var oldSeq int64
					oErr := q.QueryRowContext(ctx, `SELECT id,revision,snapshot,status,work_id,pub_seq
 FROM organizations
 WHERE gen_id=? AND asset=? AND state='active'`, oldGenSeq, m.ID).Scan(&oldOrgID, &oldRev, &oldSnapshot, &oldStatus, &oldWorkID, &oldSeq)
					if oErr == nil && oldRev == m.Revision {
						oldValid, vErr := organizationInputsCurrentScope(ctx, q, oldOrgID, true)
						if vErr == nil && oldValid && (oldSeq > candSeq || oldSnapshot != candSnapshot || oldStatus != candStatus || oldWorkID != candWorkID) {
							need = true
						}
					} else if oErr != nil && !errors.Is(oErr, sql.ErrNoRows) {
						return oErr
					}
				}
				if !need {
					candValid, vErr := organizationInputsCurrentScope(ctx, q, candOrgID, true)
					if vErr != nil {
						return vErr
					}
					if !candValid {
						need = true
					}
				}
				if need {
					_ = q.QueryRowContext(ctx, "SELECT count(*) FROM dependencies WHERE asset=?", m.ID).Scan(&fanout)
				}
				return nil
			})
			if err != nil {
				return out, err
			}
			if need {
				out.TotalUpserts++
				out.ContentBytes += m.ContentBytes
				out.DependencyFanout += fanout
				if len(out.Upserts) < RebuildDeltaBatchUpserts {
					out.Upserts = append(out.Upserts, m)
				} else {
					out.HasMore = true
				}
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}

	// 2) Cursor-paginated scan of candidate organizations for deleted/forgotten assets.
	candCursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		var batch []string
		err := s.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT o.asset FROM organizations o LEFT JOIN searchable_assets a ON a.id=o.asset WHERE o.gen_id=? AND o.state='active' AND a.id IS NULL AND o.asset>? ORDER BY o.asset LIMIT ?`, candGenSeq, candCursor, RebuildDeltaBatchRemovals)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var asset string
				if e = rows.Scan(&asset); e != nil {
					return e
				}
				batch = append(batch, asset)
			}
			return rows.Err()
		})
		if err != nil {
			return out, err
		}
		if len(batch) == 0 {
			break
		}
		for _, asset := range batch {
			out.TotalRemovals++
			if len(out.Removals) < RebuildDeltaBatchRemovals {
				out.Removals = append(out.Removals, asset)
			} else {
				out.HasMore = true
			}
		}
		candCursor = batch[len(batch)-1]
	}
	return out, nil
}

// FinishRebuild validates incrementally without pinning a corpus-wide read or
// write transaction. The final epoch comparison makes that validation atomic.
func (s *Store) FinishRebuild(ctx context.Context, id string, before RetrievalStamp) error {
	cursor := ""
	for {
		page, e := s.ScanSearchableAssets(ctx, cursor, 4096)
		if e != nil {
			return e
		}
		for _, m := range page.Items {
			if _, e = s.CurrentOrganizationScope(ctx, id, m.ID, true); e != nil {
				return e
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	return contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			var now RetrievalStamp
			if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&now.Assets); e != nil {
				return e
			}
			if e := tx.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&now.Generation, &now.Derived); e != nil {
				return e
			}
			if now != before {
				return errors.New("重建期间资料或组织已变化，保留原世代")
			}
			var state string
			if e := tx.QueryRowContext(ctx, "SELECT state FROM generations WHERE id=?", id).Scan(&state); e != nil {
				return e
			}
			if state != "building" {
				return errors.New("候选世代不可发布")
			}
			if _, e := tx.ExecContext(ctx, "UPDATE generations SET state='retired' WHERE id=?", before.Generation); e != nil {
				return e
			}
			s.bumpVectorDepletion()
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('generation',?,'replaced')", before.Generation); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "UPDATE generations SET state='active' WHERE id=?", id); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "UPDATE derived_state SET generation=?,epoch=epoch+1 WHERE singleton=1", id); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='generation' AND id=?", id); e != nil {
				return e
			}
			_, e := tx.ExecContext(ctx, "DELETE FROM rebuild_state WHERE singleton=1 AND generation=?", id)
			return e
		})
	})
}

// FinishRebuildCatchUp validates all live organizations recursively via
// CurrentOrganization/organizationInputsCurrent under the Phase 3 rebuild
// barrier and atomically switches derived_state to candGen while retiring
// oldGen into derived_reclaim (single active generation).
func (s *Store) FinishRebuildCatchUp(ctx context.Context, candGen string, before RetrievalStamp, beforeDeletion uint64) error {
	cursor := ""
	for {
		page, e := s.ScanSearchableAssets(ctx, cursor, 64*1024)
		if e != nil {
			return e
		}
		for _, m := range page.Items {
			if _, e = s.CurrentOrganizationScope(ctx, candGen, m.ID, true); e != nil {
				return fmt.Errorf("候选世代资产 %s 依赖校验未通过: %w", m.ID, e)
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	return contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			var now RetrievalStamp
			if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&now.Assets); e != nil {
				return e
			}
			dsErr := tx.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&now.Generation, &now.Derived)
			if dsErr != nil && !errors.Is(dsErr, sql.ErrNoRows) {
				return dsErr
			}
			var nowDeletion uint64
			if e := tx.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&nowDeletion); e != nil {
				return e
			}
			if now != before || nowDeletion != beforeDeletion {
				return fmt.Errorf("%w: 切换栅栏期间资料、组织或遗忘状态已变化", ErrRebuildBusyRetryable)
			}
			var candGenSeq int64
			var state string
			if e := tx.QueryRowContext(ctx, "SELECT seq,state FROM generations WHERE id=?", candGen).Scan(&candGenSeq, &state); e != nil {
				return e
			}
			if state != "building" {
				return errors.New("候选世代不可发布")
			}
			var missingOrStale int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM searchable_assets a LEFT JOIN organizations o ON o.gen_id=? AND o.asset=a.id AND o.state='active' WHERE o.id IS NULL OR o.revision<>a.revision`, candGenSeq).Scan(&missingOrStale); e != nil {
				return e
			}
			if missingOrStale > 0 {
				return fmt.Errorf("候选世代缺少或过期 %d 条可检索资产", missingOrStale)
			}
			var orphanCand int
			if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM organizations o LEFT JOIN searchable_assets a ON a.id=o.asset WHERE o.gen_id=? AND o.state='active' AND a.id IS NULL`, candGenSeq).Scan(&orphanCand); e != nil {
				return e
			}
			if orphanCand > 0 {
				return fmt.Errorf("候选世代残留 %d 条已擦除资产", orphanCand)
			}
			if before.Generation != "" {
				if _, e := tx.ExecContext(ctx, "UPDATE generations SET state='retired' WHERE id=?", before.Generation); e != nil {
					return e
				}
				if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('generation',?,'replaced')", before.Generation); e != nil {
					return e
				}
				if _, e := tx.ExecContext(ctx, "UPDATE derived_state SET generation=?,epoch=epoch+1 WHERE singleton=1", candGen); e != nil {
					return e
				}
			} else {
				if _, e := tx.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1) ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation,epoch=epoch+1", candGen); e != nil {
					return e
				}
			}
			if _, e := tx.ExecContext(ctx, "UPDATE generations SET state='active' WHERE seq=?", candGenSeq); e != nil {
				return e
			}
			if e := reconcileLexicalStatsTx(ctx, tx); e != nil {
				return e
			}
			// Strictly JOIN live_assets so archived assets are NEVER queued into semantic_jobs (§4.3.2 #2).
			if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO semantic_jobs(asset,revision,reason)
 SELECT o.asset,o.revision,'restored'
 FROM organizations o
 JOIN live_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE o.gen_id=? AND o.state='active' AND o.status='pending'`, candGenSeq); e != nil {
				return e
			}
			// Reset budget counters on generation switch (§4.1.2 #1).
			if _, e := tx.ExecContext(ctx, `UPDATE organization_execution SET request_id='',token='',expires=0,attempts=0,tokens_used=0,uncertain_state=0,last_block_reason='',covered_end_rune=0`); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_state_mode',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", DerivedStatePopulated); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_schema',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", CurrentDerivedSchema); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_layout',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", strconv.Itoa(CurrentDerivedLayout)); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind='generation' AND id=?", candGen); e != nil {
				return e
			}
			_, e := tx.ExecContext(ctx, "DELETE FROM rebuild_state WHERE singleton=1")
			return e
		})
	})
}

// CheckRuntimeDiskFloor verifies at least 128 MiB free space remains on the
// store's volume during long rebuild/upgrade loops.
func (s *Store) CheckRuntimeDiskFloor() error {
	if s.path == "" {
		return nil
	}
	if err := resourcebudget.CheckFree(s.path, 128*uint64(resourcebudget.MiB)); err != nil {
		return fmt.Errorf("%w: %v", ErrInsufficientDiskSpace, err)
	}
	return nil
}
