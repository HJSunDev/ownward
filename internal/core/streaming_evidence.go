package core

import (
	"context"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func (s *StreamingAssets) buildRetrieval(ctx context.Context, build func(context.Context, io.Writer) error) (*contract.StreamResult, error) {
	s.deliveryMu.RLock()
	defer s.deliveryMu.RUnlock()
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var doc *streamjson.Document
		var stamp boundedstore.RetrievalStamp
		collector := boundedstore.NewDeliveryCollector(ctx, s.Scratch)
		snapRootCtx := boundedstore.WithDeliveryCollector(resourcebudget.WithContext(ctx, resourcebudget.FromContext(ctx, s.Budget)), collector)
		err := s.Store.WithSnapshot(snapRootCtx, func(snapCtx context.Context) error {
			var err error
			stamp, err = s.Store.RetrievalStamp(snapCtx)
			if err != nil {
				return err
			}
			doc, err = streamjson.BuildSized(snapCtx, s.Scratch, 192*1024, 256*1024, resourcebudget.FromContext(snapCtx, s.Budget), s.DiskBytes, func(w io.Writer) error { return build(snapCtx, w) })
			return err
		})
		basis, basisErr := collector.Basis(stamp)
		if err = errors.Join(err, basisErr); err != nil {
			closeErr := resourcebudget.CloseOwned(basis.Close)
			if doc != nil {
				closeErr = errors.Join(closeErr, resourcebudget.CloseOwned(doc.Close))
			}
			if closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
			if errors.Is(err, boundedstore.ErrSnapshotInterrupted) && ctx.Err() == nil && attempt+1 < maxAttempts {
				lastErr = err
				continue
			}
			return nil, err
		}
		scope, authErr := s.Store.PrepareDelivery(ctx, basis)
		if authErr != nil {
			if e := resourcebudget.CloseOwned(func() error { return errors.Join(doc.Close(), basis.Close()) }); e != nil {
				return nil, errors.Join(authErr, e)
			}
			lastErr = authErr
			if attempt+1 < maxAttempts && ctx.Err() == nil {
				continue
			}
			return nil, authErr
		}
		bound := func(delivery context.Context) (context.Context, func()) {
			checking, cancel := context.WithCancel(context.WithoutCancel(ctx))
			stop := context.AfterFunc(delivery, cancel)
			return checking, func() { stop(); cancel() }
		}
		check := func(delivery context.Context) error {
			checking, done := bound(delivery)
			defer done()
			if err := delivery.Err(); err != nil {
				return err
			}
			return s.Store.AuthorizeDeliveryBasis(checking, basis)
		}
		result := &contract.StreamResult{
			Value: streamjson.RawSource{Node: doc.RootContext(context.WithoutCancel(ctx))},
			Check: check,
			Close: doc.Close,
			AcquireDelivery: func(delivery context.Context) (contract.DeliveryLeaseResponse, error) {
				if err := delivery.Err(); err != nil {
					return contract.DeliveryLeaseResponse{}, err
				}
				access, done := bound(delivery)
				defer done()
				return s.Store.AdmitDelivery(access, scope)
			},
		}
		s.trackResult(result, scope)
		return result, nil
	}
	return nil, lastErr
}

func (s *StreamingAssets) evidenceTool(ctx context.Context, operation string, args streamjson.Node) (*contract.StreamResult, error) {
	if operation == "ownward_evidence_search" {
		query, e := queryField(ctx, args)
		if e != nil {
			return nil, e
		}
		id, e := fieldString(args, "source_id", 256)
		if e != nil {
			return nil, e
		}
		limit, e := integerField(args, "limit")
		if e != nil {
			return nil, e
		}
		if limit == 0 {
			limit = 3
		}
		if limit < 1 || limit > 8 {
			return nil, errors.New("证据数量必须介于一和八之间")
		}
		return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
			stamp, e := s.Store.RetrievalStamp(ctx)
			if e != nil {
				return e
			}
			if id != "" {
				if _, mErr := s.Store.ReadAssetMeta(ctx, id, 0); mErr != nil && !errors.Is(mErr, boundedstore.ErrNotFound) {
					return mErr
				}
			}
			refs, e := s.Store.RankEvidenceSource(ctx, stamp.Generation, id, query, limit)
			if e != nil {
				return e
			}
			return writeJSON(w, struct {
				Evidence []domain.EvidenceReference `json:"evidence"`
			}{refs})
		})
	}
	return s.readEvidencePage(ctx, args)
}
