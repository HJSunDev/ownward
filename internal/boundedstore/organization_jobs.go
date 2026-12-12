package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

// Execution metadata extends semantic_jobs; it is not a second work queue.
const organizationJobsSchema = `
CREATE TABLE IF NOT EXISTS organization_execution(
 asset TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
 request_id TEXT NOT NULL DEFAULT '', token TEXT NOT NULL DEFAULT '', system TEXT NOT NULL DEFAULT '', principal TEXT NOT NULL DEFAULT '',
 principal_revision INTEGER NOT NULL DEFAULT 0, deletion_epoch INTEGER NOT NULL DEFAULT 0,
 revision INTEGER NOT NULL DEFAULT 0, generation TEXT NOT NULL DEFAULT '', expires INTEGER NOT NULL DEFAULT 0,
 background INTEGER NOT NULL DEFAULT 0,
 attempts INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL DEFAULT 0,
 tokens_used INTEGER NOT NULL DEFAULT 0, max_tokens INTEGER NOT NULL DEFAULT 0,
 uncertain_state INTEGER NOT NULL DEFAULT 0, last_block_reason TEXT NOT NULL DEFAULT '',
 covered_end_rune INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS organization_execution_attempt ON organization_execution(system,principal,request_id);
`

var ErrOrganizationLease = errors.New("组织工作需有效执行凭据；请重新领取或接续当前持有者")

type organizationExecution struct{ asset, token string }

type organizationExecutionKey struct{}

func WithOrganizationExecution(ctx context.Context, asset, token string) context.Context {
	return context.WithValue(ctx, organizationExecutionKey{}, organizationExecution{asset, token})
}

func EnsureOrganizationExecution(ctx context.Context, asset string) context.Context {
	if _, ok := ctx.Value(organizationExecutionKey{}).(organizationExecution); ok {
		return ctx
	}
	return WithOrganizationExecution(ctx, asset, "")
}

func checkOrganizationExecution(ctx context.Context, q querier, asset string) error {
	return checkOrganizationCredential(ctx, q, asset, false)
}

func checkOrganizationCredential(ctx context.Context, q querier, asset string, completedReplay bool) error {
	guard, guarded := ctx.Value(organizationExecutionKey{}).(organizationExecution)
	if !guarded {
		return nil
	} // Internal rebuilds and background short-vector fills are not external execution attempts.
	if guard.asset != asset {
		return ErrOrganizationLease
	}
	var currentRev uint64
	var currentGeneration string
	var pending, hasRow, headerValid bool
	var token, system, principal, generation string
	var rev, principalRev, epoch uint64
	var expires int64
	e := q.QueryRowContext(ctx, `SELECT a.revision, coalesce(d.generation,''),
 EXISTS(SELECT 1 FROM semantic_jobs j WHERE j.asset=a.id AND j.revision=a.revision),
 x.asset IS NOT NULL,
 coalesce(x.token,''), coalesce(x.system,''), coalesce(x.principal,''),
 coalesce(x.principal_revision,0), coalesce(x.deletion_epoch,0),
 coalesce(x.revision,0), coalesce(x.generation,''), coalesce(x.expires,0),
 EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0)
 FROM live_assets a
 LEFT JOIN derived_state d ON d.singleton=1
 LEFT JOIN organization_execution x ON x.asset=a.id
 WHERE a.id=?`, asset).Scan(
		&currentRev, &currentGeneration, &pending, &hasRow,
		&token, &system, &principal, &principalRev, &epoch, &rev, &generation, &expires, &headerValid)
	if err := e; err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	now := time.Now().UnixMilli()
	leaseContextCurrent := hasRow && token != "" && rev == currentRev && generation == currentGeneration && headerValid
	activeValidLease := leaseContextCurrent && expires > now
	completedValidLease := leaseContextCurrent && expires == 0 && !pending

	if guard.token == "" {
		// Unleased on-demand work/submit is permitted ONLY when no active valid
		// lease is held and the asset was not already completed under a lease.
		if activeValidLease || completedValidLease {
			return ErrOrganizationLease
		}
		return checkAccess(ctx, q)
	}

	a, ok := ctx.Value(accessKey{}).(accessLease)
	if !ok || !leaseContextCurrent || token != guard.token || system != a.system || principal != a.principal || principalRev != a.revision {
		return ErrOrganizationLease
	}
	if expires <= now {
		if !completedReplay || expires != 0 || pending {
			return ErrOrganizationLease
		}
	}
	return checkAccess(ctx, q)
}

func (s *Store) CheckOrganizationExecution(ctx context.Context, asset string) error {
	return s.view(ctx, func(q queryer) error { return checkOrganizationExecution(ctx, q, asset) })
}

// 完成凭据只允许核对同一已接受结果，不再授予执行、续期或发布资格。
func (s *Store) CheckOrganizationReplay(ctx context.Context, asset string) error {
	return s.view(ctx, func(q queryer) error { return checkOrganizationCredential(ctx, q, asset, true) })
}

// Legacy work cannot consume jobs opted into leased execution, even while unclaimed.
func (s *Store) DeferredOrganization(ctx context.Context, asset string) (bool, error) {
	var n int
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, `SELECT count(*) FROM organization_execution WHERE asset=?`, asset).Scan(&n)
	})
	return n != 0, e
}

// A missing job prepared by rebuild belongs to the candidate. It becomes
// available by the generation switch itself, without a whole-store scan.
const visibleSemanticJob = "(j.reason NOT GLOB 'rebuild:*' OR j.reason='rebuild:'||d.generation)"

const activeOrganizationLeases = ` FROM organization_execution x
 CROSS JOIN semantic_jobs j ON j.asset=x.asset AND j.revision=x.revision
 CROSS JOIN live_assets a ON a.id=x.asset AND a.revision=x.revision
 CROSS JOIN access_header h ON h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0
 CROSS JOIN derived_state d ON d.singleton=1 AND d.generation=x.generation
 WHERE x.token<>'' AND x.expires>? AND ` + visibleSemanticJob

func organizationSlotPredicate(background bool) string {
	if !background {
		return ""
	}
	return " AND NOT EXISTS(SELECT 1" + activeOrganizationLeases + " AND x.background=1)"
}

const availableOrganization = ` FROM semantic_jobs j CROSS JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision
 CROSS JOIN derived_state d LEFT JOIN organization_execution x ON x.asset=j.asset
 WHERE d.singleton=1 AND (?='' OR j.asset=?) AND
 (x.asset IS NULL OR x.token='' OR x.expires<=? OR x.revision<>a.revision OR x.generation<>d.generation
 OR NOT EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0))`

func (s *Store) ClaimOrganization(ctx context.Context, asset, requestID string, seconds int) (*contract.OrganizationLease, error) {
	return s.ClaimOrganizationAfter(ctx, asset, requestID, seconds, "", false)
}

func (s *Store) ClaimOrganizationAfter(ctx context.Context, asset, requestID string, seconds int, after string, background bool) (*contract.OrganizationLease, error) {
	if seconds == 0 {
		seconds = 300
	}
	if seconds < 1 || seconds > 600 || requestID == "" || len(requestID) > 128 {
		return nil, errors.New("执行凭据期限必须介于1和600秒")
	}
	a, ok := ctx.Value(accessKey{}).(accessLease)
	if !ok || a.permission&2 == 0 {
		return nil, ErrAccess
	}
	var out *contract.OrganizationLease
	e := s.write(ctx, func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		v := &contract.OrganizationLease{}
		var expires int64
		e := tx.QueryRowContext(ctx, `SELECT x.asset,x.revision,x.generation,x.token,x.expires FROM organization_execution x CROSS JOIN semantic_jobs j ON j.asset=x.asset CROSS JOIN live_assets a ON a.id=x.asset AND a.revision=x.revision CROSS JOIN derived_state d WHERE x.system=? AND x.principal=? AND x.principal_revision=? AND x.request_id=? AND x.expires>? AND x.token<>'' AND x.generation=d.generation AND (?='' OR x.asset=?) LIMIT 1`, a.system, a.principal, a.revision, requestID, time.Now().UnixMilli(), asset, asset).Scan(&v.AssetID, &v.Revision, &v.Generation, &v.Lease, &expires)
		if e == nil {
			v.ExpiresAt = time.UnixMilli(expires).UTC()
			out = v
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if background {
			var occupied bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_execution x
 CROSS JOIN semantic_jobs j ON j.asset=x.asset CROSS JOIN live_assets a ON a.id=x.asset AND a.revision=x.revision
 CROSS JOIN access_header h ON h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0
 CROSS JOIN derived_state d ON d.singleton=1 AND d.generation=x.generation
 WHERE x.background=1 AND x.token<>'' AND x.expires>?)`, time.Now().UnixMilli()).Scan(&occupied); e != nil {
				return e
			}
			if occupied {
				return nil
			}
		}
		e = tx.QueryRowContext(ctx, `SELECT j.asset,a.revision,d.generation`+availableOrganization+` AND j.asset>? ORDER BY j.asset LIMIT 1`, asset, asset, time.Now().UnixMilli(), after).Scan(&v.AssetID, &v.Revision, &v.Generation)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		v.Lease, e = newID()
		if e != nil {
			return e
		}
		v.ExpiresAt = time.Now().UTC().Add(time.Duration(seconds) * time.Second)
		// When claiming under a new token on the same (revision, generation), reset covered_end_rune=0
		// while preserving accumulated attempts/tokens_used/uncertain_state/last_block_reason;
		// when revision or generation changed, reset all execution counters cleanly.
		_, e = tx.ExecContext(ctx, `INSERT INTO organization_execution(asset,request_id,token,system,principal,principal_revision,deletion_epoch,revision,generation,expires,background,attempts,max_attempts,tokens_used,max_tokens,uncertain_state,last_block_reason,covered_end_rune)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,0,0,0,0,0,'',0)
 ON CONFLICT(asset) DO UPDATE SET
  request_id=excluded.request_id,
  token=excluded.token,
  system=excluded.system,
  principal=excluded.principal,
  principal_revision=excluded.principal_revision,
  deletion_epoch=excluded.deletion_epoch,
  attempts=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.attempts ELSE 0 END,
  max_attempts=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.max_attempts ELSE 0 END,
  tokens_used=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.tokens_used ELSE 0 END,
  max_tokens=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.max_tokens ELSE 0 END,
  uncertain_state=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.uncertain_state ELSE 0 END,
  last_block_reason=CASE WHEN organization_execution.revision=excluded.revision AND organization_execution.generation=excluded.generation THEN organization_execution.last_block_reason ELSE '' END,
  covered_end_rune=0,
  revision=excluded.revision,
  generation=excluded.generation,
  expires=excluded.expires,
  background=excluded.background`,
			v.AssetID, requestID, v.Lease, a.system, a.principal, a.revision, a.epoch, v.Revision, v.Generation, v.ExpiresAt.UnixMilli(), background)
		if e == nil {
			out = v
		}
		return e
	})
	return out, e
}

func (s *Store) ChangeOrganizationLease(ctx context.Context, asset, token string, seconds int, release bool) (*contract.OrganizationLease, error) {
	if seconds == 0 {
		seconds = 300
	}
	if seconds < 1 || seconds > 600 || token == "" || asset == "" {
		return nil, ErrOrganizationLease
	}
	ctx = WithOrganizationExecution(ctx, asset, token)
	var out *contract.OrganizationLease
	e := s.write(ctx, func(tx *sql.Tx) error {
		if e := checkOrganizationExecution(ctx, tx, asset); e != nil {
			return e
		}
		if release {
			_, e := tx.ExecContext(ctx, `UPDATE organization_execution SET token='',expires=0 WHERE asset=?`, asset)
			return e
		}
		v := &contract.OrganizationLease{AssetID: asset, Lease: token, ExpiresAt: time.Now().UTC().Add(time.Duration(seconds) * time.Second)}
		if e := tx.QueryRowContext(ctx, `SELECT revision,generation FROM organization_execution WHERE asset=?`, asset).Scan(&v.Revision, &v.Generation); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `UPDATE organization_execution SET expires=? WHERE asset=?`, v.ExpiresAt.UnixMilli(), asset)
		if e == nil {
			out = v
		}
		return e
	})
	return out, e
}

func (s *Store) signalOrganizationJobs() {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.jobsWaiters == 0 {
		return
	}
	if s.jobsChanged != nil {
		close(s.jobsChanged)
	}
	s.jobsChanged = make(chan struct{})
}

// Register before checking. No database snapshot, work permit or delivery lock
// is held while waiting; expiry is also a wakeup even without another write.
func (s *Store) WaitOrganization(ctx context.Context, asset string, seconds int) (bool, error) {
	if seconds < 0 || seconds > 30 {
		return false, errors.New("等待期限必须介于0和30秒")
	}
	s.jobsMu.Lock()
	s.jobsWaiters++
	s.jobsMu.Unlock()
	defer func() { s.jobsMu.Lock(); s.jobsWaiters--; s.jobsMu.Unlock() }()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	for {
		s.jobsMu.Lock()
		changed := s.jobsChanged
		s.jobsMu.Unlock()
		var available bool
		var expiry sql.NullInt64
		e := s.view(ctx, func(q queryer) error {
			if e := checkAccess(ctx, q); e != nil {
				return e
			}
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+availableOrganization+` LIMIT 1)`, asset, asset, time.Now().UnixMilli()).Scan(&available); e != nil {
				return e
			}
			return q.QueryRowContext(ctx, `SELECT min(x.expires) FROM semantic_jobs j CROSS JOIN organization_execution x ON x.asset=j.asset WHERE (?='' OR j.asset=?) AND x.token<>'' AND x.expires>?`, asset, asset, time.Now().UnixMilli()).Scan(&expiry)
		})
		if e != nil {
			return false, e
		}
		if available || seconds == 0 || !time.Now().Before(deadline) {
			return available, nil
		}
		wait := time.Until(deadline)
		if expiry.Valid {
			if until := time.Until(time.UnixMilli(expiry.Int64)); until < wait {
				wait = max(until, time.Millisecond)
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *Store) WaitOrganizationSlot(ctx context.Context, asset string, seconds int, background bool) (bool, error) {
	if seconds < 0 || seconds > 30 {
		return false, errors.New("等待期限必须介于0和30秒")
	}
	s.jobsMu.Lock()
	s.jobsWaiters++
	s.jobsMu.Unlock()
	defer func() { s.jobsMu.Lock(); s.jobsWaiters--; s.jobsMu.Unlock() }()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	for {
		s.jobsMu.Lock()
		changed := s.jobsChanged
		s.jobsMu.Unlock()
		var available bool
		var expiry sql.NullInt64
		e := s.view(ctx, func(q queryer) error {
			if e := checkAccess(ctx, q); e != nil {
				return e
			}
			now := time.Now().UnixMilli()
			args := []any{asset, asset, now}
			if background {
				args = append(args, now)
			}
			if e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+availableOrganization+organizationSlotPredicate(background)+` LIMIT 1)`, args...).Scan(&available); e != nil {
				return e
			}
			if available || seconds == 0 {
				return nil
			}
			// A lease on another asset may be the sole blocker for this target.
			return q.QueryRowContext(ctx, "SELECT min(x.expires)"+activeOrganizationLeases+
				" AND (?='' OR x.asset=? OR (? AND x.background=1))", now, asset, asset, background).Scan(&expiry)
		})
		if e != nil {
			return false, e
		}
		if available || seconds == 0 || !time.Now().Before(deadline) {
			return available, nil
		}
		wait := time.Until(deadline)
		if expiry.Valid {
			if until := time.Until(time.UnixMilli(expiry.Int64)); until < wait {
				wait = max(until, time.Millisecond)
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}
