package informationcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/HJSunDev/ownward/internal/contract"
)

var (
	ErrDenied   = errors.New("该连接未获准执行此操作")
	ErrInactive = errors.New("该信息体系已停用，拒绝可写访问")
)

// Control enforces single-system local authority epochs and deletion barriers.
type Control struct {
	mu        sync.Mutex
	authority contract.ControlAuthority
	changed   chan struct{}
	stopping  bool
}

type credentialKey struct{}

// Authenticate tags a trusted local caller context without trusting tool parameters.
func Authenticate(ctx context.Context, credential string) context.Context {
	value := digest(credential)
	return context.WithValue(contract.WithAuthenticationDigest(ctx, value), credentialKey{}, value)
}

func New(authority contract.ControlAuthority) *Control { return &Control{authority: authority} }

func (c *Control) State() contract.ControlState {
	if c == nil || c.authority == nil {
		return contract.ControlState{}
	}
	return c.authority.ReadControl()
}

func (c *Control) SystemID() string {
	state := c.State()
	if state.InformationControl == nil {
		return ""
	}
	return state.InformationControl.SystemID
}

func digest(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (c *Control) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed == nil {
		c.changed = make(chan struct{})
	}
	return c.changed
}

func (c *Control) notifyChangedLocked() {
	if c.changed != nil {
		close(c.changed)
		c.changed = make(chan struct{})
	}
}

func (c *Control) NotifyChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notifyChangedLocked()
}

// TryBeginStop atomically runs the underlying store shutdown check under c.mu
// (preserving the global c.mu -> Store.writeMu lock order) and seals Control
// against admitting new operations only if no purge cleanup is pending.
func (c *Control) TryBeginStop(fn func() (bool, error)) (bool, error) {
	if c == nil {
		if fn != nil {
			return fn()
		}
		return true, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return true, nil
	}
	if fn != nil {
		ok, err := fn()
		if err != nil || !ok {
			return false, err
		}
	}
	c.stopping = true
	c.notifyChangedLocked()
	return true, nil
}

// Begin binds local single-system state at request start and verifies control
// revision continuity through commit and delivery (while per-asset concurrent
// writes and purges isolate via source_epochs without blocking unrelated assets).
func (c *Control) Begin(ctx context.Context, permission contract.Permission) (context.Context, func() error, error) {
	if permission != contract.ReadPermission && permission != contract.MaintainPermission && permission != contract.ManagePermission {
		return ctx, nil, ErrDenied
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.State()
	if state.ReadError != nil {
		return ctx, nil, state.ReadError
	}
	if state.InformationControl == nil || state.InformationControl.SystemID == "" {
		return ctx, nil, ErrDenied
	}
	if c.stopping || state.Stopping {
		return ctx, nil, errors.New("服务正在停止或恢复屏障，请稍后继续")
	}
	if op, ok := contract.Operation(ctx); ok {
		op.System = state.InformationControl.SystemID
		op.Principal = contract.LocalPrincipal
		ctx = contract.WithOperation(ctx, op)
	}
	rev := state.Revision
	sysID := state.InformationControl.SystemID
	ctx = contract.WithInformationSystem(ctx, sysID)
	check := func() error {
		current := c.State()
		if current.ReadError != nil {
			return current.ReadError
		}
		if c.stopping || current.Stopping || current.InformationControl == nil || current.InformationControl.SystemID != sysID {
			return ErrDenied
		}
		if current.Revision != rev {
			return errors.New("权威控制状态已更新，请重新取得当前信息")
		}
		return ctx.Err()
	}
	finish := func() error { c.mu.Lock(); defer c.mu.Unlock(); return check() }
	guard := func(write func() error) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := check(); err != nil {
			return err
		}
		return write()
	}
	return contract.WithCommitGuard(ctx, guard), finish, nil
}
