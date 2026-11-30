package contract

import (
	"context"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/domain"
)

type Permission string

// ErrForgetScopeChanged means a target was missing or its revision/content
// changed before the stop-use barrier committed.
var ErrForgetScopeChanged = errors.New("遗忘目标已变化，请刷新后重新确认")

// ErrForgetCleanupDeferred means physical forget cleanup or controlled copy
// purging is still blocked by an active snapshot/migration/workspace barrier
// and MUST NOT be treated as forget completion.
var ErrForgetCleanupDeferred = errors.New("存储遗忘清理暂缓，尚未完成全部受控副本清理")

// ErrForgetConflict means the caller reused an operation ID with mismatched
// targets or attempted to flip an already-decided forget operation.
var ErrForgetConflict = errors.New("遗忘操作目标与已登记参数不一致，或该操作已有终态决定")

const (
	MaxForgetTargets              = 64
	LocalPrincipalV2              = "local-v2"
	ReadPermission     Permission = "read"
	MaintainPermission Permission = "maintain"
	ManagePermission   Permission = "manage"
)

type ForgetRequest struct {
	ID      string         `json:"id"`
	Targets []AssetVersion `json:"targets"`
}

type ForgetTargetPreview struct {
	ID            string                 `json:"id"`
	Revision      uint64                 `json:"revision"`
	Kind          domain.InformationKind `json:"kind"`
	ContentSHA256 string                 `json:"content_sha256"`
	ContentBytes  int64                  `json:"content_bytes"`
	ContentPrefix string                 `json:"content_prefix"`
	Source        domain.Source          `json:"source,omitempty"`
	CreatedAt     string                 `json:"created_at"`
	UpdatedAt     string                 `json:"updated_at"`
	HasOriginal   bool                   `json:"has_original"`
}

type ForgetReceipt struct {
	ID          string                `json:"id"`
	SystemID    string                `json:"system_id,omitempty"`
	Status      string                `json:"status"`
	Digest      string                `json:"digest,omitempty"`
	Targets     []AssetVersion        `json:"targets"`
	Affected    []AssetVersion        `json:"affected,omitempty"`
	Preview     []ForgetTargetPreview `json:"preview,omitempty"`
	Instruction string                `json:"instruction,omitempty"`
	ProposedAt  string                `json:"proposed_at,omitempty"`
	Error       string                `json:"error,omitempty"`
}

func (r ForgetReceipt) Terminal() bool {
	return r.Status == "completed" || r.Status == "declined"
}

type InformationControlState struct {
	SystemID         string `json:"system_id"`
	OwnerID          string `json:"owner_id,omitempty"`
	DeletionRevision uint64 `json:"deletion_revision"`
}

func (s InformationControlState) Validate() error {
	if strings.TrimSpace(s.SystemID) == "" {
		return errors.New("信息体系身份无效")
	}
	return nil
}

// CommitGuard serializes deterministic local commits against deletion/epoch checks.
type CommitGuard func(func() error) error
type commitGuardKey struct{}

func WithCommitGuard(ctx context.Context, guard CommitGuard) context.Context {
	return context.WithValue(ctx, commitGuardKey{}, guard)
}

func Commit(ctx context.Context, write func() error) error {
	if guard, ok := ctx.Value(commitGuardKey{}).(CommitGuard); ok {
		return guard(write)
	}
	return write()
}

type ForgetControl interface {
	ProposeForget(context.Context, ForgetRequest) (ForgetReceipt, error)
	ForgetStatus(context.Context, string) (ForgetReceipt, error)
}
