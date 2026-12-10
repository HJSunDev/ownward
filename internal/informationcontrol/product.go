package informationcontrol

import (
	"context"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

// Product is the shared single-system authorization and purge-cleanup boundary.
type Product struct {
	kernel  contract.ProductCapability
	control *Control
}

var _ contract.ProductCapability = (*Product)(nil)
var _ contract.SearchPageCapability = (*Product)(nil)
var _ contract.LifecycleControl = (*Product)(nil)

func NewProduct(kernel contract.ProductCapability, control *Control) *Product {
	return &Product{kernel: kernel, control: control}
}

func authorized[T any](ctx context.Context, c *Control, permission contract.Permission, run func(context.Context) (T, error)) (T, error) {
	var zero T
	bound, finish, err := c.Begin(ctx, permission)
	if err != nil {
		return zero, err
	}
	value, runErr := run(bound)
	if err := finish(); err != nil {
		return zero, err
	}
	return value, runErr
}

func (p *Product) Rules(ctx context.Context) string { return p.kernel.Rules(ctx) }

func (p *Product) Create(ctx context.Context, input contract.CreateInput) (contract.MutationResult, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) (contract.MutationResult, error) {
		return p.kernel.Create(bound, input)
	})
}

func (p *Product) CreateBatch(ctx context.Context, input []contract.CreateInput) ([]contract.MutationBatchResult, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) ([]contract.MutationBatchResult, error) {
		return p.kernel.CreateBatch(bound, input)
	})
}

func (p *Product) Update(ctx context.Context, input contract.UpdateInput) (contract.MutationResult, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) (contract.MutationResult, error) {
		return p.kernel.Update(bound, input)
	})
}

func (p *Product) Read(ctx context.Context, id string) (domain.Information, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (domain.Information, error) {
		return p.kernel.Read(bound, id)
	})
}

func (p *Product) ReadInformation(ctx context.Context, id string, options ...contract.ReadOptions) (contract.InformationRead, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (contract.InformationRead, error) {
		return p.kernel.ReadInformation(bound, id, options...)
	})
}

func (p *Product) ReadEvidence(ctx context.Context, id string) (domain.Evidence, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (domain.Evidence, error) {
		return p.kernel.ReadEvidence(bound, id)
	})
}

func (p *Product) ReadEvidenceWithBasis(ctx context.Context, id string) (contract.EvidenceRead, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (contract.EvidenceRead, error) {
		return p.kernel.ReadEvidenceWithBasis(bound, id)
	})
}

func (p *Product) CheckInformation(ctx context.Context, bases []string) ([]contract.InformationCheck, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) ([]contract.InformationCheck, error) {
		return p.kernel.CheckInformation(bound, bases)
	})
}

func (p *Product) SearchEvidence(ctx context.Context, input contract.EvidenceSearchInput) ([]domain.EvidenceReference, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) ([]domain.EvidenceReference, error) {
		return p.kernel.SearchEvidence(bound, input)
	})
}

func (p *Product) Search(ctx context.Context, input contract.SearchInput) ([]contract.SearchResult, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) ([]contract.SearchResult, error) {
		return p.kernel.Search(bound, input)
	})
}

func (p *Product) SearchPage(ctx context.Context, input contract.SearchInput) (contract.SearchPage, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (contract.SearchPage, error) {
		if paged, ok := p.kernel.(contract.SearchPageCapability); ok {
			return paged.SearchPage(bound, input)
		}
		results, err := p.kernel.Search(bound, input)
		if err != nil {
			return contract.SearchPage{}, err
		}
		return contract.SearchPage{Results: results}, nil
	})
}

func (p *Product) Navigate(ctx context.Context, ids, types []string, depth, limit int) (contract.NavigationResult, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (contract.NavigationResult, error) {
		return p.kernel.Navigate(bound, ids, types, depth, limit)
	})
}

func (p *Product) SemanticWork(ctx context.Context, limit int) ([]semantics.Work, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) ([]semantics.Work, error) {
		return p.kernel.SemanticWork(bound, limit)
	})
}

func (p *Product) SemanticWorkFor(ctx context.Context, ids []string) ([]semantics.Work, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) ([]semantics.Work, error) {
		return p.kernel.SemanticWorkFor(bound, ids)
	})
}

func (p *Product) SubmitSemantic(ctx context.Context, input semantics.Submission) (contract.OrganizationState, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) (contract.OrganizationState, error) {
		return p.kernel.SubmitSemantic(bound, input)
	})
}

func (p *Product) SubmitSemanticBatch(ctx context.Context, input []semantics.Submission) ([]contract.SemanticSubmissionResult, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) ([]contract.SemanticSubmissionResult, error) {
		return p.kernel.SubmitSemanticBatch(bound, input)
	})
}

func (p *Product) Organization(string) (contract.OrganizationState, error) {
	return contract.OrganizationState{}, errors.New("状态查询需要认证上下文")
}

func (p *Product) OrganizationFor(ctx context.Context, id string) (contract.OrganizationState, error) {
	return authorized(ctx, p.control, contract.ReadPermission, func(context.Context) (contract.OrganizationState, error) {
		return p.kernel.Organization(id)
	})
}

func (p *Product) SemanticStatus() map[string]int {
	out, err := authorized(context.Background(), p.control, contract.ReadPermission, func(context.Context) (map[string]int, error) {
		return p.kernel.SemanticStatus(), nil
	})
	if err != nil {
		return nil
	}
	return out
}

func (p *Product) ManagementAuthorization(ctx context.Context) (func() error, error) {
	_, finish, e := p.control.Begin(ctx, contract.ManagePermission)
	return finish, e
}

func (p *Product) Curate(ctx context.Context, req contract.CurateRequest) (contract.CurateResult, error) {
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) (contract.CurateResult, error) {
		return p.kernel.Curate(bound, req)
	})
}

func (p *Product) Purge(ctx context.Context, req contract.PurgeRequest) (contract.PurgeReceipt, error) {
	perm := contract.MaintainPermission
	if strings.TrimSpace(req.Action) == contract.PurgeActionStatus {
		perm = contract.ReadPermission
	}
	rec, err := authorized(ctx, p.control, perm, func(bound context.Context) (contract.PurgeReceipt, error) {
		return p.kernel.Purge(bound, req)
	})
	if err == nil && perm == contract.MaintainPermission {
		p.control.NotifyChanged()
	}
	return rec, err
}
