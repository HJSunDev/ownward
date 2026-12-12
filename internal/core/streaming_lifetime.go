package core

import (
	"context"
	"errors"
	"sync"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

// 短时登记实际持有的输入。清理只检查交集，不等待其他来源的推理。
func (s *StreamingAssets) holdInput(check boundedstore.DeliveryBlock) func() {
	s.materialMu.Lock()
	if s.calculating == nil {
		s.calculating = make(map[*boundedstore.DeliveryBlock]struct{})
	}
	s.calculating[&check] = struct{}{}
	s.materialMu.Unlock()
	return func() { s.materialMu.Lock(); delete(s.calculating, &check); s.materialMu.Unlock() }
}
func (s *StreamingAssets) holdCalculation(id string) func() {
	return s.holdInput(func(targets map[string]bool) bool { return targets[id] })
}

// 在释放读快照之前接管实际来源，复用交付所用的依赖闭包和暂存预算。
func (s *StreamingAssets) captureInputs(ctx context.Context, read func(context.Context) error) (func(*error), error) {
	s.deliveryMu.RLock()
	defer s.deliveryMu.RUnlock()
	collector := boundedstore.NewDeliveryCollector(ctx, s.Scratch)
	var scope *boundedstore.DeliveryScope
	var release func()
	err := s.Store.WithSnapshot(boundedstore.WithDeliveryCollector(ctx, collector), func(snap context.Context) error {
		stamp, err := s.Store.RetrievalStamp(snap)
		if err != nil {
			return err
		}
		if err = read(snap); err != nil {
			return err
		}
		basis, err := collector.Basis(stamp)
		if err != nil {
			return err
		}
		scope, err = s.Store.PrepareDelivery(snap, basis)
		if err == nil {
			release = s.holdInput(scope.Touches)
		}
		return err
	})
	return func(failure *error) {
		if release != nil {
			resourcebudget.CloseInto(failure, scope.Close)
			release()
		} else {
			resourcebudget.CloseInto(failure, collector.Close)
		}
	}, err
}

// deliveryMaterials owns only undelivered copies, never durable source data.
type deliveryMaterials struct {
	mu      sync.Mutex
	check   func(context.Context) error
	copies  map[*materialCopy]struct{}
	invalid bool
	scope   *boundedstore.DeliveryScope
}
type materialCopy struct{ close func() error }

// All copy transitions are serialized by d.mu. A failed close remains in
// both registries, so a later release or purge maintenance can finish it.
func (s *StreamingAssets) releaseCopy(d *deliveryMaterials, copy *materialCopy) error {
	if _, ok := d.copies[copy]; ok {
		if err := copy.close(); err != nil {
			return err
		}
		if len(d.copies) == 1 {
			if err := d.scope.Close(); err != nil {
				return err
			}
		}
		delete(d.copies, copy)
	}
	if len(d.copies) == 0 {
		d.invalid = true
		s.materialMu.Lock()
		delete(s.materials, d)
		s.materialMu.Unlock()
	}
	return nil
}

func (s *StreamingAssets) trackResult(r *contract.StreamResult, scope *boundedstore.DeliveryScope) {
	d := &deliveryMaterials{scope: scope, check: r.Check, copies: make(map[*materialCopy]struct{})}
	s.materialMu.Lock()
	if s.materials == nil {
		s.materials = make(map[*deliveryMaterials]struct{})
	}
	s.materials[d] = struct{}{}
	s.materialMu.Unlock()
	retain := func(close func() error) (func() error, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.invalid {
			return nil, errors.Join(errors.New("交付材料已失效"), resourcebudget.CloseOwned(close))
		}
		if e := d.check(context.Background()); e != nil {
			return nil, errors.Join(e, resourcebudget.CloseOwned(close))
		}
		copy := &materialCopy{close: close}
		d.copies[copy] = struct{}{}
		return func() error {
			d.mu.Lock()
			defer d.mu.Unlock()
			return s.releaseCopy(d, copy)
		}, nil
	}
	// The result was built under the execution barrier. Check again at each
	// transport handoff, including one racing a completed forgetting operation.
	original := &materialCopy{close: r.Close}
	d.copies[original] = struct{}{}
	r.Close = func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		return s.releaseCopy(d, original)
	}
	r.Retain = retain
}

func (s *StreamingAssets) cleanDeliveryMaterials(all bool) error {
	_, err := s.drainMaterials(all)
	return err
}

func (s *StreamingAssets) drainMaterials(all bool) ([]boundedstore.DeliveryBlock, error) {
	var pending []boundedstore.DeliveryBlock
	s.cleanLocators(all)
	// 只在构造快照结果到登记交接期间串行化。
	s.deliveryMu.Lock()
	s.materialMu.Lock()
	for block := range s.calculating {
		pending = append(pending, *block)
	}
	list := make([]*deliveryMaterials, 0, len(s.materials))
	for d := range s.materials {
		list = append(list, d)
	}
	s.materialMu.Unlock()
	s.deliveryMu.Unlock()
	var result error
	for _, d := range list {
		d.mu.Lock()
		if all || d.check(boundedstore.WithControlWork(context.Background())) != nil {
			d.invalid = true
			for c := range d.copies {
				result = errors.Join(result, s.releaseCopy(d, c))
			}
			if len(d.copies) > 0 {
				pending = append(pending, d.scope.Touches)
			}
		}
		d.mu.Unlock()
	}
	return pending, result
}
