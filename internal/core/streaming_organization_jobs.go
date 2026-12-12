package core

import (
	"context"
	"errors"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

var _ contract.OrganizationJobCapability = (*StreamingAssets)(nil)

func (s *StreamingAssets) organizationJobsTool(ctx context.Context, request contract.StreamRequest) (*contract.StreamResult, error) {
	ctx, err := s.Store.BeginAccess(ctx, contract.AuthenticationDigest(ctx), contract.MaintainPermission)
	if err != nil {
		return nil, err
	}
	args, doc, err := s.streamArguments(ctx, request.Arguments)
	if err != nil {
		return nil, err
	}
	var input contract.OrganizationJobRequest
	err = args.DecodeSmall(&input, 4096)
	if doc != nil {
		resourcebudget.CloseInto(&err, doc.Close)
	}
	if err != nil {
		return nil, err
	}
	if len(input.AssetID) > 256 || len(input.AfterAssetID) > 256 || len(input.Lease) > 256 {
		return nil, errors.New("组织执行身份过长")
	}
	var out contract.OrganizationJobResult
	switch input.Action {
	case "claim":
		out.Claim, err = s.Store.ClaimOrganizationAfter(ctx, input.AssetID, input.RequestID, input.LeaseSeconds, input.AfterAssetID, input.Background)
		out.Available = out.Claim != nil
	case "renew", "release":
		out.Claim, err = s.Store.ChangeOrganizationLease(ctx, input.AssetID, input.Lease, input.LeaseSeconds, input.Action == "release")

	case "wait":
		out.Available, err = s.Store.WaitOrganizationSlot(ctx, input.AssetID, input.WaitSeconds, input.Background)
	default:
		return nil, errors.New("不支持的组织待办操作")
	}
	if err != nil {
		return nil, err
	}
	result, err := s.directJSONResult(ctx, out)
	if claim := out.Claim; err == nil && claim != nil {
		guard := context.WithoutCancel(ctx)
		result.Check = func(delivery context.Context) error {
			if err := delivery.Err(); err != nil {
				return err
			}
			return s.Store.CheckDeliveryJobs(guard, []string{claim.AssetID}, claim.Lease)
		}
	}
	return result, err
}

func (s *StreamingAssets) OrganizationJobs(ctx context.Context, input contract.OrganizationJobRequest) (contract.OrganizationJobResult, error) {
	return streamValue[contract.OrganizationJobResult](ctx, s, "ownward_semantic_jobs", input)
}
