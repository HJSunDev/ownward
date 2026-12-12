package boundedstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/HJSunDev/ownward/internal/contract"
)

// BrowseAnchor is the actual sort key of the last delivered asset.
type BrowseAnchor struct {
	ArchivedAt string `json:"a"`
	Updated    string `json:"u"`
	ID         string `json:"i"`
}

type CursorAccess struct {
	Instance  string `json:"i"`
	Principal string `json:"p"`
	Revision  uint64 `json:"r"`
}

func (s *Store) CursorAccess(ctx context.Context) (CursorAccess, error) {
	var binding CursorAccess
	err := s.view(ctx, func(q queryer) error {
		if err := checkAccess(ctx, q); err != nil {
			return err
		}
		instance, err := readInstanceIDQueryer(ctx, q)
		if err != nil {
			return err
		}
		binding.Instance = instance
		if a, ok := ctx.Value(accessKey{}).(accessLease); ok {
			binding.Principal, binding.Revision = a.principal, a.revision
		} else {
			var stopping bool
			err = q.QueryRowContext(ctx, "SELECT revision,stopping FROM access_header WHERE singleton=1").Scan(&binding.Revision, &stopping)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if stopping {
				return ErrAccess
			}
			if err == nil {
				binding.Principal = contract.LocalPrincipal
			}
		}
		return nil
	})
	return binding, err
}

// BrowseAssets uses a live keyset. Context conflicts never consume a result slot.
func (s *Store) BrowseAssets(ctx context.Context, generation, scope string, after *BrowseAnchor, limit int) ([]BrowseAnchor, error) {
	if limit < 1 || limit > 101 {
		return nil, errors.New("无效的浏览页大小")
	}
	var items []BrowseAnchor
	err := s.WithSnapshot(ctx, func(ctx context.Context) error {
		return s.view(ctx, func(q queryer) error {
			view, condition := assetJoinFilterForScope(scope, true)
			if scope != contract.LifecycleActive {
				recordDeliveryAllowArchived(ctx)
			}
			query := "SELECT a.id,a.payload,a.archived_at,a.updated FROM " + view + " a WHERE " + condition
			var args []any
			if after != nil {
				query += " AND (a.archived_at<? OR (a.archived_at=? AND (a.updated<? OR (a.updated=? AND a.id>?))))"
				args = []any{after.ArchivedAt, after.ArchivedAt, after.Updated, after.Updated, after.ID}
			}
			query += " ORDER BY a.archived_at DESC,a.updated DESC,a.id ASC"
			rows, err := q.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var item BrowseAnchor
				var payload string
				if err = rows.Scan(&item.ID, &payload, &item.ArchivedAt, &item.Updated); err != nil {
					return err
				}
				match, err := s.matchVisiblePayloadContexts(ctx, q, generation, item.ID, payload, nil, scope != contract.LifecycleActive, false)
				if err != nil {
					return err
				}
				if match {
					items = append(items, item)
					if len(items) == limit {
						break
					}
				}
			}
			return rows.Err()
		})
	})
	return items, err
}
