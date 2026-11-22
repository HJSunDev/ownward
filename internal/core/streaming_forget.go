package core

import (
	"context"
	"errors"

	"github.com/HJSunDev/ownward/internal/contract"
)

func (s *StreamingAssets) StopUsing(targets, recovered []contract.AssetVersion, operation string, persist func([]contract.AssetVersion) error) error {
	// The SQLite control authority checks target versions and publishes the
	// stop-use barrier in the same transaction as persist's control decision.
	if len(targets) == 0 || operation == "" || persist == nil {
		return errors.New("遗忘决定不完整")
	}
	return persist(targets)
}

func (s *StreamingAssets) CleanForgotten() error {
	if s.Store.IsMaintenanceDeferred() {
		return contract.ErrForgetCleanupDeferred
	}
	if e := s.cleanDeliveryMaterials(false); e != nil {
		return e
	}
	if e := s.Store.DrainMaintenance(context.Background()); e != nil {
		return e
	}
	pending, e := s.Store.HasPendingForget(context.Background())
	if e != nil {
		return e
	}
	if pending {
		return contract.ErrForgetCleanupDeferred
	}
	return nil
}
