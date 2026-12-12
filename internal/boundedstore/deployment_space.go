package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// InitializeDeploymentSpace initializes the initial vector generation on an
// unactivated fresh deployment store.
func (s *Store) InitializeDeploymentSpace(ctx context.Context, space string) error {
	var active bool
	if e := s.view(workContext(ctx, controlWork), func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT activated FROM storage_migration").Scan(&active)
	}); e != nil {
		return e
	}
	if active {
		return errors.New("活动存储不能隐式更换向量空间")
	}
	_, current, e := s.Generation(ctx)
	if e == nil {
		if current != space {
			return errors.New("已保存向量空间与运行时不一致，请运行 ownward rebuild")
		}
		return nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	id, e := newID()
	if e != nil {
		return e
	}
	return s.writeVectorInputs(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'active')", id, space); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1)", id); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_state_mode',?),('derived_schema',?),('derived_layout',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", DerivedStatePopulated, CurrentDerivedSchema, strconv.Itoa(CurrentDerivedLayout))
		return e
	})
}

// EnsureEmptyDerivedSpaceInitialized idempotently initializes an active generation
// when opening a valid empty-derived store (such as immediately after ownward restore)
// with a valid VectorSpace. It never overwrites or mutates an already-populated store.
func (s *Store) EnsureEmptyDerivedSpaceInitialized(ctx context.Context, space string) error {
	space = strings.TrimSpace(space)
	if space == "" {
		return nil
	}
	_, _, err := s.Generation(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var genCount int
	var mode string
	if err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM generations").Scan(&genCount); e != nil {
			return e
		}
		_ = q.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_state_mode'").Scan(&mode)
		return nil
	}); err != nil {
		return err
	}
	if genCount > 0 || (mode != "" && mode != DerivedStateEmpty) {
		return nil
	}
	id, err := newID()
	if err != nil {
		return err
	}
	return s.writeVectorInputs(withAuditSeq(ctx), func(tx *sql.Tx) error {
		var hasState bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE singleton=1)").Scan(&hasState); e != nil {
			return e
		}
		if hasState {
			return nil
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'active')", id, space); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1)", id); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_state_mode',?),('derived_schema',?),('derived_layout',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
			DerivedStatePopulated, CurrentDerivedSchema, strconv.Itoa(CurrentDerivedLayout))
		return e
	})
}
