package boundedstore

import (
	"context"
)

func (s *Store) SemanticCounts(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	e := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, `SELECT coalesce(o.id,0),coalesce(o.status,'indexing'),
 CASE WHEN o.status NOT IN ('indexing','local_vector_ready','organized') THEN h.data END,
 EXISTS(SELECT 1 FROM vectors v WHERE v.organization=o.id),EXISTS(SELECT 1 FROM dependencies deps WHERE deps.organization=o.id)
 FROM searchable_assets a LEFT JOIN derived_state d ON d.singleton=1 LEFT JOIN generations g ON g.id=d.generation
 LEFT JOIN organizations o ON o.gen_id=g.seq AND o.state='active' AND o.asset=a.id AND o.revision=a.revision AND o.source_epoch=coalesce((SELECT revision FROM source_epochs WHERE id=a.id),0)
 LEFT JOIN organization_headers h ON h.organization=o.id`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var oid int64
			var status string
			var data []byte
			var vec, deps bool
			if e = rows.Scan(&oid, &status, &data, &vec, &deps); e != nil {
				return e
			}
			if deps {
				ok, e := organizationInputsCurrentScope(ctx, q, oid, true)
				if e != nil {
					return e
				}
				if !ok {
					out["indexing"]++
					continue
				}
			}
			var header compactOrgHeader
			if !canonicalOrganizationStatus(status) {
				header, e = decodeCompactHeaderBlob(data)
				if e != nil {
					return e
				}
			}
			out[resolvedOrganizationStatus(status, vec, header.Receipt)]++
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		var pending int
		if e = q.QueryRowContext(ctx, "SELECT count(*) FROM semantic_jobs j CROSS JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision LEFT JOIN derived_state d ON d.singleton=1 WHERE "+visibleSemanticJob).Scan(&pending); e != nil {
			return e
		}
		out["pending_work"] = pending
		return nil
	})
	return out, e
}
