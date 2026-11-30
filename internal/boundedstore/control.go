package boundedstore

import (
	"context"
	"database/sql"
	"strings"
)

func (s *Store) OperationGeneration(ctx context.Context) (uint64, error) {
	var generation uint64
	err := s.write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM operation_receipts").Scan(&count); err != nil {
			return err
		}
		if count >= 4096 {
			if _, err := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='operation_generation'"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM operation_receipts"); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='operation_generation'").Scan(&generation)
	})
	return generation, err
}

func readInstanceIDQueryer(ctx context.Context, q queryer) (string, error) {
	var inst string
	err := q.QueryRowContext(ctx, "SELECT CAST(value AS TEXT) FROM store_meta WHERE key='instance_id'").Scan(&inst)
	return strings.TrimSpace(inst), err
}

func (s *Store) InstanceID(ctx context.Context) (string, error) {
	var inst string
	err := s.view(ctx, func(q queryer) error {
		var e error
		inst, e = readInstanceIDQueryer(ctx, q)
		return e
	})
	return inst, err
}
