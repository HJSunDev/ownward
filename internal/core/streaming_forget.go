package core

import (
	"context"
	"errors"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func (s *StreamingAssets) BindRelatedCleanup() {
	if s == nil || s.Store == nil {
		return
	}
	s.Store.SetRelatedCleanup(func() error {
		return s.cleanDeliveryMaterials(false)
	})
}

func (s *StreamingAssets) ProposeForget(ctx context.Context, request contract.ForgetRequest) (contract.ForgetReceipt, error) {
	ctx, err := s.Store.BeginAccess(boundedstore.WithControlWork(ctx), "", contract.MaintainPermission)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	return s.Store.ProposeForget(ctx, request)
}

func (s *StreamingAssets) InspectForgetProposal(ctx context.Context, id string, expected []contract.AssetVersion) (boundedstore.ForgetProposalDetail, error) {
	ctx, err := s.Store.BeginAccess(boundedstore.WithControlWork(ctx), "", contract.ManagePermission)
	if err != nil {
		return boundedstore.ForgetProposalDetail{}, err
	}
	return s.Store.InspectForgetProposal(ctx, id, expected)
}

func (s *StreamingAssets) DecideForget(ctx context.Context, id string, approve bool, confirmCode string, expected []contract.AssetVersion) (contract.ForgetReceipt, error) {
	ctx, err := s.Store.BeginAccess(boundedstore.WithControlWork(ctx), "", contract.ManagePermission)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	return s.Store.DecideForget(ctx, id, approve, confirmCode, expected)
}

func (s *StreamingAssets) ForgetStatus(ctx context.Context, id string) (contract.ForgetReceipt, error) {
	ctx, err := s.Store.BeginAccess(boundedstore.WithControlWork(ctx), "", contract.ReadPermission)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	return s.Store.ForgetStatus(ctx, id)
}

func (s *StreamingAssets) forgetRequestTool(ctx context.Context, root streamjson.Node) (*contract.StreamResult, error) {
	var req contract.ForgetRequest
	if err := root.DecodeSmall(&req, 64*1024); err != nil {
		return nil, err
	}
	rec, err := s.Store.ProposeForget(ctx, req)
	if err != nil {
		return nil, err
	}
	return s.smallResult(ctx, map[string]any{"receipt": rec})
}

func (s *StreamingAssets) forgetStatusTool(ctx context.Context, root streamjson.Node) (*contract.StreamResult, error) {
	id, err := fieldString(root, "id", 256)
	if err != nil {
		return nil, err
	}
	rec, err := s.Store.ForgetStatus(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.smallResult(ctx, map[string]any{"receipt": rec})
}

func (s *StreamingAssets) StopUsing(targets, _ []contract.AssetVersion, operation string, persist func([]contract.AssetVersion) error) error {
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
