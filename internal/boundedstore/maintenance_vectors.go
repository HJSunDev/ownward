package boundedstore

import (
	"context"
	"database/sql"
	"errors"
)

const depletedVectorBlockExistsSQL = `SELECT EXISTS(
 SELECT 1 FROM vector_blocks b
 WHERE b.space=? AND b.state='active'
 AND (
  SELECT count(*) FROM vector_members m
  JOIN organizations o ON o.id=m.organization AND o.state='active'
  JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
  JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
  WHERE m.block=b.id
 )*4<=b.members*3
)`

func (s *Store) hasDepletedVectorBlock(ctx context.Context, q queryer, space string) (bool, error) {
	s.vecDepleteScanCount.Add(1)
	var has bool
	err := q.QueryRowContext(ctx, depletedVectorBlockExistsSQL, space, space).Scan(&has)
	return has, err
}

func (s *Store) isVectorSpacePackEligible(ctx context.Context, space string) (bool, uint64, error) {
	snapSeq := s.vecDepleteSeq.Load()
	var deltaCount int
	var depleted bool
	checkedClean := s.isSpaceDepletionCleanAt(space, snapSeq)
	err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM vector_delta WHERE space=?", space).Scan(&deltaCount); e != nil {
			return e
		}
		if deltaCount >= 256 || checkedClean {
			return nil
		}
		var e error
		depleted, e = s.hasDepletedVectorBlock(ctx, q, space)
		return e
	})
	if err != nil {
		return false, snapSeq, err
	}
	if deltaCount >= 256 || depleted {
		return true, snapSeq, nil
	}
	if !checkedClean {
		s.markSpaceDepletionClean(space, snapSeq)
	}
	return false, snapSeq, nil
}

func (s *Store) maintainVectors(ctx context.Context, delayPack bool) (bool, error) {
	var kind, id string
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT kind,id FROM derived_reclaim WHERE kind IN ('vector_filter','vector_pack') ORDER BY kind,id LIMIT 1").Scan(&kind, &id)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if kind == "vector_filter" {
		s.vectorMu.Lock()
		defer s.vectorMu.Unlock()
		blockID, pErr := parseIntID(id)
		e = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
			if pErr == nil {
				// Filters are disposable; exact vectors remain authoritative and searchable.
				if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO vector_delta(organization,space)
 SELECT v.organization,b.space
 FROM vector_members m
 JOIN vector_blocks b ON b.id=m.block
 JOIN vectors v ON v.organization=m.organization
 JOIN organizations o ON o.id=v.organization AND o.state='active'
 WHERE m.block=?
 AND NOT EXISTS(SELECT 1 FROM vector_members m2 JOIN vector_blocks b2 ON b2.id=m2.block AND b2.id<>b.id AND b2.state='active' WHERE m2.organization=v.organization)`, blockID); e != nil {
					return e
				}
				if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT 'vector_pack',space,'filter_repair' FROM vector_blocks WHERE id=?", blockID); e != nil {
					return e
				}
				if _, e := tx.ExecContext(ctx, "UPDATE vector_blocks SET state='retired' WHERE id=?", blockID); e != nil {
					return e
				}
				s.bumpVectorDepletion()
				if _, e := tx.ExecContext(ctx, "INSERT INTO derived_reclaim(kind,id,reason) VALUES('vector_block',?,'filter_repair') ON CONFLICT(kind,id) DO NOTHING", id); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(ctx, "DELETE FROM derived_reclaim WHERE kind='vector_filter' AND id=?", id)
			return e
		})
		return true, e
	}
	// 弃用过滤块已在上方处理。剩余向量仍可经 delta 查询，重新装块不占用擦除收尾所需的额度。
	if delayPack {
		return false, nil
	}
	eligible, _, e := s.isVectorSpacePackEligible(ctx, id)
	if e != nil {
		return false, e
	}
	if eligible {
		if _, e = s.PackVectors(withBookkeepingSeq(ctx), id, false); e != nil {
			return false, e
		}
		return true, nil
	}
	var deleted int64
	e = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		if !s.isSpaceDepletionCleanAt(id, s.vecDepleteSeq.Load()) {
			return nil
		}
		res, e := tx.ExecContext(ctx, "DELETE FROM derived_reclaim WHERE kind='vector_pack' AND id=? AND (SELECT count(*) FROM vector_delta WHERE space=?)<256", id, id)
		if e != nil {
			return e
		}
		deleted, e = res.RowsAffected()
		return e
	})
	_ = deleted
	return true, e
}

const packableDeltaCountSQL = `SELECT count(*) FROM vector_delta vd
 JOIN vectors v ON v.organization=vd.organization
 JOIN organizations o ON o.id=vd.organization AND o.state='active'
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE vd.space=?`

func (s *Store) countPackableDelta(ctx context.Context, space string) (int, error) {
	var n int
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, packableDeltaCountSQL, space, space).Scan(&n)
	})
	return n, err
}

// PackAllVectors packs all pending vector_delta entries across active/building
// vector spaces, looping forced tail packing whenever merging an underfull block
// hits vectorBlockMaxMembers and leaves residual delta entries, and verifying
// strict forward progress until vector_delta is completely drained.
func (s *Store) PackAllVectors(ctx context.Context) error {
	var spaces []string
	if err := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, "SELECT DISTINCT space FROM vector_delta ORDER BY space")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var sp string
			if e = rows.Scan(&sp); e != nil {
				return e
			}
			spaces = append(spaces, sp)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	for _, sp := range spaces {
		for {
			packed, err := s.PackVectors(ctx, sp, false)
			if err != nil {
				return err
			}
			if packed == 0 {
				break
			}
		}
		for {
			before, err := s.countPackableDelta(ctx, sp)
			if err != nil {
				return err
			}
			if before == 0 {
				break
			}
			if _, err := s.PackVectors(ctx, sp, true); err != nil {
				return err
			}
			after, err := s.countPackableDelta(ctx, sp)
			if err != nil {
				return err
			}
			if after >= before {
				return errors.New("向量强制归块未能推进剩余增量")
			}
		}
		if err := s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `DELETE FROM vector_delta WHERE space=? AND organization NOT IN (
 SELECT v.organization FROM vectors v
 JOIN organizations o ON o.id=v.organization AND o.state='active'
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision)`, sp, sp)
			return e
		}); err != nil {
			return err
		}
	}
	return nil
}

// CompactIsolated executes a full WAL checkpoint + VACUUM on an exclusively
// owned isolated target store.
func (s *Store) CompactIsolated(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("存储已关闭")
	}
	if err := s.admitWrite(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	_, err := s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);")
	return err
}
