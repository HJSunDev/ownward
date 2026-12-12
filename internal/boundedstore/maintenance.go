package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func (s *Store) initializeMaintenance(ctx context.Context) error {
	return s.writer.QueryRowContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='run_epoch' RETURNING value").Scan(&s.runEpoch)
}
func (s *Store) wakeMaintenance() {
	select {
	case s.maintenanceWake <- struct{}{}:
	default:
	}
}
func (s *Store) wakeWALRetry() {
	select {
	case s.walRetryWake <- struct{}{}:
	default:
	}
}
func (s *Store) bumpVectorDepletion() {
	s.vecDepleteSeq.Add(1)
}
func (s *Store) isSpaceDepletionCleanAt(space string, seq uint64) bool {
	if space == "" || seq == 0 {
		return false
	}
	s.vecCheckedMu.Lock()
	checked := s.vecCheckedSeq[space]
	s.vecCheckedMu.Unlock()
	return checked >= seq
}
func (s *Store) markSpaceDepletionClean(space string, seq uint64) {
	if space == "" || seq == 0 {
		return
	}
	s.vecCheckedMu.Lock()
	if seq > s.vecCheckedSeq[space] {
		s.vecCheckedSeq[space] = seq
	}
	s.vecCheckedMu.Unlock()
}
func (s *Store) startMaintenance() {
	s.maintenanceLifecycleMu.Lock()
	if s.maintenanceStopped || s.maintenanceCancel != nil {
		s.maintenanceLifecycleMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(workContext(context.Background(), maintenanceWork))
	s.maintenanceCancel = cancel
	done := make(chan struct{})
	s.maintenanceDone = done
	s.maintenanceLifecycleMu.Unlock()
	go func() {
		defer close(done)
		var hasUrgentPurge bool
		_ = s.view(workContext(ctx, controlWork), func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning' LIMIT 1)").Scan(&hasUrgentPurge)
		})
		if !hasUrgentPurge {
			select {
			case <-ctx.Done():
				return
			case <-s.maintenanceWake:
			case <-time.After(750 * time.Millisecond):
			}
		}
		runFull := true
		retryDelay := time.Duration(0)
		for {
			if runFull {
				for {
					more, e := s.Maintain(ctx)
					s.maintenanceMu.Lock()
					s.maintenanceErr = e
					s.maintenanceMu.Unlock()
					if e != nil || !more {
						break
					}
				}
			} else {
				e := s.maintainWAL(ctx)
				if e != nil {
					s.maintenanceMu.Lock()
					s.maintenanceErr = e
					s.maintenanceMu.Unlock()
				}
			}
			s.readerMu.Lock()
			needPurge := s.purgeRetryPending
			needWAL := s.walRetryPending
			s.readerMu.Unlock()
			if needPurge || needWAL {
				if retryDelay == 0 {
					retryDelay = 80 * time.Millisecond
				} else {
					retryDelay = min(500*time.Millisecond, retryDelay*2)
				}
				timer := time.NewTimer(retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-s.maintenanceWake:
					timer.Stop()
					runFull = true
				case <-s.walRetryWake:
					timer.Stop()
					runFull = needPurge
				case <-timer.C:
					runFull = needPurge
				}
				continue
			}
			retryDelay = 0
			select {
			case <-ctx.Done():
				return
			case <-s.maintenanceWake:
				runFull = true
			case <-s.walRetryWake:
				runFull = false
			}
		}
	}()
}

// Maintain executes one bounded batch. Durable jobs remain authoritative across
// cancellation; callers can drain the same queue without starting another worker.
func (s *Store) Maintain(ctx context.Context) (bool, error) {
	s.maintainRunCount.Add(1)
	foregroundOwned := ctx.Value(foregroundKey{}) == s
	// An execution helping with reclaim may itself own delivery material.
	// Only an independent drain can confirm all copies predating a barrier.
	var cleanedThrough uint64
	var pendingDelivery []DeliveryBlock
	if !foregroundOwned {
		if err := s.view(workContext(ctx, maintenanceWork), func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT coalesce(max(barrier_del_epoch),0) FROM purge_operations WHERE state='cleaning'").Scan(&cleanedThrough)
		}); err != nil {
			return false, err
		}
		if cleanedThrough > 0 {
			pendingDelivery = s.runRelatedCleanup()
		}
	}
	budget := resourcebudget.FromContext(ctx, s.budget)
	var release func()
	var e error
	if foregroundOwned {
		release, e = budget.Acquire(ctx, 256*1024, false)
	} else {
		// Acquire background budget BEFORE entering exclusive workAdmission so
		// background maintenance never holds the admission gate while yielding
		// to foreground budget waiters.
		release, e = budget.AcquireBackground(ctx, 256*1024)
	}
	if e != nil {
		return false, e
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	admittedWork := false
	if !foregroundOwned {
		if e := s.workAdmission.acquire(ctx, maintenanceWork); e != nil {
			return false, e
		}
		admittedWork = true
		defer func() {
			if admittedWork {
				s.workAdmission.release(maintenanceWork)
			}
		}()
	}
	if e := s.maintenanceBatch.acquire(ctx, maintenanceWork); e != nil {
		return false, e
	}
	defer s.maintenanceBatch.Unlock()
	ctx = workContext(ctx, maintenanceWork)
	if e := s.maintainWAL(ctx); e != nil {
		return false, e
	}
	more := false
	// Derived cache invalidation advances write_seq (audit) without fabricating a
	// new business write: the underlying asset/organization mutation already bumped
	// business_write_seq when accepted. This prevents draining a previous service's
	// queued invalidation_jobs during target open/probe from poisoning rollback checks.
	e = s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		var e error
		more, e = s.invalidateBatch(ctx, tx)
		return e
	})
	if e != nil || more {
		return more, e
	}
	// Pure physical cleanup steps do not mutate logical business state.
	e = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		var e error
		for _, step := range []func(context.Context, *sql.Tx) (bool, error){s.reclaimDeliveryLease, s.scrubPayloadBatch, s.recoverStage, s.reclaimPayload, s.reclaimDerived} {
			more, e = step(ctx, tx)
			if e != nil || more {
				return e
			}
		}
		return nil
	})
	if e != nil || more {
		return more, e
	}
	// Packing has its own bounded workspace and must not wait or block foreground
	// read/search admission while holding our 256 KiB budget or workAdmission.
	release()
	release = func() {}
	if admittedWork {
		admittedWork = false
		s.workAdmission.release(maintenanceWork)
	}
	if more, e = s.maintainVectors(ctx, cleanedThrough != 0); e != nil || more {
		return more, e
	}
	if more, e = s.cleanLexicalWorkspaces(ctx); e != nil || more {
		return more, e
	}
	if more, e = s.finishPurge(ctx, cleanedThrough, pendingDelivery); e != nil || more {
		return more, e
	}
	if cleanedThrough != 0 {
		pending, err := s.HasPendingPurge(ctx)
		if err != nil || !pending {
			return !pending, err
		}
	}
	if more, e = s.cleanCopies(ctx, false); e != nil || more {
		return more, e
	}
	return s.vacuumBatch(ctx)
}

// DrainMaintenance waits only for accepted storage work, not for new AI output.
func (s *Store) DrainMaintenance(ctx context.Context) error {
	for {
		more, e := s.Maintain(ctx)
		if e != nil {
			return e
		}
		if !more {
			return nil
		}
	}
}

func (s *Store) maintainWAL(ctx context.Context) error {
	if s.walBytes() < walPassive {
		s.readerMu.Lock()
		s.walRetryPending = false
		s.readerMu.Unlock()
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("存储已关闭")
	}
	if e := s.writeMu.acquire(ctx, maintenanceWork); e != nil {
		return e
	}
	defer s.writeMu.Unlock()
	if s.walBytes() < walPassive {
		s.walNeedsPassive = false
		s.readerMu.Lock()
		s.walRetryPending = false
		s.readerMu.Unlock()
		return nil
	}
	mode := "PASSIVE"
	if s.walBytes()+walTransactionReserve >= walOrdinary {
		s.setDraining(true)
		mode = "TRUNCATE"
	} else if !s.walNeedsPassive {
		s.readerMu.Lock()
		s.walRetryPending = false
		s.readerMu.Unlock()
		return nil
	}
	s.readerMu.Lock()
	beforeSeq := s.readerReleaseSeq
	s.readerMu.Unlock()
	ok, e := s.checkpointLocked(ctx, mode)
	if e == nil && ok {
		s.walNeedsPassive = false
		if mode == "TRUNCATE" {
			s.setDraining(false)
		}
		s.readerMu.Lock()
		s.walRetryPending = false
		s.readerMu.Unlock()
		return nil
	}
	s.walNeedsPassive = true
	s.readerMu.Lock()
	s.walRetryPending = true
	released := s.readerReleaseSeq != beforeSeq
	s.readerMu.Unlock()
	if released {
		s.wakeWALRetry()
	}
	return e
}

func (s *Store) recoverStage(ctx context.Context, tx *sql.Tx) (bool, error) {
	var kind, id string
	e := tx.QueryRowContext(ctx, `SELECT kind,id FROM staging_owners
 WHERE epoch<(SELECT value FROM store_meta WHERE key='run_epoch')
 AND NOT (kind='generation' AND EXISTS(SELECT 1 FROM rebuild_state WHERE singleton=1 AND generation=id))
 ORDER BY epoch,kind,id LIMIT 1`).Scan(&kind, &id)
	if errors.Is(e, sql.ErrNoRows) {
		e = tx.QueryRowContext(ctx, `SELECT id FROM payloads o WHERE state IN ('staging','ready')
 AND NOT EXISTS(SELECT 1 FROM reclaim_jobs r WHERE r.payload=o.id)
 AND NOT EXISTS(SELECT 1 FROM staging_owners w WHERE w.kind='payload' AND w.id=o.id)
 LIMIT 1`).Scan(&id)
		if e == nil {
			kind = "payload"
		} else if errors.Is(e, sql.ErrNoRows) {
			for _, v := range []struct{ kind, table string }{{"organization", "organizations"}, {"vector_block", "vector_blocks"}} {
				e = tx.QueryRowContext(ctx, `SELECT CAST(id AS TEXT) FROM `+v.table+` o WHERE o.state<>'active' AND o.state IN ('staging','ready')
 AND NOT EXISTS(SELECT 1 FROM derived_reclaim r WHERE r.kind=? AND r.id=CAST(o.id AS TEXT))
 AND NOT EXISTS(SELECT 1 FROM staging_owners w WHERE w.kind=? AND w.id=CAST(o.id AS TEXT))
 LIMIT 1`, v.kind, v.kind).Scan(&id)
				if e == nil {
					kind = v.kind
					break
				}
				if !errors.Is(e, sql.ErrNoRows) {
					return false, e
				}
			}
		}
		if errors.Is(e, sql.ErrNoRows) {
			return false, nil
		}
	}
	if e != nil {
		return false, e
	}
	if kind == "payload" {
		_, e = tx.ExecContext(ctx, `INSERT OR IGNORE INTO reclaim_jobs(payload,reason,asset_id,created_del_epoch)
 VALUES(?,'interrupted_stage',coalesce((SELECT asset_id FROM payloads WHERE id=?),''),`+currentDeletionEpochSQL+`)`, id, id)
	} else {
		_, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES(?,?,'interrupted_stage')", kind, id)
	}
	if e == nil {
		_, e = tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind=? AND id=?", kind, id)
	}
	return true, e
}

func deleteBatch(ctx context.Context, tx *sql.Tx, table, key string, id any, keys string, limit int) (bool, error) {
	// Table/key names are internal constants, never supplied by tool input.
	q := fmt.Sprintf("DELETE FROM %s WHERE (%s) IN (SELECT %s FROM %s WHERE %s=? LIMIT %d)", table, keys, keys, table, key, limit)
	r, e := tx.ExecContext(ctx, q, id)
	if e != nil {
		return false, e
	}
	n, e := r.RowsAffected()
	return n > 0, e
}

func (s *Store) reclaimPayload(ctx context.Context, tx *sql.Tx) (bool, error) {
	var id string
	e := tx.QueryRowContext(ctx, "SELECT payload FROM reclaim_jobs ORDER BY payload LIMIT 1").Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	var used bool
	if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE payload=? UNION ALL SELECT 1 FROM asset_originals WHERE payload=?)", id, id).Scan(&used); e != nil {
		return false, e
	}
	if used {
		return false, errors.New("回收任务仍引用当前原文或控制记录")
	}
	r, e := tx.ExecContext(ctx, "DELETE FROM postings WHERE (term,payload) IN (SELECT term,payload FROM postings WHERE payload=(SELECT id FROM lexical_payload_ids WHERE payload=?) LIMIT 16)", id)
	if e != nil {
		return false, e
	}
	n, e := r.RowsAffected()
	if e != nil || n > 0 {
		return n > 0, e
	}
	for _, v := range []struct {
		table, keys string
		n           int
	}{
		{"content_chunks", "payload,part,ordinal", 8},
		{"lexical_contexts", "payload,ordinal", 16}, {"explicit_links", "payload,ordinal", 64},
		{"lexical_documents", "payload", 1},
	} {
		if more, e := deleteBatch(ctx, tx, v.table, "payload", id, v.keys, v.n); e != nil || more {
			return more, e
		}
	}
	for _, q := range []string{"DELETE FROM lexical_payload_ids WHERE payload=?", "DELETE FROM reclaim_jobs WHERE payload=?", "DELETE FROM staging_owners WHERE kind='payload' AND id=?", "DELETE FROM payloads WHERE id=?"} {
		if _, e = tx.ExecContext(ctx, q, id); e != nil {
			return false, e
		}
	}
	return true, nil
}

func (s *Store) retireOrganization(ctx context.Context, tx *sql.Tx, id int64) error {
	// Record tombstone ONLY when retiring an active head; rejected staging/ready
	// candidates never advance the expected head pointer.
	if _, e := tx.ExecContext(ctx, `INSERT INTO organization_heads(gen_id,asset,organization)
 SELECT gen_id,asset,id FROM organizations WHERE id=? AND state='active'
 ON CONFLICT(gen_id,asset) DO UPDATE SET organization=excluded.organization`, id); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, "UPDATE organizations SET state='retired' WHERE id=?", id); e != nil {
		return e
	}
	s.bumpVectorDepletion()
	_, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('organization',?,'invalidated')", formatIntID(id))
	return e
}

// retireContainingVectorBlocksTx atomically rescues surviving active neighbor vectors
// into vector_delta, durably queues filter/pack cleanup, and retires any containing
// active vector_blocks BEFORE vector_members rows for orgID are physically deleted.
func retireContainingVectorBlocksTx(ctx context.Context, tx *sql.Tx, orgID int64) (bool, error) {
	if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT 'vector_filter',CAST(block AS TEXT),'member_retired' FROM vector_members WHERE organization=?", orgID); e != nil {
		return false, e
	}
	if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO vector_delta(organization,space)
 SELECT v.organization,b.space
 FROM vector_members target
 JOIN vector_blocks b ON b.id=target.block AND b.state='active'
 JOIN vector_members m ON m.block=b.id AND m.organization<>target.organization
 JOIN vectors v ON v.organization=m.organization
 JOIN organizations o ON o.id=v.organization AND o.state='active'
 WHERE target.organization=?
 AND NOT EXISTS(SELECT 1 FROM vector_members m2 JOIN vector_blocks b2 ON b2.id=m2.block AND b2.id<>b.id AND b2.state='active' WHERE m2.organization=v.organization)`, orgID); e != nil {
		return false, e
	}
	if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO derived_reclaim(kind,id,reason)
 SELECT 'vector_pack',b.space,'member_retired'
 FROM vector_members target
 JOIN vector_blocks b ON b.id=target.block AND b.state='active'
 WHERE target.organization=?`, orgID); e != nil {
		return false, e
	}
	res, e := tx.ExecContext(ctx, `UPDATE vector_blocks SET state='retired'
 WHERE id IN (SELECT block FROM vector_members WHERE organization=?) AND state='active'`, orgID)
	if e != nil {
		return false, e
	}
	n, e := res.RowsAffected()
	return n > 0, e
}

func (s *Store) reclaimDerived(ctx context.Context, tx *sql.Tx) (bool, error) {
	var kind, id string
	e := tx.QueryRowContext(ctx, "SELECT kind,id FROM derived_reclaim WHERE kind IN ('organization','generation','vector_block') ORDER BY (kind='generation'),kind,id LIMIT 1").Scan(&kind, &id)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	switch kind {
	case "organization":
		orgID, pErr := parseIntID(id)
		if pErr == nil {
			var current bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM organizations WHERE id=? AND state='active')", orgID).Scan(&current); e != nil {
				return false, e
			}
			if current {
				return false, errors.New("回收任务仍引用当前组织结果")
			}
			// 块头和筛选页也包含成员信息；删除成员前原子救援存活邻居并退役该块，杜绝活动块缺成员序号。
			if retiredBlocks, rErr := retireContainingVectorBlocksTx(ctx, tx, orgID); rErr != nil {
				return false, rErr
			} else if retiredBlocks {
				s.bumpVectorDepletion()
			}
			for _, v := range []struct {
				table, keys string
				n           int
			}{
				{"organization_chunks", "organization,ordinal", 8}, {"graph_links", "organization,ordinal", 2},
				{"graph_units", "organization,id", 8}, {"graph_names", "term,organization", 64},
				{"organization_contexts", "organization,ordinal", 16},
				{"organization_headers", "organization", 1}, {"vector_members", "block,ordinal", 16},
				{"vector_delta", "organization", 1}, {"vectors", "organization", 1},
				{"dependencies", "organization,asset,revision,snapshot", 64},
			} {
				if more, e := deleteBatch(ctx, tx, v.table, "organization", orgID, v.keys, v.n); e != nil || more {
					return more, e
				}
			}
			// Dispose of a generation-only pending job along with its last retired
			// candidate row. Keep any replacement or active-generation work.
			if _, e = tx.ExecContext(ctx, `DELETE FROM semantic_jobs WHERE asset=(SELECT asset FROM organizations WHERE id=?)
 AND reason=(SELECT 'rebuild:'||g.id FROM organizations o JOIN generations g ON g.seq=o.gen_id WHERE o.id=?)
 AND NOT EXISTS(SELECT 1 FROM derived_state d WHERE 'rebuild:'||d.generation=semantic_jobs.reason)
 AND NOT EXISTS(SELECT 1 FROM organizations active WHERE active.gen_id=(SELECT gen_id FROM organizations WHERE id=?) AND active.asset=semantic_jobs.asset AND active.state='active')`, orgID, orgID, orgID); e != nil {
				return false, e
			}
			if _, e = tx.ExecContext(ctx, "DELETE FROM organizations WHERE id=?", orgID); e != nil {
				return false, e
			}
		}
	case "generation":
		var active bool
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE generation=?)", id).Scan(&active); e != nil {
			return false, e
		}
		if active {
			return false, errors.New("不能回收活动世代")
		}
		var genSeq int64
		gErr := tx.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", id).Scan(&genSeq)
		if gErr != nil && !errors.Is(gErr, sql.ErrNoRows) {
			return false, gErr
		}
		if gErr == nil {
			var orgID int64
			e = tx.QueryRowContext(ctx, "SELECT id FROM (SELECT id FROM organizations WHERE gen_id=? AND state='active' LIMIT 1) UNION ALL SELECT id FROM (SELECT id FROM organizations WHERE state<>'active' AND gen_id=? LIMIT 1) LIMIT 1", genSeq, genSeq).Scan(&orgID)
			if e == nil {
				return true, s.retireOrganization(ctx, tx, orgID)
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return false, e
			}
			if more, e := deleteBatch(ctx, tx, "organization_heads", "gen_id", genSeq, "gen_id,asset", 64); e != nil || more {
				return more, e
			}
			if _, e = tx.ExecContext(ctx, "DELETE FROM generations WHERE seq=?", genSeq); e != nil {
				return false, e
			}
			s.bumpVectorDepletion()
		}
	case "vector_block":
		blockID, pErr := parseIntID(id)
		if pErr == nil {
			var active bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM vector_blocks WHERE id=? AND state='active')", blockID).Scan(&active); e != nil {
				return false, e
			}
			if active {
				return false, errors.New("不能回收活动向量块")
			}
			if more, e := deleteBatch(ctx, tx, "vector_members", "block", blockID, "block,ordinal", 64); e != nil || more {
				return more, e
			}
			loKey, hiKey := filterPageKeyBounds(blockID)
			r, e := tx.ExecContext(ctx, "DELETE FROM vector_filter_pages WHERE key IN (SELECT key FROM vector_filter_pages WHERE key>=? AND key<? LIMIT 4)", loKey, hiKey)
			if e != nil {
				return false, e
			}
			if n, e := r.RowsAffected(); e != nil || n > 0 {
				return n > 0, e
			}
			if _, e = tx.ExecContext(ctx, "DELETE FROM vector_blocks WHERE id=?", blockID); e != nil {
				return false, e
			}
			s.bumpVectorDepletion()
		}
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM derived_reclaim WHERE kind=? AND id=?", kind, id); e != nil {
		return false, e
	}
	_, e = tx.ExecContext(ctx, "DELETE FROM staging_owners WHERE kind=? AND id=?", kind, id)
	return true, e
}

func (s *Store) vacuumBatch(ctx context.Context) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false, errors.New("存储已关闭")
	}
	if e := s.admitWrite(ctx); e != nil {
		return false, e
	}
	defer s.writeMu.Unlock()
	var free int
	if e := s.writer.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&free); e != nil {
		return false, e
	}
	if free <= 512 {
		return false, nil
	}
	// Consume the result so SQLite performs every requested incremental step.
	rows, e := s.writer.QueryContext(ctx, "PRAGMA incremental_vacuum(64)")
	if e != nil {
		return false, e
	}
	defer rows.Close()
	for rows.Next() {
	}
	if rErr := rows.Err(); rErr != nil {
		return false, rErr
	}
	s.walNeedsPassive = true
	return true, nil
}

func (s *Store) awaitReclaim(ctx context.Context) error {
	if classOf(ctx) == controlWork {
		return nil
	}
	s.maintenanceMu.Lock()
	failure := s.maintenanceErr
	s.maintenanceMu.Unlock()
	if failure != nil && !errors.Is(failure, context.Canceled) {
		return fmt.Errorf("存储维护未完成: %w", failure)
	}
	for {
		var backlog int64
		e := s.view(workContext(ctx, maintenanceWork), func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='reclaim_bytes'").Scan(&backlog)
		})
		if e != nil || backlog < 64*resourcebudget.MiB {
			return e
		}
		more, e := s.Maintain(ctx)
		if e != nil {
			return e
		}
		if !more {
			return errors.New("回收积压无法推进，未接受新的替换")
		}
	}
}
