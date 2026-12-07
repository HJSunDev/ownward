package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/domain"
)

func (s *Store) MatchesEffectiveContexts(ctx context.Context, generation, id string, contexts []domain.Context) (bool, error) {
	return s.MatchesEffectiveContextsScope(ctx, generation, id, contexts, false)
}

func (s *Store) MatchesEffectiveContextsScope(ctx context.Context, generation, id string, contexts []domain.Context, includeArchived bool) (bool, error) {
	if _, ok := ctx.Value(snapshotKey{}).(snapshot); !ok {
		var result bool
		e := s.WithSnapshot(ctx, func(ctx context.Context) error {
			var e error
			result, e = s.MatchesEffectiveContextsScope(ctx, generation, id, contexts, includeArchived)
			return e
		})
		return result, e
	}
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	valid := true
	e := s.view(ctx, func(q queryer) error {
		var payload string
		var lifecycleInt int
		if e := q.QueryRowContext(ctx, "SELECT payload,lifecycle_state FROM "+viewName+" WHERE id=?", id).Scan(&payload, &lifecycleInt); e != nil {
			return e
		}
		if includeArchived && lifecycleInt == 1 {
			recordDeliveryAllowArchived(ctx)
		}
		var org OrganizationVersion
		orgLoaded := false
		var e error
		valid, e = visitRequiredContexts(ctx, contexts, func(key, value [32]byte) (bool, error) {
			if !orgLoaded {
				if generation != "" {
					org, e = s.CurrentOrganizationScope(ctx, generation, id, includeArchived)
					if e != nil && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, ErrNotFound) {
						return false, e
					}
				}
				orgLoaded = true
			}
			var count, compatible int
			e := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(value=?),0) FROM (SELECT key,value FROM lexical_contexts WHERE payload=? UNION ALL SELECT i.key,i.value FROM organization_contexts i WHERE i.organization=? AND NOT EXISTS(SELECT 1 FROM lexical_contexts x WHERE x.payload=? AND x.lower_key=i.lower_key)) WHERE key=?`, value[:], payload, org.ID, payload, key[:]).Scan(&count, &compatible)
			return count == 0 || compatible > 0, e
		})
		return e
	})
	return valid, e
}

func (s *Store) ExplicitContextKey(ctx context.Context, id, key string) (bool, error) {
	var yes bool
	digest, _ := lowerDigest(strings.NewReader(key))
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lexical_contexts c JOIN searchable_assets a ON a.payload=c.payload WHERE a.id=? AND c.lower_key=?)", id, digest[:]).Scan(&yes)
	})
	return yes, e
}
