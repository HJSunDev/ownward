package contract

import (
	"context"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/domain"
)

type Permission string

var (
	// ErrPurgeScopeChanged means a target was missing or its revision changed
	// before the atomic lifecycle/purge barrier committed.
	ErrPurgeScopeChanged = errors.New("目标资产不存在或修订版本已变化，请刷新后重试")

	// ErrPurgeCleanupDeferred means background physical scrubbing or controlled
	// copy removal is still in progress and cannot yet be marked completed.
	ErrPurgeCleanupDeferred = errors.New("物理擦除清理尚未完成全部受控副本与索引清零")

	// ErrPurgeConflict means the caller reused a purge client_operation_id with
	// mismatched parameters.
	ErrPurgeConflict = errors.New("擦除操作标识与已登记参数不一致")
)

const (
	MaxLifecycleTargets            = 64
	LocalPrincipal                 = "local"
	ReadPermission      Permission = "read"
	MaintainPermission  Permission = "maintain"
	ManagePermission    Permission = "manage"

	LifecycleActive   = "active"
	LifecycleArchived = "archived"

	TierNormal = "normal"
	TierQuiet  = "quiet"

	CurateActionQuiet   = "quiet"
	CurateActionNormal  = "normal"
	CurateActionRemove  = "remove"
	CurateActionRestore = "restore"

	PurgeActionExecute = "execute"
	PurgeActionStatus  = "status"

	PurgeScopeAsset      = "asset"
	PurgeScopeHistory    = "history"
	PurgeScopeSpanRedact = "span_redact"

	DeliveryLeaseAcquire  = "acquire"
	DeliveryLeaseRenew    = "renew"
	DeliveryLeaseReverify = "reverify"
	DeliveryLeaseRelease  = "release"
)

type CurateTarget struct {
	ID                string `json:"id"`
	ExpectedRevision  uint64 `json:"expected_revision"`
	ExpectedArchiveOp string `json:"expected_archive_op,omitempty"`
}

type CurateRequest struct {
	Action            string         `json:"action"`
	ArchiveOp         string         `json:"archive_op,omitempty"`
	Targets           []CurateTarget `json:"targets,omitempty"`
	Reason            string         `json:"reason,omitempty"`
	ClientOperationID string         `json:"client_operation_id,omitempty"`
}

type CurateItemResult struct {
	ID             string `json:"id"`
	Revision       uint64 `json:"revision"`
	LifecycleState string `json:"lifecycle_state"`
	RetrievalTier  string `json:"retrieval_tier"`
	ArchivedAt     string `json:"archived_at,omitempty"`
	ArchiveOp      string `json:"archive_op,omitempty"`
}

type CurateResult struct {
	ArchiveOp string             `json:"archive_op,omitempty"`
	Results   []CurateItemResult `json:"results"`
}

type CounterpartMatch struct {
	Selector    *domain.TextSelector `json:"selector,omitempty"`
	StartRune   *int                 `json:"start_rune,omitempty"`
	EndRune     *int                 `json:"end_rune,omitempty"`
	Exact       string               `json:"exact,omitempty"`
	Disposition string               `json:"disposition"`
}
type PurgeSpan struct {
	AnchorVersion      string               `json:"anchor_version,omitempty"`
	CounterpartMatches []CounterpartMatch   `json:"counterpart_matches,omitempty"`
	Selector           *domain.TextSelector `json:"selector,omitempty"`
	StartRune          *int                 `json:"start_rune,omitempty"`
	EndRune            *int                 `json:"end_rune,omitempty"`
	Replacement        string               `json:"replacement,omitempty"`
}

type PurgeTarget struct {
	OriginalRef            string      `json:"original_ref,omitempty"`
	ExpectedArchiveOp      string      `json:"expected_archive_op,omitempty"`
	ExpectedLifecycleState string      `json:"expected_lifecycle_state,omitempty"`
	ExpectedRetrievalTier  string      `json:"expected_retrieval_tier,omitempty"`
	ID                     string      `json:"id"`
	ExpectedRevision       uint64      `json:"expected_revision"`
	Spans                  []PurgeSpan `json:"spans,omitempty"`
}

type PurgeRequest struct {
	Action            string        `json:"action" jsonschema:"物理擦除执行传 execute，按回执查询擦除清理进度传 status"`
	OperationID       string        `json:"operation_id,omitempty" jsonschema:"仅在 status 查询动作下传入指定擦除操作标识；execute 动作禁止传入"`
	Scope             string        `json:"scope,omitempty" jsonschema:"在 execute 动作下必填：asset、history 或 span_redact"`
	Targets           []PurgeTarget `json:"targets,omitempty" jsonschema:"在 execute 动作下必填的一到六十四条待擦除目标"`
	ClientOperationID string        `json:"client_operation_id,omitempty" jsonschema:"仅在 execute 动作下使用的可选跨进程重试幂等标识"`
}

type PurgeTargetStatus struct {
	AffectedVersions []string `json:"affected_versions,omitempty"`
	ID               string   `json:"id"`
	Revision         uint64   `json:"revision,omitempty"`
	Status           string   `json:"status"`
}

type PurgeReceipt struct {
	OperationID          string              `json:"operation_id"`
	Scope                string              `json:"scope"`
	State                string              `json:"state"`
	BarrierDeletionEpoch uint64              `json:"barrier_deletion_epoch"`
	Targets              []PurgeTargetStatus `json:"targets"`
}

func (r PurgeReceipt) Terminal() bool {
	return r.State == "completed"
}

type DeliveryJobs struct {
	Assets []string `json:"assets"`
	Lease  string   `json:"lease,omitempty"`
}

type DeliveryLeaseRequest struct {
	AccessStamp       string        `json:"access_stamp,omitempty"`
	Jobs              *DeliveryJobs `json:"jobs,omitempty"`
	PurgeInputTargets []string      `json:"purge_input_targets,omitempty"`
	Action            string        `json:"action,omitempty"`
	LeaseID           string        `json:"lease_id,omitempty"`
}

type DeliveryLeaseResponse struct {
	OK      bool   `json:"ok"`
	LeaseID string `json:"lease_id,omitempty"`

	GrantedDelEpoch uint64 `json:"granted_deletion_epoch,omitempty"`
	ExpiresAtUnixMs int64  `json:"expires_at_unix_ms,omitempty"`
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

type LifecycleControl interface {
	Curate(context.Context, CurateRequest) (CurateResult, error)
	Purge(context.Context, PurgeRequest) (PurgeReceipt, error)
}
