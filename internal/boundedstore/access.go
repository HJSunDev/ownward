package boundedstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/HJSunDev/ownward/internal/contract"
)

// AccessHeader holds single-system local authority epochs and stop barriers.
type AccessHeader struct {
	System                  string
	Revision, DeletionEpoch uint64
	Stopping                bool
}

func permissionMask(values []contract.Permission) int {
	mask := 0
	for _, value := range values {
		switch value {
		case contract.ReadPermission:
			mask |= 1
		case contract.MaintainPermission:
			mask |= 2
		case contract.ManagePermission:
			mask |= 4
		}
	}
	return mask
}

func (s *Store) PublishAccess(ctx context.Context, h AccessHeader, expected uint64) error {
	ctx = workContext(ctx, controlWork)
	if h.System == "" || h.Revision != expected+1 {
		return errors.New("控制修订或变更批次无效")
	}
	return contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			var revision, deletionEpoch uint64
			var system string
			err := tx.QueryRowContext(ctx, "SELECT system,revision,deletion_epoch FROM access_header WHERE singleton=1").Scan(&system, &revision, &deletionEpoch)
			if expected == 0 {
				if !errors.Is(err, sql.ErrNoRows) {
					return errors.New("信息体系已经初始化")
				}
			} else if err != nil || revision != expected || system != h.System || h.DeletionEpoch < deletionEpoch {
				return errors.New("控制状态已变化")
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO access_header(singleton,system,revision,deletion_epoch,stopping) VALUES(1,?,?,?,?) ON CONFLICT(singleton) DO UPDATE SET revision=excluded.revision,deletion_epoch=excluded.deletion_epoch,stopping=excluded.stopping", h.System, h.Revision, h.DeletionEpoch, h.Stopping)
			return err
		})
	})
}

type accessLease struct {
	system, principal string
	revision, epoch   uint64
	permission        int
}

type accessKey struct{}
type rebuildAccessKey struct{}

// WithRebuildAccess marks an already-authorized rebuild context so concurrent
// forget operations advancing deletion_epoch do not falsely abort rebuild
// storage work with ErrAccess while system stop remains strictly enforced.
func WithRebuildAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, rebuildAccessKey{}, true)
}

var ErrAccess = errors.New("该连接未获准执行此操作，或信息体系状态已经变化")

// BeginAccess binds a local single-system access lease at the start of an operation.
func (s *Store) BeginAccess(ctx context.Context, _ string, permission contract.Permission) (context.Context, error) {
	if permission == contract.ManagePermission {
		ctx = workContext(ctx, controlWork)
	}
	mask := permissionMask([]contract.Permission{permission})
	if mask == 0 {
		return nil, ErrAccess
	}
	c, done, err := s.reader(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	lease := accessLease{
		principal:  contract.LocalPrincipalV2,
		permission: mask,
	}
	var stopping bool
	err = c.QueryRowContext(ctx, "SELECT system,revision,deletion_epoch,stopping FROM access_header WHERE singleton=1").Scan(&lease.system, &lease.revision, &lease.epoch, &stopping)
	if err != nil || lease.system == "" || stopping {
		return nil, ErrAccess
	}
	if op, ok := contract.Operation(ctx); ok {
		op.System = lease.system
		op.Principal = contract.LocalPrincipalV2
		ctx = contract.WithOperation(ctx, op)
	}
	ctx = contract.WithInformationSystem(ctx, lease.system)
	return context.WithValue(ctx, accessKey{}, lease), nil
}

func checkAccess(ctx context.Context, q querier) error {
	lease, ok := ctx.Value(accessKey{}).(accessLease)
	if !ok {
		return nil
	}
	var epoch uint64
	var stopping bool
	err := q.QueryRowContext(ctx, "SELECT deletion_epoch,stopping FROM access_header WHERE singleton=1 AND system=?", lease.system).Scan(&epoch, &stopping)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrAccess
	}
	ignoreDeletionEpoch, _ := ctx.Value(rebuildAccessKey{}).(bool)
	if (!ignoreDeletionEpoch && epoch != lease.epoch) || stopping {
		return ErrAccess
	}
	return nil
}

func (s *Store) CheckAccess(ctx context.Context) error {
	c, done, err := s.reader(ctx)
	if err != nil {
		return err
	}
	defer done()
	return checkAccess(ctx, c)
}

// AuthorizeDelivery orders delivery start against control/asset publication.
func (s *Store) AuthorizeDelivery(ctx context.Context, sources map[string]uint64) error {
	c, done, err := s.reader(ctx)
	if err != nil {
		return err
	}
	defer done()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := checkAccess(ctx, c); err != nil {
		return err
	}
	for id, before := range sources {
		var after uint64
		err := c.QueryRowContext(ctx, "SELECT revision FROM source_epochs WHERE id=?", id).Scan(&after)
		if err != nil {
			return err
		}
		if after != before {
			return errors.New("材料生成后资料已变化，请按原操作接续")
		}
	}
	return ctx.Err()
}
