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

// Begin binds local single-system state at request start and verifies deletion
// epoch continuity through commit and delivery.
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
	if state.Access != nil && state.Access.Handoff != nil && state.Access.Handoff.Phase == "retired" {
		return ctx, nil, ErrInactive
	}
	if state.InformationControl == nil || state.InformationControl.SystemID == "" {
		return ctx, nil, ErrDenied
	}
	if state.Stopping {
		return ctx, nil, errors.New("遗忘屏障正在恢复，请稍后继续")
	}
	if op, ok := contract.Operation(ctx); ok {
		op.System = state.InformationControl.SystemID
		op.Principal = contract.LocalPrincipalV2
		ctx = contract.WithOperation(ctx, op)
	}
	epoch := state.InformationControl.DeletionRevision
	sysID := state.InformationControl.SystemID
	ctx = contract.WithInformationSystem(ctx, sysID)
	check := func() error {
		current := c.State()
		if current.ReadError != nil {
			return current.ReadError
		}
		if current.Stopping || current.InformationControl == nil || current.InformationControl.SystemID != sysID {
			return ErrDenied
		}
		if current.InformationControl.DeletionRevision != epoch {
			return errors.New("资料已发生遗忘，请重新取得当前信息")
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
