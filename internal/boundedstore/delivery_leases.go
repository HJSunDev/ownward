package boundedstore

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

const deliveryLeaseSchema = `
CREATE TABLE IF NOT EXISTS delivery_leases(
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, phase TEXT NOT NULL CHECK(phase IN ('building','active','retired')),
 grant_epoch INTEGER NOT NULL DEFAULT 0, run_epoch INTEGER NOT NULL, expires_ms INTEGER NOT NULL DEFAULT 0,
 generation TEXT NOT NULL, has_stamp INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS delivery_lease_members(
 lease_seq INTEGER NOT NULL REFERENCES delivery_leases(seq), kind INTEGER NOT NULL,id TEXT NOT NULL, observed INTEGER NOT NULL,
 PRIMARY KEY(lease_seq,kind,id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS delivery_lease_asset ON delivery_lease_members(kind,id,lease_seq);
CREATE INDEX IF NOT EXISTS delivery_lease_expiry ON delivery_leases(phase,run_epoch,expires_ms);`

// A private sequence is a compact foreign key and can be recycled after GC.
const renewDeliverySQL = `UPDATE delivery_leases SET run_epoch=?,expires_ms=?
 WHERE seq=? AND id=? AND phase='active'
 AND ((run_epoch=? AND expires_ms>?) OR (run_epoch<>? AND ?))`

const memberAsset = 0
const memberPurgeInput = 3

// Asset members identify a source and its epoch. Organization members identify
// an immutable (asset, snapshot) pair and its row in the observed generation.
type leaseMember struct {
	Kind     int
	ID       string
	Observed uint64
}
type deliverySnapshot struct {
	asset, derived, deletion uint64
	generation               string
}

func readDeliverySnapshot(ctx context.Context, q querier) (v deliverySnapshot, err error) {
	err = q.QueryRowContext(ctx, `SELECT (SELECT value FROM store_meta WHERE key='asset_epoch'),coalesce((SELECT epoch FROM derived_state WHERE singleton=1),0),`+currentDeletionEpochSQL+`,coalesce((SELECT generation FROM derived_state WHERE singleton=1),'')`).Scan(&v.asset, &v.derived, &v.deletion, &v.generation)
	return
}

// DeliveryEndpointReady starts the recovery window when the daemon can receive heartbeats.
func (s *Store) DeliveryEndpointReady() {
	now := s.now()
	s.clockMu.Lock()
	if !s.deliveryServiceReady && s.reopened {
		s.leaseObservationReadyAt = now.Add(DefaultDeliveryLeaseTTL)
	}
	s.deliveryServiceReady = true
	s.clockMu.Unlock()
	s.wakeMaintenance()
}
func (s *Store) deliveryRecovery(now time.Time) (observing, retainOld bool) {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	observing = now.Before(s.leaseObservationReadyAt)
	return observing, !s.deliveryServiceReady || observing
}

func checkDeliveryJobs(ctx context.Context, q queryer, jobs *contract.DeliveryJobs) error {
	if jobs == nil {
		return nil
	}
	if len(jobs.Assets) == 0 || len(jobs.Assets) > 20 || len(jobs.Lease) > 256 || jobs.Lease != "" && len(jobs.Assets) != 1 {
		return ErrOrganizationLease
	}
	for _, id := range jobs.Assets {
		if id == "" || len(id) > 256 {
			return ErrOrganizationLease
		}
		if e := checkOrganizationExecution(WithOrganizationExecution(ctx, id, jobs.Lease), q, id); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) CheckDeliveryJobs(ctx context.Context, ids []string, lease string) error {
	return s.view(ctx, func(q queryer) error {
		return checkDeliveryJobs(ctx, q, &contract.DeliveryJobs{Assets: ids, Lease: lease})
	})
}

func (s *Store) HandleDeliveryLease(ctx context.Context, req contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error) {
	var zero contract.DeliveryLeaseResponse
	action := strings.TrimSpace(req.Action)
	if req.AccessStamp != "" {
		if action != contract.DeliveryLeaseReverify || req.PurgeInputTargets != nil || req.LeaseID != "" {
			return zero, ErrAccess
		}
		got, e := s.AccessStamp(ctx)
		if e != nil {
			return zero, e
		}
		if got != req.AccessStamp {
			return zero, ErrAccess
		}
		if req.Jobs == nil {
			return contract.DeliveryLeaseResponse{OK: true}, nil
		}
	}
	if jobs := req.Jobs; jobs != nil {
		if action != contract.DeliveryLeaseReverify || req.PurgeInputTargets != nil {
			return zero, ErrOrganizationLease
		}
		if req.LeaseID == "" {
			err := s.CheckDeliveryJobs(ctx, jobs.Assets, jobs.Lease)
			return contract.DeliveryLeaseResponse{OK: err == nil}, err
		}
	}
	if req.PurgeInputTargets != nil {
		if action != contract.DeliveryLeaseAcquire || req.LeaseID != "" {
			return zero, errors.New("擦除输入登记参数冲突")
		}
		return s.acquirePurgeInput(ctx, req.PurgeInputTargets)
	}
	if req.LeaseID == "" {
		return zero, errors.New("交付租约动作仅接受租约 ID")
	}
	ctx = withBookkeepingSeq(workContext(context.WithValue(ctx, skipDeliveryCollectorKey{}, true), controlWork))
	switch action {
	case contract.DeliveryLeaseRelease:
		err := s.write(ctx, func(tx *sql.Tx) error {
			if err := checkAccess(ctx, tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "UPDATE delivery_leases SET phase='retired' WHERE id=? AND phase='active'", req.LeaseID)
			return err
		})
		return contract.DeliveryLeaseResponse{OK: err == nil}, err
	case contract.DeliveryLeaseRenew, contract.DeliveryLeaseReverify:
		return s.confirmDelivery(ctx, req.LeaseID, action == contract.DeliveryLeaseReverify, false, deliverySnapshot{}, req.Jobs)
	default:
		return zero, errors.New("未知交付租约动作")
	}
}

// Input members protect the lifetime of the caller-supplied selector. They
// never authorize a response, and a queued replay can postdate its barrier.
func (s *Store) acquirePurgeInput(ctx context.Context, targets []string) (contract.DeliveryLeaseResponse, error) {
	var out contract.DeliveryLeaseResponse
	if len(targets) == 0 || len(targets) > contract.MaxLifecycleTargets {
		return out, errors.New("擦除输入目标数量无效")
	}
	for _, target := range targets {
		if strings.TrimSpace(target) == "" {
			return out, errors.New("缺少擦除输入目标")
		}
	}
	id, err := newID()
	if err != nil {
		return out, err
	}
	ctx = withBookkeepingSeq(workContext(ctx, controlWork))
	err = s.write(ctx, func(tx *sql.Tx) error {
		access, ok := ctx.Value(accessKey{}).(accessLease)
		if !ok || access.permission&2 == 0 {
			return ErrAccess
		}
		if err := checkAccess(ctx, tx); err != nil {
			return err
		}
		expires := s.now().Add(DefaultDeliveryLeaseTTL).UnixMilli()
		var seq int64
		var epoch uint64
		err := tx.QueryRowContext(ctx, "INSERT INTO delivery_leases(id,phase,grant_epoch,run_epoch,expires_ms,generation,has_stamp) VALUES(?,'active',"+currentDeletionEpochSQL+",?,?,'',0) RETURNING seq,grant_epoch", id, s.runEpoch, expires).Scan(&seq, &epoch)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, "INSERT INTO delivery_lease_members VALUES(?,?,?,0)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, target := range targets {
			if _, err := stmt.ExecContext(ctx, seq, memberPurgeInput, target); err != nil {
				return err
			}
		}
		out = contract.DeliveryLeaseResponse{OK: true, LeaseID: id, GrantedDelEpoch: epoch, ExpiresAtUnixMs: expires}
		return nil
	})
	return out, err
}

// DeliveryScope 保存首次核验的完整来源闭包，直到最后一份副本释放。
// 同一份清单用于登记和关闭失败后的逐目标判断。
type DeliveryScope struct {
	basis    DeliveryBasis
	members  *resourcebudget.File
	observed deliverySnapshot
}

func (s *Store) PrepareDelivery(ctx context.Context, basis DeliveryBasis) (*DeliveryScope, error) {
	ctx = context.WithValue(ctx, skipDeliveryCollectorKey{}, true)
	spool, err := resourcebudget.BufferedTempFileSized(ctx, s.directory, "delivery-scope-", 8192, 256*resourcebudget.MiB, resourcebudget.FromContext(ctx, s.budget))
	if err != nil {
		return nil, err
	}
	d := &DeliveryScope{basis: basis, members: spool}
	enc := json.NewEncoder(spool)
	err = s.view(ctx, func(q queryer) error {
		var e error
		d.observed, e = readDeliverySnapshot(ctx, q)
		if e != nil {
			return e
		}
		_, e = s.verifyDeliveryBasis(ctx, q, basis, func(m leaseMember) error { return enc.Encode(m) })
		return e
	})
	if err != nil {
		return nil, errors.Join(err, resourcebudget.CloseOwned(spool.Close))
	}
	return d, nil
}

func (d *DeliveryScope) Close() error {
	if err := d.basis.Close(); err != nil {
		return err
	}
	return d.members.Close()
}

func (d *DeliveryScope) decoder() *json.Decoder {
	return json.NewDecoder(bufio.NewReaderSize(io.NewSectionReader(d.members, 0, 1<<62), 8192))
}

// DeliveryBlock 只在擦除收尾时判断仍有持有者的目标。
type DeliveryBlock func(map[string]bool) bool

func (d *DeliveryScope) Touches(targets map[string]bool) bool {
	dec := d.decoder()
	for {
		var m leaseMember
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil || m.Kind == memberAsset && targets[m.ID] {
			return true
		}
	}
}

func (s *Store) AcquireDelivery(ctx context.Context, basis DeliveryBasis) (contract.DeliveryLeaseResponse, error) {
	d, err := s.PrepareDelivery(ctx, basis)
	if err != nil {
		return contract.DeliveryLeaseResponse{}, err
	}
	grant, err := s.AdmitDelivery(ctx, d)
	resourcebudget.CloseInto(&err, d.Close)
	return grant, err
}

func (s *Store) AdmitDelivery(ctx context.Context, d *DeliveryScope) (out contract.DeliveryLeaseResponse, err error) {
	ctx = withBookkeepingSeq(context.WithValue(ctx, skipDeliveryCollectorKey{}, true))
	basis, observed := d.basis, d.observed
	id, err := newID()
	if err != nil {
		return out, err
	}
	var seq int64
	err = s.write(ctx, func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		return tx.QueryRowContext(ctx, `INSERT INTO delivery_leases(id,phase,run_epoch,expires_ms,generation,has_stamp) VALUES(?,'building',?,?,?,?) RETURNING seq`, id, s.runEpoch, s.now().Add(DefaultDeliveryLeaseTTL).UnixMilli(), observed.generation, basis.HasStamp || len(basis.UsedOrgIDs) > 0).Scan(&seq)
	})
	if err != nil {
		return out, err
	}
	defer func() {
		if err != nil {
			clean := context.WithoutCancel(ctx)
			_ = s.write(clean, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(clean, "UPDATE delivery_leases SET phase='retired' WHERE seq=? AND id=? AND phase='building'", seq, id)
				return e
			})
		}
	}()
	dec := d.decoder()
	batch := make([]leaseMember, 0, 256)
	for {
		batch = batch[:0]
		for len(batch) < cap(batch) {
			var m leaseMember
			e := dec.Decode(&m)
			if errors.Is(e, io.EOF) {
				break
			}
			if e != nil {
				return out, e
			}
			batch = append(batch, m)
		}
		if len(batch) == 0 {
			break
		}
		if err = resourcebudget.CheckFree(s.path, 16*uint64(resourcebudget.MiB)); err != nil {
			return out, err
		}
		err = s.write(ctx, func(tx *sql.Tx) error {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			res, e := tx.ExecContext(ctx, "UPDATE delivery_leases SET expires_ms=? WHERE seq=? AND id=? AND phase='building' AND run_epoch=?", s.now().Add(DefaultDeliveryLeaseTTL).UnixMilli(), seq, id, s.runEpoch)
			if e != nil {
				return e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return e
			}
			if n != 1 {
				return ErrSnapshotInterrupted
			}
			stmt, e := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO delivery_lease_members VALUES(?,?,?,?)")
			if e != nil {
				return e
			}
			defer stmt.Close()
			for _, m := range batch {
				if _, e = stmt.ExecContext(ctx, seq, m.Kind, m.ID, m.Observed); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			return out, err
		}
	}
	return s.confirmDelivery(ctx, id, true, true, observed, basis.jobs)
}

func verifyStoredDelivery(ctx context.Context, q queryer, seq int64, hasStamp bool, generation string, st deliverySnapshot) error {
	if hasStamp && generation != st.generation {
		return ErrNotFound
	}
	var invalid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM delivery_lease_members WHERE lease_seq=? AND kind=3 UNION ALL
 SELECT 1 FROM delivery_lease_members m LEFT JOIN source_epochs e ON e.id=m.id
 WHERE m.lease_seq=? AND m.kind=0 AND m.observed<>coalesce(e.revision,0)
 UNION ALL
 SELECT 1 FROM delivery_lease_members m LEFT JOIN organizations o ON o.id=m.observed
 LEFT JOIN generations g ON g.seq=o.gen_id LEFT JOIN searchable_assets a ON a.id=o.asset
 WHERE m.lease_seq=? AND m.kind IN (1,2) AND (o.id IS NULL OR json_array(o.asset,o.snapshot)<>m.id OR o.state<>'active' OR g.id<>? OR a.id IS NULL OR o.revision<>a.revision OR (m.kind=1 AND a.lifecycle_state<>0))
 )`, seq, seq, seq, st.generation).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return ErrNotFound
	}
	return nil
}

func (s *Store) confirmDelivery(ctx context.Context, id string, verify, acquire bool, observed deliverySnapshot, jobs *contract.DeliveryJobs) (out contract.DeliveryLeaseResponse, err error) {
	var seq int64
	var grant uint64
	var hasStamp bool
	var generation string
	if err = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT seq,grant_epoch,has_stamp,generation FROM delivery_leases WHERE id=?", id).Scan(&seq, &grant, &hasStamp, &generation)
	}); err != nil {
		return out, err
	}
	checked := acquire
	for attempt := 0; attempt < 3; attempt++ {
		if verify && !checked {
			err = s.view(ctx, func(q queryer) error {
				var e error
				observed, e = readDeliverySnapshot(ctx, q)
				if e != nil {
					return e
				}
				return verifyStoredDelivery(ctx, q, seq, hasStamp, generation, observed)
			})
			if err != nil {
				return out, err
			}
		}
		err = s.write(ctx, func(tx *sql.Tx) error {
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			if verify {
				if err := checkDeliveryJobs(ctx, tx, jobs); err != nil {
					return err
				}
				st, e := readDeliverySnapshot(ctx, tx)
				if e != nil {
					return e
				}
				if st != observed {
					return ErrSnapshotInterrupted
				}
				if acquire {
					grant = st.deletion
				}
			}
			now := s.now()
			expires := now.Add(DefaultDeliveryLeaseTTL).UnixMilli()
			_, oldOK := s.deliveryRecovery(now)
			var res sql.Result
			var e error
			if acquire {
				res, e = tx.ExecContext(ctx, "UPDATE delivery_leases SET phase='active',grant_epoch=?,expires_ms=? WHERE seq=? AND id=? AND phase='building' AND run_epoch=?", grant, expires, seq, id, s.runEpoch)
			} else {
				res, e = tx.ExecContext(ctx, renewDeliverySQL, s.runEpoch, expires, seq, id, s.runEpoch, now.UnixMilli(), s.runEpoch, oldOK)
			}
			if e != nil {
				return e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return e
			}
			if n != 1 {
				return errors.New("交付登记已失效")
			}
			out = contract.DeliveryLeaseResponse{OK: true, LeaseID: id, GrantedDelEpoch: grant, ExpiresAtUnixMs: expires}
			return nil
		})
		if !errors.Is(err, ErrSnapshotInterrupted) {
			return out, err
		}
		checked = false
	}
	return out, ErrSnapshotInterrupted
}

func (s *Store) deliveryBlocks(ctx context.Context, q queryer, operation string, barrier uint64, pending []DeliveryBlock) (bool, error) {
	if len(pending) > 0 {
		rows, err := q.QueryContext(ctx, "SELECT asset FROM purge_targets WHERE operation=?", operation)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		targets := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return false, err
			}
			targets[id] = true
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
		for _, d := range pending {
			if d(targets) {
				return true, nil
			}
		}
	}
	if observing, _ := s.deliveryRecovery(s.now()); observing {
		return true, nil
	}
	var blocked bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM purge_targets t CROSS JOIN delivery_lease_members m ON m.kind IN (0,3) AND m.id=t.asset CROSS JOIN delivery_leases l ON l.seq=m.lease_seq WHERE t.operation=? AND l.phase IN ('active','retired') AND (m.kind=3 OR l.grant_epoch<?))`, operation, barrier).Scan(&blocked)
	return blocked, err
}

func (s *Store) reclaimDeliveryLease(ctx context.Context, tx *sql.Tx) (bool, error) {
	now := s.now()
	_, oldOK := s.deliveryRecovery(now)
	var seq int64
	var err error
	for {
		var id string
		err = tx.QueryRowContext(ctx, `SELECT seq,id FROM delivery_leases WHERE seq>? AND (phase='retired' OR (run_epoch<>? AND (phase='building' OR NOT ?)) OR (phase IN ('active','building') AND run_epoch=? AND expires_ms<=?)) ORDER BY seq LIMIT 1`, seq, s.runEpoch, oldOK, s.runEpoch, now.UnixMilli()).Scan(&seq, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if s.materialDrained(id) {
			break
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE delivery_leases SET phase='retired' WHERE seq=?", seq); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM delivery_lease_members WHERE (lease_seq,kind,id) IN (SELECT lease_seq,kind,id FROM delivery_lease_members WHERE lease_seq=? LIMIT 256)`, seq)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		_, err = tx.ExecContext(ctx, "DELETE FROM delivery_leases WHERE seq=?", seq)
	}
	return true, err
}

// 每一跳只持有一个无正文的本机文件锁。超时可以撤销交付资格，不能证明进程已释放副本。
type materialLock struct {
	io.Closer
	path string
}

func (m materialLock) Close() error {
	if err := m.Closer.Close(); err != nil {
		return err
	}
	if err := os.Remove(m.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func lockMaterial(root, id, side string) (io.Closer, error) {
	raw, e := hex.DecodeString(id)
	if e != nil || len(raw) != 24 || hex.EncodeToString(raw) != id {
		return nil, errors.New("无效的交付登记身份")
	}
	dir := filepath.Join(root, "runtime")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, side+id)
	lock, err := LockDirectory(path)
	if err != nil {
		return nil, err
	}
	return materialLock{lock, path}, nil
}

const servicePin = "service-hold-"
const connectorPin = "connector-hold-"

// 连接器在持锁后须经原服务按 ID 确认接管，再接收或排队。
func PinConnectorMaterial(root, id string) (io.Closer, error) {
	return lockMaterial(root, id, connectorPin)
}

func (s *Store) PinDelivery(ctx context.Context, id string) (io.Closer, error) {
	lock, e := lockMaterial(s.deliveryRoot, id, servicePin)
	if e != nil {
		return nil, e
	}
	e = s.view(ctx, func(q queryer) error {
		var found bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM delivery_leases WHERE id=? AND phase='active' AND run_epoch=? AND expires_ms>?)", id, s.runEpoch, s.now().UnixMilli()).Scan(&found); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return nil
	})
	if e != nil {
		return nil, errors.Join(e, lock.Close())
	}
	return lock, nil
}

// 在唯一写事务中逐个确认两端。锁仍占用或系统不能确认时，保留登记并检查其他候选。
func (s *Store) materialDrained(id string) bool {
	for _, side := range []string{servicePin, connectorPin} {
		path := filepath.Join(s.deliveryRoot, "runtime", side+id)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		lock, err := lockMaterial(s.deliveryRoot, id, side)
		if err != nil || lock.Close() != nil {
			return false
		}
	}
	return true
}
