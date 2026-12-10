package boundedstore

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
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

func (s *Store) HandleDeliveryLease(ctx context.Context, req contract.DeliveryLeaseRequest, decode func(string) (DeliveryBasis, error)) (contract.DeliveryLeaseResponse, error) {
	var zero contract.DeliveryLeaseResponse
	action := strings.TrimSpace(req.Action)
	if action == "" || action == contract.DeliveryLeaseAcquire {
		if decode == nil || req.Token == "" || req.LeaseID != "" {
			return zero, errors.New("缺少交付依据或含冲突参数")
		}
		basis, err := decode(req.Token)
		if err != nil {
			return zero, err
		}
		if action == "" {
			err = s.AuthorizeDeliveryBasis(ctx, basis)
			return contract.DeliveryLeaseResponse{OK: err == nil}, err
		}
		return s.AcquireDelivery(ctx, basis)
	}
	if req.LeaseID == "" || req.Token != "" {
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
		return s.confirmDelivery(ctx, req.LeaseID, action == contract.DeliveryLeaseReverify, false, deliverySnapshot{})
	default:
		return zero, errors.New("未知交付租约动作")
	}
}

func (s *Store) AcquireDelivery(ctx context.Context, basis DeliveryBasis) (out contract.DeliveryLeaseResponse, err error) {
	ctx = withBookkeepingSeq(context.WithValue(ctx, skipDeliveryCollectorKey{}, true))
	spool, err := resourcebudget.BufferedTempFile(ctx, s.directory, "delivery-scope-", 256*resourcebudget.MiB, resourcebudget.FromContext(ctx, s.budget))
	if err != nil {
		return out, err
	}
	defer spool.Close()
	var observed deliverySnapshot
	enc := json.NewEncoder(spool)
	err = s.view(ctx, func(q queryer) error {
		var e error
		observed, e = readDeliverySnapshot(ctx, q)
		if e != nil {
			return e
		}
		_, e = s.verifyDeliveryBasis(ctx, q, basis, func(m leaseMember) error { return enc.Encode(m) })
		return e
	})
	if err != nil {
		return out, err
	}
	// The source read transaction has ended before any writes to the same store.
	if _, err = spool.Seek(0, io.SeekStart); err != nil {
		return out, err
	}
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
	dec := json.NewDecoder(bufio.NewReaderSize(spool, 8192))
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
	return s.confirmDelivery(ctx, id, true, true, observed)
}

func verifyStoredDelivery(ctx context.Context, q queryer, seq int64, hasStamp bool, generation string, st deliverySnapshot) error {
	if hasStamp && generation != st.generation {
		return ErrNotFound
	}
	var invalid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM delivery_lease_members m LEFT JOIN source_epochs e ON e.id=m.id
 WHERE m.lease_seq=? AND m.kind=0 AND m.observed<>coalesce(e.revision,0)
 UNION ALL
 SELECT 1 FROM delivery_lease_members m LEFT JOIN organizations o ON o.id=m.observed
 LEFT JOIN generations g ON g.seq=o.gen_id LEFT JOIN searchable_assets a ON a.id=o.asset
 WHERE m.lease_seq=? AND m.kind IN (1,2) AND (o.id IS NULL OR json_array(o.asset,o.snapshot)<>m.id OR o.state<>'active' OR g.id<>? OR a.id IS NULL OR o.revision<>a.revision OR (m.kind=1 AND a.lifecycle_state<>0))
 )`, seq, seq, st.generation).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return ErrNotFound
	}
	return nil
}

func (s *Store) confirmDelivery(ctx context.Context, id string, verify, acquire bool, observed deliverySnapshot) (out contract.DeliveryLeaseResponse, err error) {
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

func (s *Store) deliveryBlocks(ctx context.Context, q queryer, operation string, barrier uint64) (bool, error) {
	if observing, _ := s.deliveryRecovery(s.now()); observing {
		return true, nil
	}
	var blocked bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM purge_targets t CROSS JOIN delivery_lease_members m ON m.kind=0 AND m.id=t.asset CROSS JOIN delivery_leases l ON l.seq=m.lease_seq WHERE t.operation=? AND l.phase IN ('active','retired') AND l.grant_epoch<?)`, operation, barrier).Scan(&blocked)
	return blocked, err
}

func (s *Store) reclaimDeliveryLease(ctx context.Context, tx *sql.Tx) (bool, error) {
	now := s.now()
	_, oldOK := s.deliveryRecovery(now)
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT seq FROM delivery_leases WHERE phase='retired' OR (run_epoch<>? AND (phase='building' OR NOT ?)) OR (phase IN ('active','building') AND run_epoch=? AND expires_ms<=?) LIMIT 1`, s.runEpoch, oldOK, s.runEpoch, now.UnixMilli()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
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
