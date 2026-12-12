package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/viterin/vek/vek32"
)

const vectorDimensions = 512
const filterRowBytes = 260
const filterPageMembers = 62
const vectorBlockMaxMembers = 992

type vectorHeader struct {
	Version           int
	Lo, Width, Center [vectorDimensions]float64
	Radius, MaxNorm   float64
}

type vectorMember struct {
	organization int64
	asset        string
	values       []float32
}

type VectorStats struct {
	Blocks, PrunedBlocks, Coarse, Fine, Exact, CorruptFilters int
	PayloadBytes                                              int64
}

func vectorNorm(v []float32) float64 {
	sum := 0.0
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func normalizeVector(v []float32) []float32 {
	out := append([]float32(nil), v...)
	n := vectorNorm(v)
	if n > 0 {
		vek32.MulNumber_Inplace(out, float32(1/n))
	}
	return out
}

func decodeVector(data, digest []byte) ([]float32, error) {
	return decodeVectorInto(make([]float32, vectorDimensions), data, digest)
}

func decodeVectorInto(v []float32, data, digest []byte) ([]float32, error) {
	raw, err := decodeRawVectorBytes(data, digest)
	if err != nil {
		return nil, err
	}
	if cap(v) < vectorDimensions {
		v = make([]float32, vectorDimensions)
	} else {
		v = v[:vectorDimensions]
	}
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		if math.IsNaN(float64(v[i])) || math.IsInf(float64(v[i]), 0) {
			return nil, errors.New("原向量包含非有限值")
		}
	}
	n := vectorNorm(v)
	if n > 0 {
		vek32.MulNumber_Inplace(v, float32(1/n))
	}
	return v, nil
}

// Small indexing and semantic workspaces cannot also own a packing workspace.
// Pack at the outer boundary, and yield there again if a concurrent publisher
// fills the delta after admission. No child workspace or data transaction
// survives a retry.
type separateVectorPackingKey struct{}

var errVectorPackingNeeded = errors.New("vector publication requires a packing phase")

func (s *Store) WithVectorPublicationRoom(ctx context.Context, background bool, run func(context.Context) error) error {
	if ctx.Value(separateVectorPackingKey{}) != nil {
		return run(ctx)
	}
	phase := context.WithValue(ctx, separateVectorPackingKey{}, true)
	packCtx := ctx
	if background {
		packCtx = workContext(packCtx, maintenanceWork)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var full bool
		if err := s.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM vector_delta)>=?", vectorBlockMaxMembers).Scan(&full)
		}); err != nil {
			return err
		}
		if full {
			if err := s.boundDelta(packCtx); err != nil {
				return err
			}
		}
		err := run(phase)
		if !errors.Is(err, errVectorPackingNeeded) {
			return err
		}
	}
}
func (s *Store) boundDelta(ctx context.Context) error {
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM vector_delta WHERE NOT EXISTS(
 SELECT 1 FROM organizations o
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired'
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE o.id=vector_delta.organization AND o.state='active'
)`)
		return err
	}); err != nil {
		return err
	}
	for {
		var count int
		var space string
		err := s.view(ctx, func(q queryer) error {
			if e := q.QueryRowContext(ctx, "SELECT count(*) FROM vector_delta").Scan(&count); e != nil {
				return e
			}
			if count < vectorBlockMaxMembers {
				return nil
			}
			return q.QueryRowContext(ctx, "SELECT space FROM vector_delta GROUP BY space ORDER BY count(*) DESC,space LIMIT 1").Scan(&space)
		})
		if err != nil {
			return err
		}
		if count < vectorBlockMaxMembers {
			return nil
		}
		if ctx.Value(separateVectorPackingKey{}) != nil {
			return errVectorPackingNeeded
		}
		packed, err := s.PackVectors(ctx, space, true)
		if err != nil {
			return err
		}
		if packed == 0 {
			// 计数后，另一维护者可能已先清空所选空间。
			if err := s.view(ctx, func(q queryer) error {
				return q.QueryRowContext(ctx, "SELECT count(*) FROM vector_delta").Scan(&count)
			}); err != nil {
				return err
			}
			if count >= vectorBlockMaxMembers {
				return errors.New("向量增量归块未取得进展")
			}
			return nil
		}
	}
}

var errPackChanged = errors.New("归块期间来源已变化，需要重选")

// PackVectors 原子替换至多一个向量块，返回实际从增量中移出的数量。
func (s *Store) PackVectors(ctx context.Context, space string, force bool) (int, error) {
	for attempt := 0; ; attempt++ {
		n, err := s.packVectorBlock(ctx, space, force)
		if err != errPackChanged || attempt >= 2 {
			return n, err
		}
	}
}

func (s *Store) packVectorBlock(ctx context.Context, space string, force bool) (consumed int, failure error) {
	if !force {
		eligible, _, err := s.isVectorSpacePackEligible(ctx, space)
		if err != nil || !eligible {
			return 0, err
		}
	}
	budget := resourcebudget.FromContext(ctx, s.budget)
	var release func()
	var err error
	if classOf(ctx) == maintenanceWork && ctx.Value(foregroundKey{}) != s {
		release, err = budget.AcquireBackground(ctx, 3*resourcebudget.MiB)
	} else {
		release, err = budget.Acquire(ctx, 3*resourcebudget.MiB, false)
	}
	if err != nil {
		return 0, err
	}
	defer release()
	// A caller publishing a candidate may already own its rebuild workspace.
	// Reserve packing memory before the shared lock on every route.
	s.vectorMu.Lock()
	defer s.vectorMu.Unlock()
	var members []vectorMember
	var runEpoch int64
	var startDelEpoch uint64
	var old int64
	snapDeplete := s.vecDepleteSeq.Load()
	depletionClean := s.isSpaceDepletionCleanAt(space, snapDeplete)
	err = s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&runEpoch); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&startDelEpoch); e != nil {
			return e
		}
		var count int
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM vector_delta WHERE space=?", space).Scan(&count); e != nil {
			return e
		}
		if count < 256 && !force && depletionClean {
			return nil
		}
		if depletionClean {
			err := q.QueryRowContext(ctx, "SELECT id FROM vector_blocks WHERE space=? AND state='active' AND members<? ORDER BY members,id LIMIT 1", space, vectorBlockMaxMembers).Scan(&old)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if count < 256 && !force {
				return nil
			}
		} else {
			// Repack a depleted block even without new writes; otherwise coalesce a
			// partial block rather than creating one tiny block per small import.
			s.vecDepleteScanCount.Add(1)
			err := q.QueryRowContext(ctx, `SELECT id FROM (
 SELECT b.id,b.members,(
  SELECT count(*) FROM vector_members m
  JOIN organizations o ON o.id=m.organization AND o.state='active'
  JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
  JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
  WHERE m.block=b.id
 ) AS live
 FROM vector_blocks b WHERE b.space=? AND b.state='active'
) WHERE members<? OR live*4<=members*3 ORDER BY (live*4<=members*3) DESC,members,id LIMIT 1`, space, space, vectorBlockMaxMembers).Scan(&old)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if count < 256 && !force {
				if old == 0 {
					s.markSpaceDepletionClean(space, snapDeplete)
					return nil
				}
				var live, total int
				if err = q.QueryRowContext(ctx, `SELECT b.members,(
  SELECT count(*) FROM vector_members m
  JOIN organizations o ON o.id=m.organization AND o.state='active'
  JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
  JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
  WHERE m.block=b.id
 ) FROM vector_blocks b WHERE id=?`, space, old).Scan(&total, &live); err != nil {
					return err
				}
				if live*4 > total*3 {
					s.markSpaceDepletionClean(space, snapDeplete)
					return nil
				}
			}
		}
		rows, err := q.QueryContext(ctx, `SELECT v.organization,o.asset,v.data,v.digest
 FROM vectors v
 JOIN organizations o ON o.id=v.organization AND o.state='active'
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE v.organization IN (
  SELECT organization FROM vector_members WHERE block=?
  UNION SELECT organization FROM vector_delta WHERE space=?
 )
 ORDER BY CASE WHEN v.organization IN (SELECT organization FROM vector_members WHERE block=?) THEN 0 ELSE 1 END,v.organization
 LIMIT ?`, space, old, space, old, vectorBlockMaxMembers)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m vectorMember
			var data, digest []byte
			if err = rows.Scan(&m.organization, &m.asset, &data, &digest); err != nil {
				return err
			}
			m.values, err = decodeVector(data, digest)
			if err != nil {
				return err
			}
			members = append(members, m)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	if len(members) == 0 {
		if old != 0 {
			err = s.write(ctx, func(tx *sql.Tx) error {
				var live int
				if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM vector_members m
 JOIN organizations o ON o.id=m.organization AND o.state='active'
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE m.block=?`, space, old).Scan(&live); e != nil {
					return e
				}
				if live > 0 {
					return nil
				}
				if _, e := tx.ExecContext(ctx, "UPDATE vector_blocks SET state='retired' WHERE id=?", old); e != nil {
					return e
				}
				s.bumpVectorDepletion()
				_, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_block',?,'empty')", formatIntID(old))
				return e
			})
			return 0, err
		}
		return 0, nil
	}

	h := vectorHeader{Version: vectorHeaderVersion}
	for d := 0; d < vectorDimensions; d++ {
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, m := range members {
			x := float64(m.values[d])
			lo = math.Min(lo, x)
			hi = math.Max(hi, x)
			h.Center[d] += x / float64(len(members))
		}
		h.Lo[d] = lo
		h.Width[d] = (hi - lo) / 256
	}
	coarse, fine := make([]byte, len(members)*filterRowBytes), make([]byte, len(members)*filterRowBytes)
	for j, m := range members {
		r4, r8, rr := 0.0, 0.0, 0.0
		for d, x32 := range m.values {
			x := float64(x32)
			code := 0
			if h.Width[d] > 0 {
				code = min(255, max(0, int(math.Floor((x-h.Lo[d])/h.Width[d]))))
			}
			shift := uint(4 * (d % 2))
			coarse[j*filterRowBytes+d/2] |= byte(code>>4) << shift
			fine[j*filterRowBytes+d/2] |= byte(code&15) << shift
			c4 := h.Lo[d] + float64((code>>4)*16+8)*h.Width[d]
			c8 := h.Lo[d] + (float64(code)+0.5)*h.Width[d]
			r4 += (x - c4) * (x - c4)
			r8 += (x - c8) * (x - c8)
			rr += (x - h.Center[d]) * (x - h.Center[d])
		}
		r4Up := roundUpFloat32(math.Nextafter(math.Sqrt(r4)+1e-12, math.Inf(1)))
		r8Up := roundUpFloat32(math.Nextafter(math.Sqrt(r8)+1e-12, math.Inf(1)))
		binary.LittleEndian.PutUint32(coarse[j*filterRowBytes+256:], math.Float32bits(r4Up))
		binary.LittleEndian.PutUint32(fine[j*filterRowBytes+256:], math.Float32bits(r8Up))
		h.Radius = math.Max(h.Radius, math.Nextafter(math.Sqrt(rr)+1e-12, math.Inf(1)))
		h.MaxNorm = math.Max(h.MaxNorm, vectorNorm(m.values))
	}

	data := encodeVectorHeader(h)
	digest := sha256.Sum256(data)
	var id int64
	if err = s.write(ctx, func(tx *sql.Tx) error {
		res, e := tx.ExecContext(ctx, "INSERT INTO vector_blocks(space,dimensions,state,header,digest,members) VALUES(?,?,'staging',?,?,?)", space, vectorDimensions, data, digest[:], len(members))
		if e != nil {
			return e
		}
		id, e = res.LastInsertId()
		return e
	}); err != nil {
		return 0, err
	}
	idStr := formatIntID(id)
	defer func() {
		if failure == nil {
			return
		}
		clean := withBookkeepingSeq(context.WithoutCancel(ctx))
		err := s.write(clean, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(clean, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_block',?,'aborted')", idStr); e != nil {
				return e
			}
			if failure == errPackChanged {
				_, e := tx.ExecContext(clean, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_pack',?,'changed')", space)
				return e
			}
			return nil
		})
		if err != nil {
			failure = errors.Join(failure, err)
		}
	}()
	for page, start := 0, 0; start < len(members); page, start = page+1, start+filterPageMembers {
		end := min(len(members), start+filterPageMembers)
		if err = s.write(ctx, func(tx *sql.Tx) error {
			for level, plane := range [][]byte{coarse, fine} {
				part := plane[start*filterRowBytes : end*filterRowBytes]
				sum := sha256.Sum256(part)
				if _, e := tx.ExecContext(ctx, "INSERT INTO vector_filter_pages(key,data,digest) VALUES(?,?,?)", filterPageKey(id, level, page), part, sum[:]); e != nil {
					return e
				}
			}
			for j := start; j < end; j++ {
				if _, e := tx.ExecContext(ctx, "INSERT INTO vector_members(block,ordinal,organization) VALUES(?,?,?)", id, j, members[j].organization); e != nil {
					return e
				}
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		// 构块期间的擦除或成员替换不能被迟到的筛选页重新带回。
		var currentEpoch int64
		var currentDelEpoch uint64
		var currentMembers int
		if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&currentEpoch); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&currentDelEpoch); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM vector_members m
 JOIN vectors v ON v.organization=m.organization
 JOIN organizations o ON o.id=m.organization AND o.state='active'
 JOIN generations g ON g.seq=o.gen_id AND g.state<>'retired' AND g.space=?
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE m.block=?`, space, id).Scan(&currentMembers); e != nil {
			return e
		}
		if currentEpoch != runEpoch || currentDelEpoch != startDelEpoch {
			return errors.New("构块期间资料已变化，未发布旧筛选数据")
		}
		if currentMembers != len(members) {
			return errPackChanged
		}
		if old != 0 {
			retired, e := tx.ExecContext(ctx, "UPDATE vector_blocks SET state='retired' WHERE id=? AND state='active'", old)
			if e != nil {
				return e
			}
			n, e := retired.RowsAffected()
			if e != nil {
				return e
			}
			if n != 1 {
				return errPackChanged
			}
			s.bumpVectorDepletion()
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_block',?,'replaced')", formatIntID(old)); e != nil {
				return e
			}
		}
		result, e := tx.ExecContext(ctx, "UPDATE vector_blocks SET state='active' WHERE id=? AND state='staging'", id)
		if e != nil {
			return e
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(errors.New("待发布向量块已失效"), err)
		}
		removed, e := tx.ExecContext(ctx, "DELETE FROM vector_delta WHERE organization IN (SELECT organization FROM vector_members WHERE block=?)", id)
		if e != nil {
			return e
		}
		n, e := removed.RowsAffected()
		consumed = int(n)
		return e
	})
	if err != nil {
		return 0, err
	}
	return consumed, nil
}

func (s *Store) VectorSearch(ctx context.Context, generation, space string, query []float32, contexts []domain.Context, limit int) ([]Ranked, VectorStats, error) {
	return s.VectorSearchScope(ctx, generation, space, query, contexts, contract.LifecycleActive, limit)
}

func (s *Store) VectorSearchScope(ctx context.Context, generation, space string, query []float32, contexts []domain.Context, scope string, limit int) ([]Ranked, VectorStats, error) {
	stats := VectorStats{}
	if limit <= 0 {
		limit = 10
	}
	if limit > 400 {
		return nil, stats, errors.New("向量候选数量超过工具预算")
	}
	if len(query) != vectorDimensions {
		return nil, stats, nil
	}
	for _, x := range query {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil, stats, nil
		}
	}
	if vectorNorm(query) == 0 {
		return nil, stats, nil
	}
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*resourcebudget.MiB, false)
	if err != nil {
		return nil, stats, err
	}
	defer release()
	qv := normalizeVector(query)
	qn := vectorNorm(qv)
	best := []Ranked{}
	threshold := func() float64 {
		if len(best) < limit {
			return 0
		}
		return best[len(best)-1].Score
	}
	add := func(id string, score float64) {
		if score <= 0 {
			return
		}
		for _, hit := range best {
			if hit.ID == id {
				return
			}
		}
		best = append(best, Ranked{ID: id, Score: score, Signals: []string{"semantic"}})
		sort.Slice(best, func(a, b int) bool {
			if best[a].Score == best[b].Score {
				return best[a].ID < best[b].ID
			}
			return best[a].Score > best[b].Score
		})
		if len(best) > limit {
			best = best[:limit]
		}
	}
	hasCtxFilter := hasRequiredContexts(ctx, contexts)
	allowArchived := scope == contract.LifecycleArchived || scope == "all"
	if allowArchived {
		recordDeliveryAllowArchived(ctx)
	}
	scopeCond := "a.lifecycle_state=0"
	if scope == contract.LifecycleArchived {
		scopeCond = "a.lifecycle_state=1"
	} else if scope == "all" {
		scopeCond = "a.lifecycle_state IN (0,1)"
	}
	err = s.view(ctx, func(q queryer) error {
		var genSeq int64 = -1
		var genSpace string
		if e := q.QueryRowContext(ctx, "SELECT seq,space FROM generations WHERE id=?", generation).Scan(&genSeq, &genSpace); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		valid := func(org int64) (string, bool, error) {
			if genSeq <= 0 {
				return "", false, nil
			}
			var id, payload string
			e := q.QueryRowContext(ctx, `SELECT o.asset,a.payload FROM organizations o CROSS JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision AND `+scopeCond+` WHERE o.id=? AND o.gen_id=? AND o.state='active'`, org, genSeq).Scan(&id, &payload)
			if errors.Is(e, sql.ErrNoRows) {
				return "", false, nil
			}
			if e != nil {
				return "", false, e
			}
			ok, e := organizationInputsCurrentScope(ctx, q, org, allowArchived)
			if e != nil || !ok {
				return id, false, e
			}
			if !hasCtxFilter {
				return id, true, nil
			}
			ok, e = matchEffectiveContextRows(ctx, q, payload, org, contexts)
			return id, ok, e
		}
		eval := func(org int64) error {
			if genSeq <= 0 {
				return nil
			}
			if genSpace != space {
				_, ok, e := valid(org)
				if e != nil || !ok {
					return e
				}
				return sql.ErrNoRows
			}
			var data, digest []byte
			errVec := q.QueryRowContext(ctx, "SELECT data,digest FROM vectors WHERE organization=?", org).Scan(&data, &digest)
			if errors.Is(errVec, sql.ErrNoRows) {
				_, ok, e := valid(org)
				if e != nil || !ok {
					return e
				}
				return errVec
			}
			if errVec != nil {
				return errVec
			}
			v, e := decodeVector(data, digest)
			if e != nil {
				_, ok, vErr := valid(org)
				if vErr != nil || !ok {
					return vErr
				}
				return e
			}
			score := float64(vek32.Dot(qv, v))
			if score <= 0 || score < threshold() {
				stats.Exact++
				stats.PayloadBytes += int64(len(data))
				return nil
			}
			id, ok, e := valid(org)
			if e != nil || !ok {
				return e
			}
			stats.Exact++
			stats.PayloadBytes += int64(len(data))
			add(id, score)
			return nil
		}
		rows, e := q.QueryContext(ctx, "SELECT vd.organization FROM vector_delta vd JOIN organizations o ON o.id=vd.organization WHERE vd.space=? AND o.gen_id=? AND o.state='active' ORDER BY vd.organization", space, genSeq)
		if e != nil {
			return e
		}
		for rows.Next() {
			var org int64
			if e = rows.Scan(&org); e != nil {
				rows.Close()
				return e
			}
			if e = eval(org); e != nil {
				rows.Close()
				return e
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		// Block headers and sort keys live in a connection-local B-tree; the
		// directory never becomes a corpus-sized in-memory slice.
		if _, e = q.ExecContext(ctx, "CREATE TEMP TABLE IF NOT EXISTS vector_order_v7(id INTEGER PRIMARY KEY,priority REAL); DELETE FROM vector_order_v7;"); e != nil {
			return e
		}
		rows, e = q.QueryContext(ctx, "SELECT id,header,digest FROM vector_blocks WHERE space=? AND state='active' ORDER BY id", space)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id int64
			var data, digest []byte
			if e = rows.Scan(&id, &data, &digest); e != nil {
				rows.Close()
				return e
			}
			priority := math.MaxFloat64
			if h, ok := decodeVectorHeader(data, digest); ok {
				priority = 0
				for d, x := range qv {
					priority += float64(x) * h.Center[d]
				}
			}
			if _, e = q.ExecContext(ctx, "INSERT INTO vector_order_v7 VALUES(?,?)", id, priority); e != nil {
				rows.Close()
				return e
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		var blockCount int
		if e = q.QueryRowContext(ctx, "SELECT count(*) FROM vector_order_v7").Scan(&blockCount); e != nil {
			return e
		}
		if blockCount == 0 {
			return nil
		}

		// Peak in-memory footprint across a <=32-block cursor batch is strictly < 1.25 MiB
		// regardless of total block count in the store (well inside the 2 MiB budget):
		//   - 1 shared [256][2][16]float64 nibbleLUT: 64 KiB
		//   - 1 reusable [16][16120]byte page verify/score buffer: ~252 KiB
		//   - <=24 cached fine pages across batch: <=378 KiB
		//   - <=32 compactBlock entries + [32]int64 cursor page: <=130 KiB
		//   - <=31,744 compactCand entries (12 B each): <=372 KiB
		//   - 1 reusable subBuf (<=992 candidates) + vecDecodeBuf: ~26 KiB
		const maxBatchBlocks = 32
		const exactOrdBatch = 128
		type candidate struct {
			ordinal       int
			approx, upper float64
		}
		type fineSurvivor struct {
			ordinal   int
			fineUpper float64
		}
		type compactBlock struct {
			id        int64
			count     int
			epsilon   float64
			width     [vectorDimensions]float64
			corrupted bool
		}
		type compactCand struct {
			bIdx          uint16
			ordinal       uint16
			approx, upper float32
		}

		nibbleLUT := new([256][2][16]float64)
		blkPages := new([16][filterPageMembers * filterRowBytes]byte)
		var blkDigests [16][32]byte
		var blkLens [16]int
		var blkPresent [16]bool
		var blkValid [16]bool
		var blkApprox [16][filterPageMembers]float64
		parWorkers := min(4, max(1, runtime.GOMAXPROCS(0)))
		vecDecodeBuf := make([]float32, vectorDimensions)
		subBuf := make([]candidate, 0, vectorBlockMaxMembers)
		bStates := make([]compactBlock, 0, min(blockCount, maxBatchBlocks))
		globalCands := make([]compactCand, 0, min(blockCount*vectorBlockMaxMembers, maxBatchBlocks*vectorBlockMaxMembers))

		exactBlockByID := func(blockID int64) error {
			if err := s.write(context.WithValue(ctx, snapshotWriteKey{}, true), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_filter',?,'corrupt')", formatIntID(blockID))
				return err
			}); err != nil {
				return err
			}
			members, e := q.QueryContext(ctx, "SELECT organization FROM vector_members WHERE block=? ORDER BY ordinal", blockID)
			if e != nil {
				return e
			}
			defer members.Close()
			for members.Next() {
				var org int64
				if e = members.Scan(&org); e != nil {
					return e
				}
				if e = eval(org); e != nil {
					return e
				}
			}
			return members.Err()
		}

		buildCoarseLUT := func(width *[vectorDimensions]float64) {
			for b := 0; b < 256; b++ {
				w0 := float64(qv[2*b]) * width[2*b]
				w1 := float64(qv[2*b+1]) * width[2*b+1]
				for k := 0; k < 16; k++ {
					nibbleLUT[b][0][k] = float64(k*16) * w0
					nibbleLUT[b][1][k] = float64(k*16) * w1
				}
			}
		}

		buildFineLUT := func(width *[vectorDimensions]float64) {
			for b := 0; b < 256; b++ {
				w0 := float64(qv[2*b]) * width[2*b]
				w1 := float64(qv[2*b+1]) * width[2*b+1]
				for k := 0; k < 16; k++ {
					nibbleLUT[b][0][k] = (float64(k) - 7.5) * w0
					nibbleLUT[b][1][k] = (float64(k) - 7.5) * w1
				}
			}
		}

		evalBlockSlice := func(id int64, count int, epsilon float64, sub []candidate, loadedFine *[16][]byte, cacheBudget *int) (bool, error) {
			curT := threshold()
			var byPage [16][]int
			var needFetch [16]bool
			fetchCount := 0
			activePages := 0
			for ci, c := range sub {
				if c.upper < curT {
					continue
				}
				page := c.ordinal / filterPageMembers
				if page < 0 || page >= 16 {
					stats.CorruptFilters++
					if e := exactBlockByID(id); e != nil {
						return true, e
					}
					return true, nil
				}
				if len(byPage[page]) == 0 {
					activePages++
					if loadedFine == nil || loadedFine[page] == nil {
						needFetch[page] = true
						fetchCount++
					}
				}
				byPage[page] = append(byPage[page], ci)
			}
			if activePages == 0 {
				return false, nil
			}
			var survivors []fineSurvivor
			var needMask [vectorBlockMaxMembers]bool
			scoreFinePageBuf := func(fp int, fd []byte) {
				idxs := byPage[fp]
				for k, ci := range idxs {
					blkApprox[fp][k] = sub[ci].approx
				}
				for s := 0; s < 256; s += 32 {
					subLUT := nibbleLUT[s : s+32]
					for k, ci := range idxs {
						at := (sub[ci].ordinal%filterPageMembers)*filterRowBytes + s
						row := fd[at : at+32]
						acc := blkApprox[fp][k]
						for j := 0; j < 32; j += 4 {
							v0, v1, v2, v3 := row[j], row[j+1], row[j+2], row[j+3]
							acc += (subLUT[j][0][v0&15] + subLUT[j][1][v0>>4]) +
								(subLUT[j+1][0][v1&15] + subLUT[j+1][1][v1>>4]) +
								(subLUT[j+2][0][v2&15] + subLUT[j+2][1][v2>>4]) +
								(subLUT[j+3][0][v3&15] + subLUT[j+3][1][v3>>4])
						}
						blkApprox[fp][k] = acc
					}
				}
			}
			collectFinePageSurvivors := func(fp int, fd []byte) {
				idxs := byPage[fp]
				for k, ci := range idxs {
					c := sub[ci]
					at := (c.ordinal % filterPageMembers) * filterRowBytes
					radius := float64(math.Float32frombits(binary.LittleEndian.Uint32(fd[at+256 : at+260])))
					stats.Fine++
					fUpper := math.Min(c.upper, blkApprox[fp][k]+qn*radius+epsilon)
					if fUpper < curT {
						continue
					}
					if c.ordinal >= 0 && c.ordinal < vectorBlockMaxMembers {
						survivors = append(survivors, fineSurvivor{ordinal: c.ordinal, fineUpper: fUpper})
						needMask[c.ordinal] = true
					}
				}
			}
			if loadedFine != nil {
				for fp := 0; fp < 16; fp++ {
					if len(byPage[fp]) > 0 && !needFetch[fp] {
						scoreFinePageBuf(fp, loadedFine[fp])
						collectFinePageSurvivors(fp, loadedFine[fp])
					}
				}
			}
			if fetchCount > 0 {
				var queryBuf strings.Builder
				queryBuf.Grow(64 + fetchCount*2)
				queryBuf.WriteString("SELECT key,data,digest FROM vector_filter_pages WHERE key IN (")
				fArgs := make([]any, 0, fetchCount)
				for fp := 0; fp < 16; fp++ {
					blkPresent[fp] = false
					blkValid[fp] = false
					if needFetch[fp] {
						if len(fArgs) > 0 {
							queryBuf.WriteByte(',')
						}
						queryBuf.WriteByte('?')
						fArgs = append(fArgs, filterPageKey(id, 1, fp))
					}
				}
				queryBuf.WriteByte(')')
				fRows, fErr := q.QueryContext(ctx, queryBuf.String(), fArgs...)
				if fErr != nil {
					return false, fErr
				}
				seenPages := 0
				corruptFine := false
				var fetchedFPs [16]int
				for fRows.Next() {
					var fk int64
					var fd, fg sql.RawBytes
					if sErr := fRows.Scan(&fk, &fd, &fg); sErr != nil {
						fRows.Close()
						return false, sErr
					}
					fp := int(fk & 0x7fff)
					stats.PayloadBytes += int64(len(fd))
					expectBytes := min(filterPageMembers, count-fp*filterPageMembers) * filterRowBytes
					if fp < 0 || fp >= 16 || !needFetch[fp] || blkPresent[fp] || expectBytes <= 0 || len(fd) != expectBytes || len(fg) != 32 {
						corruptFine = true
						break
					}
					copy(blkPages[fp][:expectBytes], fd)
					copy(blkDigests[fp][:], fg)
					blkLens[fp] = expectBytes
					blkPresent[fp] = true
					fetchedFPs[seenPages] = fp
					seenPages++
				}
				if rErr := fRows.Err(); rErr != nil {
					fRows.Close()
					return false, rErr
				}
				fRows.Close()
				if !corruptFine && seenPages == fetchCount {
					wCount := min(parWorkers, seenPages)
					if wCount <= 1 {
						for idx := 0; idx < seenPages; idx++ {
							fp := fetchedFPs[idx]
							pSlice := blkPages[fp][:blkLens[fp]]
							if checkedBlob(pSlice, blkDigests[fp][:]) {
								blkValid[fp] = true
								scoreFinePageBuf(fp, pSlice)
							}
						}
					} else {
						var nextIdx atomic.Int32
						var pwg sync.WaitGroup
						pwg.Add(wCount)
						for w := 0; w < wCount; w++ {
							go func() {
								defer pwg.Done()
								for {
									idx := int(nextIdx.Add(1) - 1)
									if idx >= seenPages {
										return
									}
									fp := fetchedFPs[idx]
									pSlice := blkPages[fp][:blkLens[fp]]
									if checkedBlob(pSlice, blkDigests[fp][:]) {
										blkValid[fp] = true
										scoreFinePageBuf(fp, pSlice)
									}
								}
							}()
						}
						pwg.Wait()
					}
					for idx := 0; idx < seenPages; idx++ {
						fp := fetchedFPs[idx]
						if !blkValid[fp] {
							corruptFine = true
							break
						}
						pSlice := blkPages[fp][:blkLens[fp]]
						if loadedFine != nil && cacheBudget != nil && *cacheBudget > 0 {
							loadedFine[fp] = append([]byte(nil), pSlice...)
							*cacheBudget--
						}
						collectFinePageSurvivors(fp, pSlice)
					}
				}
				if corruptFine || seenPages != fetchCount {
					stats.CorruptFilters++
					if e := exactBlockByID(id); e != nil {
						return true, e
					}
					return true, nil
				}
			}
			if len(survivors) == 0 {
				return false, nil
			}
			if genSeq <= 0 || genSpace != space {
				for _, sv := range survivors {
					if sv.fineUpper < threshold() {
						continue
					}
					var org int64
					if e := q.QueryRowContext(ctx, "SELECT organization FROM vector_members WHERE block=? AND ordinal=?", id, sv.ordinal).Scan(&org); e != nil {
						return false, e
					}
					if e := eval(org); e != nil {
						return false, e
					}
				}
				return false, nil
			}
			type scoredOrg struct {
				org   int64
				score float64
			}
			var hitsInBlock []scoredOrg
			var seenMask [vectorBlockMaxMembers]bool
			seenCount := 0
			curThresh := threshold()
			corruptOrd := -1
			scanExactRows := func(mRows *sql.Rows) error {
				for mRows.Next() {
					var ord int
					var org int64
					var vData, vDigest sql.RawBytes
					if e := mRows.Scan(&ord, &org, &vData, &vDigest); e != nil {
						mRows.Close()
						return e
					}
					stats.PayloadBytes += int64(len(vData))
					if ord < 0 || ord >= vectorBlockMaxMembers || !needMask[ord] {
						continue
					}
					v, dErr := decodeVectorInto(vecDecodeBuf, vData, vDigest)
					if dErr != nil {
						corruptOrd = ord
						break
					}
					seenMask[ord] = true
					seenCount++
					stats.Exact++
					sc := float64(vek32.Dot(qv, v))
					if sc > 0 && sc >= curThresh {
						hitsInBlock = append(hitsInBlock, scoredOrg{org: org, score: sc})
					}
				}
				rErr := mRows.Err()
				mRows.Close()
				return rErr
			}
			if len(survivors) <= count/2 {
				args := make([]any, 0, 1+exactOrdBatch)
				for start := 0; start < len(survivors) && corruptOrd < 0; start += exactOrdBatch {
					chunk := survivors[start:min(len(survivors), start+exactOrdBatch)]
					var qb strings.Builder
					qb.Grow(136 + len(chunk)*2)
					qb.WriteString("SELECT m.ordinal,m.organization,v.data,v.digest FROM vector_members m CROSS JOIN vectors v ON v.organization=m.organization WHERE m.block=? AND m.ordinal IN (")
					args = args[:0]
					args = append(args, id)
					for i, sv := range chunk {
						if i > 0 {
							qb.WriteByte(',')
						}
						qb.WriteByte('?')
						args = append(args, sv.ordinal)
					}
					qb.WriteByte(')')
					mRows, mErr := q.QueryContext(ctx, qb.String(), args...)
					if mErr != nil {
						return false, mErr
					}
					if err := scanExactRows(mRows); err != nil {
						return false, err
					}
				}
			} else {
				mRows, mErr := q.QueryContext(ctx, "SELECT m.ordinal,m.organization,v.data,v.digest FROM vector_members m CROSS JOIN vectors v ON v.organization=m.organization WHERE m.block=?", id)
				if mErr != nil {
					return false, mErr
				}
				if err := scanExactRows(mRows); err != nil {
					return false, err
				}
			}
			if corruptOrd >= 0 {
				for _, sv := range survivors {
					if seenMask[sv.ordinal] || sv.fineUpper < threshold() {
						continue
					}
					var org int64
					if e := q.QueryRowContext(ctx, "SELECT organization FROM vector_members WHERE block=? AND ordinal=?", id, sv.ordinal).Scan(&org); e != nil {
						return false, e
					}
					if e := eval(org); e != nil {
						return false, e
					}
				}
			} else if seenCount < len(survivors) {
				for _, sv := range survivors {
					if seenMask[sv.ordinal] {
						continue
					}
					var org int64
					if e := q.QueryRowContext(ctx, "SELECT organization FROM vector_members WHERE block=? AND ordinal=?", id, sv.ordinal).Scan(&org); e != nil {
						return false, e
					}
					if e := eval(org); e != nil {
						return false, e
					}
				}
			}
			sort.Slice(hitsInBlock, func(a, b int) bool { return hitsInBlock[a].score > hitsInBlock[b].score })
			for _, hc := range hitsInBlock {
				if hc.score < threshold() {
					break
				}
				assetID, ok, vErr := valid(hc.org)
				if vErr != nil {
					return false, vErr
				}
				if ok {
					add(assetID, hc.score)
				}
			}
			return false, nil
		}

		var batchIDsBuf [maxBatchBlocks]int64
		hasOrderCursor := false
		var lastPriority float64
		var lastBlockID int64
		for {
			var bRows *sql.Rows
			if !hasOrderCursor {
				bRows, e = q.QueryContext(ctx, "SELECT id, priority FROM vector_order_v7 ORDER BY priority DESC, id ASC LIMIT ?", maxBatchBlocks)
			} else {
				bRows, e = q.QueryContext(ctx, "SELECT id, priority FROM vector_order_v7 WHERE priority < ? OR (priority = ? AND id > ?) ORDER BY priority DESC, id ASC LIMIT ?", lastPriority, lastPriority, lastBlockID, maxBatchBlocks)
			}
			if e != nil {
				return e
			}
			batchCount := 0
			for bRows.Next() {
				var bid int64
				var prio float64
				if e = bRows.Scan(&bid, &prio); e != nil {
					bRows.Close()
					return e
				}
				batchIDsBuf[batchCount] = bid
				batchCount++
				lastPriority = prio
				lastBlockID = bid
				hasOrderCursor = true
			}
			e = bRows.Err()
			bRows.Close()
			if e != nil {
				return e
			}
			if batchCount == 0 {
				break
			}
			batchIDs := batchIDsBuf[:batchCount]
			bStates = bStates[:len(batchIDs)]
			globalCands = globalCands[:0]
			for bi, bid := range batchIDs {
				bStates[bi] = compactBlock{id: bid}
				var hdrData, hdrDigest []byte
				var count int
				hErr := q.QueryRowContext(ctx, "SELECT header,digest,members FROM vector_blocks WHERE id=?", bid).Scan(&hdrData, &hdrDigest, &count)
				if errors.Is(hErr, sql.ErrNoRows) {
					bStates[bi].corrupted = true
					continue
				}
				if hErr != nil {
					return hErr
				}
				stats.Blocks++
				stats.PayloadBytes += int64(len(hdrData))
				h, hdrOK := decodeVectorHeader(hdrData, hdrDigest)
				good := hdrOK && count > 0 && count <= vectorBlockMaxMembers
				if !good {
					stats.CorruptFilters++
					if e = exactBlockByID(bid); e != nil {
						return e
					}
					bStates[bi].corrupted = true
					continue
				}
				epsilon := (1024*math.Pow(2, -24))/(1-1024*math.Pow(2, -24))*qn*h.MaxNorm + 1e-10
				center := 0.0
				for d, x := range qv {
					center += float64(x) * h.Center[d]
				}
				if center+qn*h.Radius+epsilon < threshold() {
					stats.PrunedBlocks++
					bStates[bi].corrupted = true
					continue
				}
				baseApprox := 0.0
				for d, x := range qv {
					baseApprox += float64(x) * (h.Lo[d] + 8*h.Width[d])
				}
				bStates[bi] = compactBlock{id: bid, count: count, epsilon: epsilon, width: h.Width}
				buildCoarseLUT(&bStates[bi].width)

				loKey := filterPageKey(bid, 0, 0)
				hiKey := filterPageKey(bid, 1, 0)
				pages, pErr := q.QueryContext(ctx, "SELECT key,data,digest FROM vector_filter_pages WHERE key>=? AND key<? ORDER BY key", loKey, hiKey)
				if pErr != nil {
					return pErr
				}
				candStart := len(globalCands)
				coarseT := threshold()
				expectedPage := 0
				scoredInBlock := 0
				for fp := 0; fp < 16; fp++ {
					blkPresent[fp] = false
					blkValid[fp] = false
				}
				for pages.Next() {
					var pKey int64
					var pData, pDigest sql.RawBytes
					if pErr = pages.Scan(&pKey, &pData, &pDigest); pErr != nil {
						pages.Close()
						return pErr
					}
					stats.PayloadBytes += int64(len(pData))
					fp := int(pKey & 0x7fff)
					expectMembers := min(filterPageMembers, count-expectedPage*filterPageMembers)
					expectBytes := expectMembers * filterRowBytes
					if fp != expectedPage || fp < 0 || fp >= 16 || expectMembers <= 0 || len(pData) != expectBytes || len(pDigest) != 32 {
						good = false
						expectedPage++
						continue
					}
					copy(blkPages[fp][:expectBytes], pData)
					copy(blkDigests[fp][:], pDigest)
					blkLens[fp] = expectMembers
					blkPresent[fp] = true
					expectedPage++
				}
				pErr = pages.Err()
				pages.Close()
				if pErr != nil {
					return pErr
				}
				if good && expectedPage > 0 && expectedPage <= 16 {
					scoreCoarsePage := func(fp int) {
						expectMembers := blkLens[fp]
						pSlice := blkPages[fp][:expectMembers*filterRowBytes]
						if !checkedBlob(pSlice, blkDigests[fp][:]) {
							return
						}
						for r := 0; r < expectMembers; r++ {
							blkApprox[fp][r] = baseApprox
						}
						for s := 0; s < 256; s += 32 {
							subLUT := nibbleLUT[s : s+32]
							for r := 0; r < expectMembers; r++ {
								at := r*filterRowBytes + s
								row := pSlice[at : at+32]
								acc := blkApprox[fp][r]
								for j := 0; j < 32; j += 4 {
									v0, v1, v2, v3 := row[j], row[j+1], row[j+2], row[j+3]
									acc += (subLUT[j][0][v0&15] + subLUT[j][1][v0>>4]) +
										(subLUT[j+1][0][v1&15] + subLUT[j+1][1][v1>>4]) +
										(subLUT[j+2][0][v2&15] + subLUT[j+2][1][v2>>4]) +
										(subLUT[j+3][0][v3&15] + subLUT[j+3][1][v3>>4])
								}
								blkApprox[fp][r] = acc
							}
						}
						blkValid[fp] = true
					}
					wCount := min(parWorkers, expectedPage)
					if wCount <= 1 {
						for fp := 0; fp < expectedPage; fp++ {
							scoreCoarsePage(fp)
						}
					} else {
						var nextFP atomic.Int32
						var pwg sync.WaitGroup
						pwg.Add(wCount)
						for w := 0; w < wCount; w++ {
							go func() {
								defer pwg.Done()
								for {
									fp := int(nextFP.Add(1) - 1)
									if fp >= expectedPage {
										return
									}
									scoreCoarsePage(fp)
								}
							}()
						}
						pwg.Wait()
					}
					for fp := 0; fp < expectedPage; fp++ {
						if !blkValid[fp] {
							good = false
							break
						}
						expectMembers := blkLens[fp]
						pSlice := blkPages[fp][:expectMembers*filterRowBytes]
						baseOrd := fp * filterPageMembers
						for r := 0; r < expectMembers; r++ {
							approx := blkApprox[fp][r]
							at := r * filterRowBytes
							radius := float64(math.Float32frombits(binary.LittleEndian.Uint32(pSlice[at+256 : at+260])))
							upper := approx + qn*radius + epsilon
							scoredInBlock++
							if upper < coarseT {
								continue
							}
							globalCands = append(globalCands, compactCand{
								bIdx:    uint16(bi),
								ordinal: uint16(baseOrd + r),
								approx:  float32(approx),
								upper:   roundUpFloat32(upper),
							})
						}
					}
				} else if expectedPage != 0 || count != 0 {
					good = false
				}
				if !good || scoredInBlock != count {
					globalCands = globalCands[:candStart]
					stats.CorruptFilters++
					if e = exactBlockByID(bid); e != nil {
						return e
					}
					bStates[bi].corrupted = true
					continue
				}
				stats.Coarse += scoredInBlock
			}
			if len(globalCands) == 0 {
				continue
			}
			headCap := min(64, max(limit+16, 48))
			if len(best) < limit && len(globalCands) > headCap {
				// Partition top-headCap candidates by approx into globalCands[:headCap] in O(N)
				// without sorting the remaining ~20,000 tail candidates!
				minPos := 0
				for k := 1; k < headCap; k++ {
					if globalCands[k].approx < globalCands[minPos].approx {
						minPos = k
					}
				}
				minApprox := globalCands[minPos].approx
				for i := headCap; i < len(globalCands); i++ {
					if globalCands[i].approx > minApprox {
						globalCands[minPos], globalCands[i] = globalCands[i], globalCands[minPos]
						minPos = 0
						for k := 1; k < headCap; k++ {
							if globalCands[k].approx < globalCands[minPos].approx {
								minPos = k
							}
						}
						minApprox = globalCands[minPos].approx
					}
				}
				// Bootstrap true global threshold on top-headCap first while capping total
				// retained fine pages across the batch to <= 24 pages (<= 378 KiB).
				headSlice := globalCands[:headCap]
				tailSlice := globalCands[headCap:]
				var headFineCache [maxBatchBlocks][16][]byte
				cacheBudget := 24
				curT := threshold()
				for bi := range bStates {
					if bStates[bi].corrupted {
						continue
					}
					sub := subBuf[:0]
					for _, gc := range headSlice {
						if int(gc.bIdx) == bi && float64(gc.upper) >= curT {
							sub = append(sub, candidate{ordinal: int(gc.ordinal), approx: float64(gc.approx), upper: float64(gc.upper)})
						}
					}
					if len(sub) == 0 {
						continue
					}
					buildFineLUT(&bStates[bi].width)
					corrupted, cErr := evalBlockSlice(bStates[bi].id, bStates[bi].count, bStates[bi].epsilon, sub, &headFineCache[bi], &cacheBudget)
					subBuf = sub[:0]
					if cErr != nil {
						return cErr
					}
					if corrupted {
						bStates[bi].corrupted = true
						headFineCache[bi] = [16][]byte{}
					}
				}
				for bi := range bStates {
					if bStates[bi].corrupted {
						headFineCache[bi] = [16][]byte{}
						continue
					}
					curT = threshold()
					sub := subBuf[:0]
					for _, gc := range tailSlice {
						if int(gc.bIdx) == bi && float64(gc.upper) >= curT {
							sub = append(sub, candidate{ordinal: int(gc.ordinal), approx: float64(gc.approx), upper: float64(gc.upper)})
						}
					}
					if len(sub) > 0 {
						buildFineLUT(&bStates[bi].width)
						corrupted, cErr := evalBlockSlice(bStates[bi].id, bStates[bi].count, bStates[bi].epsilon, sub, &headFineCache[bi], nil)
						subBuf = sub[:0]
						if cErr != nil {
							return cErr
						}
						if corrupted {
							bStates[bi].corrupted = true
						}
					}
					headFineCache[bi] = [16][]byte{}
				}
			} else {
				for bi := range bStates {
					if bStates[bi].corrupted {
						continue
					}
					curT := threshold()
					sub := subBuf[:0]
					for _, gc := range globalCands {
						if int(gc.bIdx) == bi && float64(gc.upper) >= curT {
							sub = append(sub, candidate{ordinal: int(gc.ordinal), approx: float64(gc.approx), upper: float64(gc.upper)})
						}
					}
					if len(sub) == 0 {
						continue
					}
					buildFineLUT(&bStates[bi].width)
					corrupted, cErr := evalBlockSlice(bStates[bi].id, bStates[bi].count, bStates[bi].epsilon, sub, nil, nil)
					subBuf = sub[:0]
					if cErr != nil {
						return cErr
					}
					if corrupted {
						bStates[bi].corrupted = true
					}
				}
			}
		}
		return nil
	})
	return best, stats, err
}

func checkedBlob(data, digest []byte) bool {
	if len(digest) != 32 {
		return false
	}
	sum := sha256.Sum256(data)
	return sum == *(*[32]byte)(digest)
}

// AttachBaseVector fills the missing local index of an existing organization.
// Its work reference, accepted semantic result and graph remain owned by that
// same row; technical indexing never replaces a concurrent semantic publication.
func (s *Store) AttachBaseVector(ctx context.Context, v OrganizationVersion, c ShortVectorCandidate, vector []float32) (bool, error) {
	if len(vector) != vectorDimensions {
		return false, errors.New("向量维度不符")
	}
	oid, err := parseIntID(v.ID)
	if err != nil {
		return false, err
	}
	raw := make([]byte, 4*vectorDimensions)
	for i, x := range vector {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false, errors.New("向量包含非有限值")
		}
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(x))
	}
	digest := sha256.Sum256(raw)
	data := encodeVectorBytes(raw)
	if err = s.boundDelta(ctx); err != nil {
		return false, err
	}
	published := false
	err = s.write(ctx, func(tx *sql.Tx) error {
		if err := checkAccess(ctx, tx); err != nil {
			return err
		}
		valid, err := organizationInputsCurrentScope(ctx, tx, oid, true)
		if err != nil || !valid {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO vectors(organization,data,digest)
 SELECT o.id,?,? FROM organizations o JOIN generations g ON g.seq=o.gen_id JOIN derived_state d ON d.generation=g.id
 JOIN searchable_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE o.id=? AND o.state='active' AND o.asset=? AND o.revision=? AND o.source_epoch=? AND g.id=? AND g.space=?
 AND NOT EXISTS(SELECT 1 FROM organization_execution x JOIN access_header h ON h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0
 WHERE x.asset=o.asset AND x.token<>'' AND x.expires>? AND x.revision=o.revision AND x.generation=g.id)`, data, digest[:], oid, c.Meta.ID, c.Meta.Revision, c.SourceEpoch, c.Generation, c.Space, s.now().UnixMilli())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		header, _, err := readOrganizationHeader(ctx, tx, oid, v.Snapshot)
		if err != nil {
			return err
		}
		var blob []byte
		if err = tx.QueryRowContext(ctx, "SELECT data FROM organization_headers WHERE organization=?", oid).Scan(&blob); err != nil {
			return err
		}
		ch, err := decodeCompactHeaderBlob(blob)
		if err != nil {
			return err
		}
		ch.BodyVector = true
		if !header.HasSemanticResult() || header.SemanticReceipt.Status != "uncertain" {
			ch.Error = ""
		}
		blob, err = encodeHeaderBlob(ch)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE organization_headers SET data=? WHERE organization=?", blob, oid); err != nil {
			return err
		}
		status := "local_vector_ready"
		if header.HasSemanticResult() && header.SemanticReceipt.Status == "complete" {
			status = "organized"
		}
		if _, err = tx.ExecContext(ctx, "UPDATE organizations SET status=? WHERE id=?", status, oid); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO vector_delta(organization,space) VALUES(?,?)", oid, c.Space); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT 'vector_pack',?,'published' WHERE (SELECT count(*) FROM vector_delta WHERE space=?)>=256", c.Space, c.Space); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1")
		published = err == nil
		return err
	})
	return published && err == nil, err
}

// carryBodyVectorTx publishes a fresh base-only row. Deep judgments and their
// inputs stay on the old revision; the reused vector is proved by its body
// provenance, the matching content digest and the unchanged generation space.
func (s *Store) carryBodyVectorTx(ctx context.Context, tx *sql.Tx, asset string, revision, epoch uint64, oldPayload, newPayload string) error {
	var old, gen int64
	var space string
	var blob []byte
	err := tx.QueryRowContext(ctx, `SELECT o.id,g.seq,g.space,h.data FROM payloads prev JOIN payloads next ON next.id=? AND next.digest=prev.digest
 JOIN derived_state d JOIN generations g ON g.id=d.generation JOIN organizations o ON o.gen_id=g.seq AND o.asset=? AND o.revision=? AND o.state='active'
 JOIN vectors v ON v.organization=o.id JOIN organization_headers h ON h.organization=o.id WHERE prev.id=?`, newPayload, asset, revision-1, oldPayload).Scan(&old, &gen, &space, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ch, err := decodeCompactHeaderBlob(blob)
	if err != nil {
		return err
	}
	if !ch.BodyVector {
		return nil
	}
	if err = s.retireOrganization(ctx, tx, old); err != nil {
		return err
	}
	var pubSeq int64
	if err = tx.QueryRowContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='pub_seq' RETURNING value").Scan(&pubSeq); err != nil {
		return err
	}
	var id int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO organizations(gen_id,asset,revision,source_epoch,snapshot,state,status,work_id,expected,pub_seq) VALUES(?,?,?,?,'','active','local_vector_ready','',0,?) RETURNING id`, gen, asset, revision, epoch, pubSeq).Scan(&id); err != nil {
		return err
	}
	base, err := encodeHeaderBlob(compactOrgHeader{BodyVector: true, GeneratedAt: s.now().UTC(), InputsKnown: true, UseGenSpace: true})
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO organization_headers VALUES(?,?)", id, base); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO vectors SELECT ?,data,digest FROM vectors WHERE organization=?", id, old); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO vector_delta VALUES(?,?)", id, space); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM organization_heads WHERE gen_id=? AND asset=?", gen, asset); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1")
	return err
}

// A retirement can create a vector gap after the triggering asset operation
// has already woken the indexer. Signal at commit so a later scan can see it.
func (s *Store) BaseVectorWake() <-chan struct{} { return s.baseVectorWake }
func (s *Store) NotifyBaseVectorWork() {
	select {
	case s.baseVectorWake <- struct{}{}:
	default:
	}
}
