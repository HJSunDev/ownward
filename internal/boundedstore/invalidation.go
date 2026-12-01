package boundedstore

import (
	"context"
	"database/sql"
	"errors"
)

func (s *Store) invalidateBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	const maxSteps = 64
	didWork := false
	for step := 0; step < maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var asset, snapshot string
		var rev uint64
		var forget bool
		var cursor int64
		e := tx.QueryRowContext(ctx, "SELECT asset,revision,snapshot,forget,cursor FROM invalidation_jobs ORDER BY forget DESC,asset,revision,snapshot LIMIT 1").Scan(&asset, &rev, &snapshot, &forget, &cursor)
		if errors.Is(e, sql.ErrNoRows) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		didWork = true
		var id int64
		var owner, oldSnapshot string
		var ownerRev uint64
		e = tx.QueryRowContext(ctx, `SELECT o.id,o.asset,o.revision,o.snapshot FROM organizations o WHERE o.id IN (
 SELECT d.organization FROM dependencies d WHERE d.asset=? AND (? OR (?<>0 AND d.revision<>?) OR (?<>'' AND d.snapshot<>'' AND d.snapshot<>?) OR coalesce((SELECT revision FROM source_epochs WHERE id=d.asset),0)<>d.source_epoch)
 UNION SELECT o2.id FROM generations g JOIN organizations o2 ON o2.gen_id=g.seq AND o2.asset=? AND o2.state='active' WHERE (? OR (?<>0 AND o2.revision<>?) OR coalesce((SELECT revision FROM source_epochs WHERE id=o2.asset),0)<>o2.source_epoch)
 UNION SELECT o3.id FROM organizations o3 WHERE o3.state<>'active' AND o3.state IN ('staging','ready') AND o3.asset=? AND (? OR (?<>0 AND o3.revision<>?) OR coalesce((SELECT revision FROM source_epochs WHERE id=o3.asset),0)<>o3.source_epoch)
) AND o.id>? AND o.state<>'retired' ORDER BY o.id LIMIT 1`,
			asset, forget, rev, rev, snapshot, snapshot,
			asset, forget, rev, rev,
			asset, forget, rev, rev,
			cursor).Scan(&id, &owner, &ownerRev, &oldSnapshot)
		if errors.Is(e, sql.ErrNoRows) {
			if _, e = tx.ExecContext(ctx, "DELETE FROM invalidation_jobs WHERE asset=? AND revision=? AND snapshot=? AND forget=?", asset, rev, snapshot, forget); e != nil {
				return false, e
			}
			continue
		}
		if e != nil {
			return false, e
		}
		if !forget {
			valid, e := organizationInputsCurrent(ctx, tx, id)
			if e != nil {
				return false, e
			}
			if valid {
				if _, e = tx.ExecContext(ctx, "UPDATE invalidation_jobs SET cursor=? WHERE asset=? AND revision=? AND snapshot=? AND forget=?", id, asset, rev, snapshot, forget); e != nil {
					return false, e
				}
				continue
			}
		}
		if e = s.retireOrganization(ctx, tx, id); e != nil {
			return false, e
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO semantic_jobs SELECT id,revision,'dependency_changed' FROM live_assets WHERE id=? ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason", owner); e != nil {
			return false, e
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO organization_execution(asset) SELECT id FROM live_assets WHERE id=? ON CONFLICT(asset) DO UPDATE SET token='',expires=0", owner); e != nil {
			return false, e
		}
		if _, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,?,0,0)", owner, "retired:"+oldSnapshot); e != nil {
			return false, e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); e != nil {
			return false, e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE invalidation_jobs SET cursor=? WHERE asset=? AND revision=? AND snapshot=? AND forget=?", id, asset, rev, snapshot, forget); e != nil {
			return false, e
		}
	}
	var hasMore bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM invalidation_jobs LIMIT 1)").Scan(&hasMore); err != nil {
		return false, err
	}
	return didWork && hasMore, nil
}
