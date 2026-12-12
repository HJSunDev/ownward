package boundedstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/HJSunDev/ownward/internal/domain"
)

func (s *Store) MatchesEffectiveContexts(ctx context.Context, generation, id string, contexts []domain.Context) (bool, error) {
	return s.MatchesEffectiveContextsScope(ctx, generation, id, contexts, false)
}

func (s *Store) MatchesEffectiveContextsScope(ctx context.Context, generation, id string, contexts []domain.Context, includeArchived bool) (bool, error) {
	return s.matchContexts(ctx, generation, id, contexts, includeArchived, false)
}

// 没有声明相关键只能视为兼容，不能据此解除降噪。
func (s *Store) MatchesDeclaredTopic(ctx context.Context, generation, id string, includeArchived bool) (bool, error) {
	if !hasRequiredContexts(ctx, nil) {
		return false, nil
	}
	return s.matchContexts(ctx, generation, id, nil, includeArchived, true)
}

func (s *Store) matchContexts(ctx context.Context, generation, id string, contexts []domain.Context, includeArchived, requireDeclared bool) (bool, error) {
	if _, ok := ctx.Value(snapshotKey{}).(snapshot); !ok {
		var result bool
		e := s.WithSnapshot(ctx, func(ctx context.Context) error {
			var e error
			result, e = s.matchContexts(ctx, generation, id, contexts, includeArchived, requireDeclared)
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
		var e error
		valid, e = s.matchVisiblePayloadContexts(ctx, q, generation, id, payload, contexts, includeArchived, requireDeclared)
		return e
	})
	return valid, e
}

// The caller has selected the payload and checked its lifecycle in this snapshot.
func (s *Store) matchVisiblePayloadContexts(ctx context.Context, q queryer, generation, id, payload string, contexts []domain.Context, includeArchived, requireDeclared bool) (bool, error) {
	if !hasRequiredContexts(ctx, contexts) {
		return true, nil
	}
	var err error
	var org OrganizationVersion
	if generation != "" {
		org, err = s.CurrentOrganizationScope(ctx, generation, id, includeArchived)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrNotFound) {
			return false, err
		}
	}
	return compareContextRows(ctx, q, payload, org.ID, contexts, requireDeclared)
}
