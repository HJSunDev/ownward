package boundedstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/HJSunDev/ownward/internal/contract"
)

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
