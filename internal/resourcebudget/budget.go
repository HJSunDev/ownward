package resourcebudget

import (
	"context"
	"errors"
	"sync"
)

const MiB int64 = 1024 * 1024

type contextKey struct{}

func WithContext(ctx context.Context, budget *Budget) context.Context {
	return context.WithValue(ctx, contextKey{}, budget)
}
func FromContext(ctx context.Context, fallback *Budget) *Budget {
	if b, ok := ctx.Value(contextKey{}).(*Budget); ok {
		return b
	}
	return fallback
}

// Budget 在分配工作区之前约束并发总量；控制操作保留独立额度，后台任务受独立子上限与前台等待让渡约束。
type Budget struct {
	mu                              sync.Mutex
	limit, reserved, used, ordinary int64
	backgroundMax, background       int64
	foregroundWaiters               int64
	changed                         chan struct{}
}

func New(limit, reserved int64) (*Budget, error) {
	if limit <= 0 || reserved < 0 || reserved >= limit {
		return nil, errors.New("工作区预算无效")
	}
	return &Budget{limit: limit, reserved: reserved, changed: make(chan struct{})}, nil
}

func NewWithBackground(limit, reserved, backgroundMax int64) (*Budget, error) {
	b, err := New(limit, reserved)
	if err != nil {
		return nil, err
	}
	if backgroundMax < 0 || backgroundMax > limit-reserved {
		return nil, errors.New("后台工作区预算无效")
	}
	b.backgroundMax = backgroundMax
	return b, nil
}

func (b *Budget) SetBackgroundLimit(bytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.backgroundMax = bytes
}

func (b *Budget) signalLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *Budget) Acquire(ctx context.Context, bytes int64, control bool) (func(), error) {
	maximum := b.limit
	if !control {
		maximum -= b.reserved
	}
	if bytes <= 0 || bytes > maximum {
		return nil, errors.New("操作工作区超过可用预算")
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		if b.used+bytes <= b.limit && (control || b.ordinary+bytes <= b.limit-b.reserved) {
			b.used += bytes
			if !control {
				b.ordinary += bytes
			}
			b.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					b.mu.Lock()
					b.used -= bytes
					if !control {
						b.ordinary -= bytes
					}
					b.signalLocked()
					b.mu.Unlock()
				})
			}, nil
		}
		if !control {
			b.foregroundWaiters++
		}
		changed := b.changed
		b.mu.Unlock()
		var waitErr error
		select {
		case <-ctx.Done():
			waitErr = ctx.Err()
		case <-changed:
		}
		if !control {
			b.mu.Lock()
			b.foregroundWaiters--
			if waitErr != nil && b.foregroundWaiters == 0 {
				b.signalLocked()
			}
			b.mu.Unlock()
		}
		if waitErr != nil {
			return nil, waitErr
		}
	}
}

func (b *Budget) AcquireBackground(ctx context.Context, bytes int64) (func(), error) {
	b.mu.Lock()
	maximum := b.limit - b.reserved
	if b.backgroundMax > 0 && b.backgroundMax < maximum {
		maximum = b.backgroundMax
	}
	b.mu.Unlock()
	if bytes <= 0 || bytes > maximum {
		return nil, errors.New("后台工作区超过可用子预算")
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		bgCap := b.limit - b.reserved
		if b.backgroundMax > 0 && b.backgroundMax < bgCap {
			bgCap = b.backgroundMax
		}
		if bytes > bgCap {
			b.mu.Unlock()
			return nil, errors.New("后台工作区超过可用子预算")
		}
		if b.foregroundWaiters == 0 && b.background+bytes <= bgCap && b.ordinary+bytes <= b.limit-b.reserved && b.used+bytes <= b.limit {
			b.used += bytes
			b.ordinary += bytes
			b.background += bytes
			b.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					b.mu.Lock()
					b.used -= bytes
					b.ordinary -= bytes
					b.background -= bytes
					b.signalLocked()
					b.mu.Unlock()
				})
			}, nil
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (b *Budget) Used() int64           { b.mu.Lock(); defer b.mu.Unlock(); return b.used }
func (b *Budget) BackgroundUsed() int64 { b.mu.Lock(); defer b.mu.Unlock(); return b.background }
func (b *Budget) ForegroundWaiting() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.foregroundWaiters > 0
}

// TryAcquire admits optional buffers without waiting on a caller's own work.
func (b *Budget) TryAcquire(bytes int64) (func(), bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes <= 0 || bytes > b.limit-b.used || bytes > b.limit-b.reserved-b.ordinary {
		return nil, false
	}
	b.used += bytes
	b.ordinary += bytes
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.used -= bytes
			b.ordinary -= bytes
			close(b.changed)
			b.changed = make(chan struct{})
			b.mu.Unlock()
		})
	}, true
}
