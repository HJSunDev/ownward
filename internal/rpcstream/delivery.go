package rpcstream

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type MaterialPin func(context.Context, string) (io.Closer, error)

type deliveryAction func(context.Context, contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error)

// The lease belongs to this material until it has been closed or handed to
// the next process. Renewal and final verification carry only the opaque ID.
type deliveryHold struct {
	id          string
	authority   context.Context
	action      deliveryAction
	stop        context.CancelFunc
	done        chan struct{}
	lost        context.Context
	expired     atomic.Bool
	transferred bool
	pin         io.Closer
}

func keepDelivery(parent context.Context, action deliveryAction, grant contract.DeliveryLeaseResponse, expired func(*deliveryHold), pin MaterialPin) (*deliveryHold, error) {
	var guard io.Closer
	if pin != nil {
		var err error
		guard, err = pin(parent, grant.LeaseID)
		if err != nil {
			return nil, err
		}
	}
	// 对端转交的编号须先持锁再由同一写者接管。过期的初次授予不得用于新副本。
	if grant.ExpiresAtUnixMs == 0 || time.Now().UnixMilli() >= grant.ExpiresAtUnixMs {
		renewed, err := action(parent, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseRenew, LeaseID: grant.LeaseID})
		if err != nil || !renewed.OK || renewed.LeaseID != grant.LeaseID {
			if guard != nil {
				_ = guard.Close()
			}
			return nil, errors.Join(err, errors.New("交付登记未能接管"))
		}
		grant = renewed
	}
	life, stop := context.WithCancel(context.WithoutCancel(parent))
	lost, lose := context.WithCancel(context.Background())
	h := &deliveryHold{pin: guard, authority: context.WithoutCancel(parent), id: grant.LeaseID, action: action, stop: stop, done: make(chan struct{}), lost: lost}
	go func() {
		until := time.UnixMilli(grant.ExpiresAtUnixMs)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		defer func() {
			close(h.done)
			if h.expired.Load() {
				lose()
				expired(h)
			}
		}()
		for {
			select {
			case <-life.Done():
				return
			case <-timer.C:
				h.expired.Store(true)
				return
			case <-tick.C:
				ctx, cancel := context.WithDeadline(life, minTime(until, time.Now().Add(3*time.Second)))
				next, err := action(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseRenew, LeaseID: h.id})
				cancel()
				if life.Err() != nil {
					return
				}
				if err != nil || !next.OK || next.LeaseID != h.id {
					continue
				}
				until = time.UnixMilli(next.ExpiresAtUnixMs)
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(time.Until(until))
			}
		}
	}()
	return h, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func (h *deliveryHold) finish() {
	h.stop()
	<-h.done
	if h.pin != nil {
		_ = h.pin.Close()
	}
	if h.transferred {
		return
	}
	_ = releaseGrant(h.authority, h.action, h.id)
}
func releaseGrant(parent context.Context, action deliveryAction, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
	defer cancel()
	_, err := action(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseRelease, LeaseID: id})
	return err
}
func (h *deliveryHold) verify(ctx context.Context, jobs *contract.DeliveryJobs) error {
	if h.expired.Load() {
		return errors.New("交付登记已到期")
	}
	r, err := h.action(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseReverify, LeaseID: h.id, Jobs: jobs})
	if err != nil {
		return err
	}
	if !r.OK || r.LeaseID != h.id {
		return errors.New("交付登记失效")
	}
	return nil
}

// OwnInput ties an identified redaction frame to its source targets before
// it is parked, forwarded, or executed. The grant is never used to deliver output.
func OwnInput(ctx context.Context, tool string, doc *streamjson.Document, args streamjson.Node, action deliveryAction, pin MaterialPin, cancel func()) (func() error, error) {
	if tool != "ownward_purge" {
		return doc.Close, nil
	}
	field := func(key string) string {
		n, ok, e := args.Field(key)
		if e != nil || !ok {
			return ""
		}
		v, _ := n.String(64)
		return strings.TrimSpace(v)
	}
	if field("action") != contract.PurgeActionExecute || field("scope") != contract.PurgeScopeSpanRedact {
		return doc.Close, nil
	}
	targets, ok, err := args.Field("targets")
	if err != nil || !ok || targets.Kind != '[' || targets.Count < 1 || targets.Count > contract.MaxLifecycleTargets {
		return nil, errors.New("擦除输入目标无效")
	}
	ids := make([]string, 0, targets.Count)
	it := targets.Children()
	for {
		target, e := it.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		n, ok, e := target.Field("id")
		if e != nil || !ok {
			return nil, errors.New("缺少擦除输入目标")
		}
		id, e := n.String(512 * 1024)
		if e != nil {
			return nil, e
		}
		ids = append(ids, strings.TrimSpace(id))
	}
	if action == nil {
		return nil, errors.New("缺少擦除输入登记入口")
	}
	grant, err := action(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseAcquire, PurgeInputTargets: ids})
	if err != nil {
		return nil, err
	}
	if !grant.OK || grant.LeaseID == "" {
		return nil, errors.New("擦除输入尚未登记")
	}
	hold, err := keepDelivery(ctx, action, grant, func(*deliveryHold) { cancel() }, pin)
	if err != nil {
		resourcebudget.CloseInto(&err, doc.Close)
		return nil, errors.Join(err, releaseGrant(ctx, action, grant.LeaseID))
	}
	var finish sync.Once
	return func() error {
		if err := doc.Close(); err != nil {
			return err
		}
		finish.Do(hold.finish)
		return nil
	}, nil
}

// Retain cleanup ownership after a failure. Successful, common-path closes
// create no goroutine. A failing public close still returns its actual error.
func CloseInput(closeMaterial func() error) error {
	err := closeMaterial()
	if err != nil {
		go resourcebudget.RetryClose(closeMaterial)
	}
	return err
}
