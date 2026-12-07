package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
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

func (s *StreamingAssets) CleanPurge() error {
	if s == nil || s.Store == nil {
		return nil
	}
	return errors.Join(s.cleanDeliveryMaterials(false), s.Store.DrainMaintenance(context.Background()))
}

func decodeDeliveryBasisToken(token string) (boundedstore.DeliveryBasis, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil || len(raw) == 0 || len(raw) > 256*1024 {
		return boundedstore.DeliveryBasis{}, errors.New("交付核验凭据无效")
	}
	var basis boundedstore.DeliveryBasis
	if err := json.Unmarshal(raw, &basis); err != nil {
		return boundedstore.DeliveryBasis{}, errors.New("交付核验凭据格式无效")
	}
	return basis, nil
}

func (s *StreamingAssets) VerifyDeliveryLease(ctx context.Context, req contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error) {
	if s == nil || s.Store == nil {
		return contract.DeliveryLeaseResponse{}, errors.New("存储不可用")
	}
	ctx, err := s.Store.BeginAccess(ctx, contract.AuthenticationDigest(ctx), contract.ReadPermission)
	if err != nil {
		return contract.DeliveryLeaseResponse{}, err
	}
	return s.Store.HandleDeliveryLease(ctx, req, decodeDeliveryBasisToken)
}

func (s *StreamingAssets) Curate(ctx context.Context, req contract.CurateRequest) (contract.CurateResult, error) {
	return streamValue[contract.CurateResult](ctx, s, "ownward_curate", req)
}

func (s *StreamingAssets) Purge(ctx context.Context, req contract.PurgeRequest) (contract.PurgeReceipt, error) {
	if strings.TrimSpace(req.Action) == contract.PurgeActionStatus {
		if s == nil || s.Store == nil {
			return contract.PurgeReceipt{}, errors.New("存储不可用")
		}
		boundCtx, err := s.Store.BeginAccess(boundedstore.WithControlWork(ctx), contract.AuthenticationDigest(ctx), contract.ReadPermission)
		if err != nil {
			return contract.PurgeReceipt{}, err
		}
		return s.Store.Purge(boundCtx, req)
	}
	return streamValue[contract.PurgeReceipt](ctx, s, "ownward_purge", req)
}

func (s *StreamingAssets) directJSONResult(ctx context.Context, value any) (*contract.StreamResult, error) {
	doc, err := streamjson.Build(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(value)
	})
	if err != nil {
		return nil, err
	}
	return &contract.StreamResult{
		Value: streamjson.RawSource{Node: doc.RootContext(context.WithoutCancel(ctx))},
		Check: func(context.Context) error { return nil },
		Close: doc.Close,
	}, nil
}

func (s *StreamingAssets) curateTool(ctx context.Context, root streamjson.Node) (*contract.StreamResult, bool, error) {
	boundCtx, _, err := s.bindWriteOperation(ctx, "ownward_curate", root)
	if err != nil {
		return nil, false, err
	}
	var req contract.CurateRequest
	if err := root.DecodeSmall(&req, 256*1024); err != nil {
		return nil, false, err
	}
	res, err := s.Store.Curate(boundCtx, req)
	if err != nil {
		return nil, false, err
	}
	act := strings.TrimSpace(req.Action)
	needClean := act == contract.CurateActionRemove || act == contract.CurateActionRestore
	if act == contract.CurateActionRestore {
		s.wakeShortVectors()
	}
	sr, err := s.directJSONResult(boundCtx, res)
	return sr, needClean, err
}

func (s *StreamingAssets) purgeTool(ctx context.Context, root streamjson.Node) (*contract.StreamResult, bool, error) {
	var req contract.PurgeRequest
	if err := root.DecodeSmall(&req, 512*1024); err != nil {
		return nil, false, err
	}
	act := strings.TrimSpace(req.Action)
	boundCtx := ctx
	needClean := false
	if act != contract.PurgeActionStatus {
		var err error
		boundCtx, err = s.Store.BeginAccess(boundCtx, contract.AuthenticationDigest(boundCtx), contract.MaintainPermission)
		if err != nil {
			return nil, false, err
		}
		boundCtx, _, err = s.bindWriteOperation(boundCtx, "ownward_purge", root)
		if err != nil {
			return nil, false, err
		}
		needClean = true
	} else {
		boundCtx = boundedstore.WithControlWork(boundCtx)
	}
	rec, err := s.Store.Purge(boundCtx, req)
	if err != nil {
		return nil, false, err
	}
	if act == contract.PurgeActionExecute && strings.TrimSpace(req.Scope) == contract.PurgeScopeSpanRedact {
		s.wakeShortVectors()
	}
	sr, err := s.directJSONResult(boundCtx, rec)
	return sr, needClean, err
}
