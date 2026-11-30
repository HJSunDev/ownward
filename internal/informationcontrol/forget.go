package informationcontrol

import (
	"context"
	"errors"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

type forgetBackend interface {
	ProposeForget(context.Context, contract.ForgetRequest) (contract.ForgetReceipt, error)
	DecideForget(context.Context, string, bool, string, []contract.AssetVersion) (contract.ForgetReceipt, error)
	ForgetStatus(context.Context, string) (contract.ForgetReceipt, error)
	CleanForgotten() error
}

func (p *Product) ProposeForget(ctx context.Context, request contract.ForgetRequest) (contract.ForgetReceipt, error) {
	backend, ok := p.kernel.(forgetBackend)
	if !ok {
		return contract.ForgetReceipt{}, errors.New("当前内核未提供遗忘能力")
	}
	return authorized(ctx, p.control, contract.MaintainPermission, func(bound context.Context) (contract.ForgetReceipt, error) {
		return backend.ProposeForget(bound, request)
	})
}

func (p *Product) DecideForget(ctx context.Context, id string, approve bool, confirmCode string) (contract.ForgetReceipt, error) {
	return p.DecideForgetTargets(ctx, id, approve, confirmCode, nil)
}

func (p *Product) DecideForgetTargets(ctx context.Context, id string, approve bool, confirmCode string, expected []contract.AssetVersion) (contract.ForgetReceipt, error) {
	backend, ok := p.kernel.(forgetBackend)
	if !ok {
		return contract.ForgetReceipt{}, errors.New("当前内核未提供遗忘能力")
	}
	bound, _, err := p.control.Begin(ctx, contract.ManagePermission)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	rec, err := backend.DecideForget(bound, id, approve, confirmCode, expected)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	if approve {
		p.control.NotifyChanged()
		p.signal()
	}
	return rec, nil
}

func (p *Product) ForgetStatus(ctx context.Context, id string) (contract.ForgetReceipt, error) {
	backend, ok := p.kernel.(forgetBackend)
	if !ok {
		return contract.ForgetReceipt{}, errors.New("当前内核未提供遗忘能力")
	}
	return authorized(ctx, p.control, contract.ReadPermission, func(bound context.Context) (contract.ForgetReceipt, error) {
		return backend.ForgetStatus(bound, id)
	})
}

func (p *Product) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Product) cleanLoop() {
	defer close(p.done)
	delay := 250 * time.Millisecond
	for {
		select {
		case <-p.stop:
			return
		case <-p.wake:
		}
		if p.cleanupPaused.Load() {
			continue
		}
		p.workMu.Lock()
		backend, ok := p.kernel.(forgetBackend)
		var err error
		if ok {
			err = backend.CleanForgotten()
		}
		if err == nil {
			err = p.cleanRelated()
		}
		p.workMu.Unlock()
		if err != nil {
			timer := time.NewTimer(delay)
			select {
			case <-p.stop:
				timer.Stop()
				return
			case <-timer.C:
				p.signal()
			}
			delay = min(delay*2, 5*time.Second)
		} else {
			delay = 250 * time.Millisecond
		}
	}
}

func (p *Product) Close() { p.closeOnce.Do(func() { close(p.stop); <-p.done }) }
