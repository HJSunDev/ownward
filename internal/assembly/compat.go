package assembly

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
)

type CompatibilityAction string

const (
	ActionFresh           CompatibilityAction = "fresh"
	ActionDirectOpen      CompatibilityAction = "direct_open"
	ActionUpgradeRequired CompatibilityAction = "upgrade_required"
	ActionReject          CompatibilityAction = "reject"
)

const (
	ReasonFormatUpgrade          = "format_upgrade"
	ReasonCompatibleSpaceRelabel = "compatible_space_relabel"
	ReasonDerivedLayoutRebuild   = "derived_layout_rebuild"
	ReasonVectorSpaceRebuild     = "vector_space_rebuild"
	ReasonResumeUpgrade          = "resume_upgrade"
)

var (
	ErrUpgradeRequired                   = errors.New("当前资料库需要经正式升级入口完成后再打开")
	ErrIncompatibleStore                 = errors.New("当前资料库与本版本不兼容，未修改任何内容")
	ErrRollbackBlockedByPostSwitchWrites = errors.New("切换后已产生不可逆业务写入，拒绝执行有损降级回退")
)

type CompatibilityVerdict struct {
	Action                     CompatibilityAction               `json:"action"`
	Reasons                    []string                          `json:"reasons,omitempty"`
	Message                    string                            `json:"message"`
	Inspection                 boundedstore.DeploymentInspection `json:"inspection"`
	TargetContract             boundedstore.DataContract         `json:"target_contract"`
	SourceContract             boundedstore.DataContract         `json:"source_contract"`
	RequiresPause              bool                              `json:"requires_pause"`
	RebuildsVectors            bool                              `json:"rebuilds_vectors"`
	ChangesFormat              bool                              `json:"changes_format"`
	PostWriteRollbackSupported bool                              `json:"post_write_rollback_supported"`
}

type CompatibilityError struct {
	Err     error
	Verdict CompatibilityVerdict
}

func (e *CompatibilityError) Error() string {
	if e == nil {
		return ""
	}
	if e.Verdict.Message != "" {
		return e.Verdict.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return ErrIncompatibleStore.Error()
}

func (e *CompatibilityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// BuildDataContract strictly derives and verifies the runtime's durable
// DataContract from the sealed composition manifest with zero missing-key
// fallbacks. Any omission or mismatch against compiled binary constants fails closed.
func BuildDataContract(manifest composition.Manifest, mode ProductSemantics) (boundedstore.DataContract, error) {
	sub, ok := component(manifest, "authority-substrate")
	if !ok {
		return boundedstore.DataContract{}, errors.New("组合清单缺少 authority-substrate 组件")
	}
	storageFmt := configString(sub.Config, "storage_format")
	assetSchema := configString(sub.Config, "asset_schema")
	ownerWorkSchema := configString(sub.Config, "owner_work_schema")
	controlSchema := configString(sub.Config, "control_schema")
	sqliteFmt := configInt(sub.Config, "sqlite_format")
	if storageFmt != boundedstore.StorageFormatV1 {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 authority-substrate.storage_format 无效: %q", storageFmt)
	}
	if sqliteFmt != boundedstore.CurrentSQLiteFormat {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 authority-substrate.sqlite_format 与程序版本不匹配: 清单 %d, 程序 %d", sqliteFmt, boundedstore.CurrentSQLiteFormat)
	}
	if assetSchema != boundedstore.AssetSchemaV1 {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 authority-substrate.asset_schema 无效: %q", assetSchema)
	}
	if ownerWorkSchema != boundedstore.OwnerWorkSchemaV1 {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 authority-substrate.owner_work_schema 无效: %q", ownerWorkSchema)
	}
	if controlSchema != contract.ControlStateSchema && controlSchema != contract.UserControlStateSchema && controlSchema != contract.AccessControlStateSchema {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 authority-substrate.control_schema 无效: %q", controlSchema)
	}

	kern, ok := component(manifest, "kernel")
	if !ok {
		return boundedstore.DataContract{}, errors.New("组合清单缺少 kernel 组件")
	}
	derivedSchema := configString(kern.Config, "derived_schema")
	derivedLayout := configInt(kern.Config, "derived_layout")
	if derivedSchema != boundedstore.CurrentDerivedSchema {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 kernel.derived_schema 与程序不匹配: 清单 %q, 程序 %q", derivedSchema, boundedstore.CurrentDerivedSchema)
	}
	if derivedLayout != boundedstore.CurrentDerivedLayout {
		return boundedstore.DataContract{}, fmt.Errorf("组合清单 kernel.derived_layout 与程序不匹配: 清单 %d, 程序 %d", derivedLayout, boundedstore.CurrentDerivedLayout)
	}

	var vecCap, vecSpace string
	var vecDims int
	if mode != Basic {
		vec, ok := component(manifest, "vector")
		if !ok {
			return boundedstore.DataContract{}, errors.New("组合清单缺少 vector 组件")
		}
		vecCap = configString(vec.Config, "capability")
		vecSpace = configString(vec.Config, "space")
		vecDims = configInt(vec.Config, "dimensions")
		if vecCap == "" || vecSpace == "" || vecDims <= 0 {
			return boundedstore.DataContract{}, errors.New("组合清单 vector 组件缺少 capability/space/dimensions 声明")
		}
		if mode == Collaborative && configString(vec.Config, "bundle_schema") != embedding.ManifestSchema {
			return boundedstore.DataContract{}, fmt.Errorf("组合清单 vector.bundle_schema 无效: %q", configString(vec.Config, "bundle_schema"))
		}
	}
	dc := boundedstore.CurrentDataContract(vecCap, vecSpace, vecDims)
	if err := dc.Validate(); err != nil {
		return boundedstore.DataContract{}, err
	}
	return dc, nil
}

// AssessCompatibility evaluates a strictly read-only DeploymentInspection
// against target DataContract in deterministic top-down mutually exclusive order.
func AssessCompatibility(ins boundedstore.DeploymentInspection, target boundedstore.DataContract) CompatibilityVerdict {
	return AssessCompatibilityForOpen(ins, target, false)
}

// AssessCompatibilityForOpen evaluates compatibility for opening DataDir.
// When allowProbingOpen is true (used strictly by --probe-gate / managed
// probing service startup), a published target in activating/admitting_handoff
// is permitted to proceed through full format/structure/contract verification
// while ordinary CLI/business openers still fail closed.
func AssessCompatibilityForOpen(ins boundedstore.DeploymentInspection, target boundedstore.DataContract, allowProbingOpen bool) CompatibilityVerdict {
	v := CompatibilityVerdict{
		Inspection:     ins,
		TargetContract: target,
	}

	// 1. Fresh directory or unsupported non-SQLite/pending-restore directory FIRST.
	switch ins.Kind {
	case boundedstore.DeploymentFresh:
		v.Action = ActionFresh
		v.Message = "空白资料目录，可直接初始化"
		return v
	case boundedstore.DeploymentUnsupported:
		v.Action = ActionReject
		if ins.StructureIssue != "" {
			v.Message = ins.StructureIssue
		} else {
			v.Message = "资料目录缺少有效首版存储指针，拒绝打开"
		}
		return v
	case boundedstore.DeploymentPendingRestore:
		v.Action = ActionReject
		v.Message = "备份恢复尚未完成，请使用同一备份继续恢复"
		return v
	}

	// 2. Incomplete upgrade.json takes precedence over normal open checks so
	// valid intermediate upgrade/rollback states always resume cleanly.
	if ins.HasUpgradeJournal && ins.UpgradeJournal != nil {
		phase := ins.UpgradeJournal.Phase
		switch phase {
		case boundedstore.UpgradePhaseActivated:
			// Active observation window: normal open on TargetID continues.
		case boundedstore.UpgradePhaseCommitting:
			// Post-admit commit cleanup completes cleanly under L3 when TargetID is active.
			if !ins.UpgradeJournal.Activation.Admitted || ins.StoreID != ins.UpgradeJournal.TargetID {
				v.Action = ActionUpgradeRequired
				v.Reasons = []string{ReasonResumeUpgrade}
				v.RequiresPause = true
				v.Message = fmt.Sprintf("资料库存在未收口的升级状态（阶段：%s），请使用 ownward upgrade 续接完成", phase)
				return v
			}
		case boundedstore.UpgradePhaseActivating, boundedstore.UpgradePhaseAdmitting:
			// Only an explicit --probe-gate / managed probing service may open the published
			// target before /admit flips business admission; ordinary openers stay blocked.
			if !allowProbingOpen || ins.StoreID != ins.UpgradeJournal.TargetID {
				v.Action = ActionUpgradeRequired
				v.Reasons = []string{ReasonResumeUpgrade}
				v.RequiresPause = true
				v.Message = fmt.Sprintf("资料库存在未收口的升级状态（阶段：%s），请使用 ownward upgrade 续接完成", phase)
				return v
			}
		case boundedstore.UpgradePhaseCopying, boundedstore.UpgradePhaseUpgrading, boundedstore.UpgradePhasePrepared:
			// Regime B online prep keeps SourceID active for source binary; for target binary or Regime A, resume upgrade.
			if ins.UpgradeJournal.Mode != boundedstore.UpgradeModeCollaborativeOnline || ins.StoreID != ins.UpgradeJournal.SourceID {
				v.Action = ActionUpgradeRequired
				v.Reasons = []string{ReasonResumeUpgrade}
				v.RequiresPause = true
				v.Message = fmt.Sprintf("资料库存在未完成的升级操作（阶段：%s），请使用 ownward upgrade 续接或 --cancel 取消", phase)
				return v
			}
		case boundedstore.UpgradePhaseRestoringService:
			// Data rollback, copy deletion, and isolation-marker restoration are 100% verified complete.
			// Permit the active rollback target store to open normally so old-service restart succeeds
			// cleanly for both unmodified legacy and new-protocol binaries while retaining recovery journal.
			expectedActive := ins.UpgradeJournal.RollbackTargetID
			if expectedActive == "" {
				expectedActive = ins.UpgradeJournal.SourceID
			}
			if ins.StoreID != expectedActive || !ins.UpgradeJournal.AllNonActiveCopiesDeleted(expectedActive) {
				v.Action = ActionUpgradeRequired
				v.Reasons = []string{ReasonResumeUpgrade}
				v.RequiresPause = true
				v.Message = fmt.Sprintf("资料库存在未收口的升级回退状态（阶段：%s），请使用 ownward upgrade --rollback 续接完成", phase)
				return v
			}
		default:
			// isolating, catching_up, verifying, publishing, rolling_back
			v.Action = ActionUpgradeRequired
			v.Reasons = []string{ReasonResumeUpgrade}
			v.RequiresPause = true
			v.Message = fmt.Sprintf("资料库存在未收口的升级状态（阶段：%s），请使用 ownward upgrade 续接完成", phase)
			return v
		}
	}

	// 3. SQLite physical format bounds.
	if ins.SQLiteFormat < boundedstore.MinSQLiteFormat || ins.SQLiteFormat > boundedstore.CurrentSQLiteFormat {
		v.Action = ActionReject
		if ins.SQLiteFormat > boundedstore.CurrentSQLiteFormat {
			v.Message = fmt.Sprintf("资料库格式版本（%d）高于当前程序支持上限（%d），请升级到更新版本的 Ownward 打开；当前资料未修改", ins.SQLiteFormat, boundedstore.CurrentSQLiteFormat)
		} else {
			v.Message = fmt.Sprintf("不支持的资料库格式版本（%d）；当前资料未修改", ins.SQLiteFormat)
		}
		return v
	}

	// 4. Structural invariants (page_size, auto_vacuum, tables, control header, per-gen vectors) & retired handoff.
	if !ins.StructureValid {
		v.Action = ActionReject
		if ins.StructureIssue != "" {
			v.Message = "资料库结构校验未通过：" + ins.StructureIssue
		} else {
			v.Message = "资料库结构无效，拒绝打开"
		}
		return v
	}
	if ins.HasControl && ins.ControlState.Access != nil && ins.ControlState.Access.Handoff != nil && ins.ControlState.Access.Handoff.Phase == "retired" {
		v.Action = ActionReject
		v.Message = informationcontrol.ErrInactive.Error()
		return v
	}

	// 5. Authority & storage contracts (reject unknown/future values).
	srcContract := boundedstore.DataContract{
		StorageFormat:    boundedstore.StorageFormatV1,
		SQLiteFormat:     ins.SQLiteFormat,
		MinSQLiteFormat:  boundedstore.MinSQLiteFormat,
		AssetSchema:      boundedstore.AssetSchemaV1,
		ControlSchemas:   target.ControlSchemas,
		OwnerWorkSchema:  boundedstore.OwnerWorkSchemaV1,
		DerivedSchema:    boundedstore.CurrentDerivedSchema,
		DerivedLayout:    boundedstore.CurrentDerivedLayout,
		VectorSpace:      ins.ActiveVectorSpace,
		VectorDimensions: ins.ActiveVectorDimensions,
	}
	if ins.HasStoreCompat {
		if val, ok := ins.StoreCompat["storage_format"]; ok && val != "" {
			srcContract.StorageFormat = val
		}
		if val, ok := ins.StoreCompat["asset_schema"]; ok && val != "" {
			srcContract.AssetSchema = val
		}
		if val, ok := ins.StoreCompat["owner_work_schema"]; ok && val != "" {
			srcContract.OwnerWorkSchema = val
		}
		if val, ok := ins.StoreCompat["vector_capability"]; ok && val != "" {
			srcContract.VectorCapability = val
		}
		if val, ok := ins.StoreCompat["derived_schema"]; ok && val != "" {
			srcContract.DerivedSchema = val
		}
		if val, ok := ins.StoreCompat["derived_layout"]; ok && val != "" {
			parsed, err := strconv.Atoi(val)
			if err != nil || parsed < 1 {
				v.Action = ActionReject
				v.Message = fmt.Sprintf("资料库记录的派生布局代次无效：%q", val)
				return v
			}
			srcContract.DerivedLayout = parsed
		}
	}
	v.SourceContract = srcContract

	if srcContract.StorageFormat != target.StorageFormat || srcContract.AssetSchema != target.AssetSchema || srcContract.OwnerWorkSchema != target.OwnerWorkSchema {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库权威契约与当前程序不兼容（storage=%s, asset=%s, owner_work=%s）", srcContract.StorageFormat, srcContract.AssetSchema, srcContract.OwnerWorkSchema)
		return v
	}
	if ins.HasControl {
		knownControl := false
		for _, cs := range target.ControlSchemas {
			if ins.ControlState.Schema == cs {
				knownControl = true
				break
			}
		}
		if !knownControl {
			v.Action = ActionReject
			v.Message = fmt.Sprintf("不支持的权威控制状态版本 %q", ins.ControlState.Schema)
			return v
		}
	}

	// 6. Explicit empty-derived state (e.g. stripped ordinary backup or newly created empty DB).
	if ins.DerivedStateMode == boundedstore.DerivedStateEmpty {
		if ins.OrganizationCount > 0 || ins.VectorCount > 0 || ins.ActiveVectorSpace != "" {
			v.Action = ActionReject
			v.Message = "资料库标记为空派生状态但仍含派生或向量数据，结构不一致"
			return v
		}
		if ins.HasStoreCompat {
			if srcContract.DerivedSchema != target.DerivedSchema {
				v.Action = ActionReject
				v.Message = fmt.Sprintf("资料库派生语义契约（%s）与当前程序（%s）不兼容", srcContract.DerivedSchema, target.DerivedSchema)
				return v
			}
			if srcContract.DerivedLayout > target.DerivedLayout {
				v.Action = ActionReject
				v.Message = fmt.Sprintf("资料库派生布局代次（%d）高于当前程序支持上限（%d），请升级程序", srcContract.DerivedLayout, target.DerivedLayout)
				return v
			}
		}
		if ins.PendingFormatUpgrade || ins.SQLiteFormat < target.SQLiteFormat {
			v.Action = ActionUpgradeRequired
			v.Reasons = []string{ReasonFormatUpgrade}
			v.ChangesFormat = true
			v.RequiresPause = true
			v.Message = fmt.Sprintf("资料库物理格式需从 v%d 升级到 v%d", ins.SQLiteFormat, target.SQLiteFormat)
			return v
		}
		if ins.HasStoreCompat && srcContract.DerivedLayout < target.DerivedLayout {
			v.Action = ActionUpgradeRequired
			v.Reasons = []string{ReasonDerivedLayoutRebuild}
			v.RequiresPause = true
			v.Message = fmt.Sprintf("资料库派生布局代次需从 %d 升级到 %d", srcContract.DerivedLayout, target.DerivedLayout)
			return v
		}
		v.Action = ActionDirectOpen
		v.Message = "空派生资料库与当前版本直接兼容，可直接打开"
		return v
	}
	if ins.DerivedStateMode != boundedstore.DerivedStatePopulated {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("不支持的派生状态标记 %q", ins.DerivedStateMode)
		return v
	}

	// 7. Populated derived state checks.
	if target.VectorSpace == "" && (ins.ActiveVectorSpace != "" || ins.VectorCount > 0) {
		v.Action = ActionReject
		v.Message = "该资料库包含向量检索契约，不能以无向量的 basic 模式打开"
		return v
	}

	// Semantic schema (derived_schema) breaking changes are NOT silently treated as zero-AI layout rebuild.
	if srcContract.DerivedSchema != target.DerivedSchema {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库派生语义契约（%s）与当前程序（%s）不兼容，不能以纯布局重建替代", srcContract.DerivedSchema, target.DerivedSchema)
		return v
	}
	if srcContract.DerivedLayout > target.DerivedLayout {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库派生布局代次（%d）高于当前程序支持上限（%d），请升级程序", srcContract.DerivedLayout, target.DerivedLayout)
		return v
	}

	var reasons []string
	if ins.PendingFormatUpgrade || ins.SQLiteFormat < target.SQLiteFormat {
		reasons = append(reasons, ReasonFormatUpgrade)
		v.ChangesFormat = true
	}
	if srcContract.DerivedLayout < target.DerivedLayout {
		reasons = append(reasons, ReasonDerivedLayoutRebuild)
	}

	if target.VectorSpace != "" && ins.ActiveVectorSpace != "" && ins.ActiveVectorSpace == target.VectorSpace &&
		ins.ActiveVectorDimensions > 0 && target.VectorDimensions > 0 && ins.ActiveVectorDimensions != target.VectorDimensions {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库向量维度（%d）与当前目标维度（%d）不匹配", ins.ActiveVectorDimensions, target.VectorDimensions)
		return v
	}
	if target.VectorSpace != "" && ins.ActiveVectorSpace != "" && ins.ActiveVectorSpace != target.VectorSpace {
		if eq, ok := embedding.LookupEquivalence(ins.ActiveVectorSpace, target.VectorSpace); ok {
			if ins.ActiveVectorDimensions > 0 && ins.ActiveVectorDimensions != target.VectorDimensions {
				v.Action = ActionReject
				v.Message = fmt.Sprintf("资料库向量维度（%d）与声明等价空间维度（%d）冲突", ins.ActiveVectorDimensions, target.VectorDimensions)
				return v
			}
			if eq.Dimensions > 0 && eq.Dimensions != target.VectorDimensions {
				v.Action = ActionReject
				v.Message = fmt.Sprintf("等价空间声明维度（%d）与当前目标维度（%d）冲突", eq.Dimensions, target.VectorDimensions)
				return v
			}
			reasons = append(reasons, ReasonCompatibleSpaceRelabel)
		} else {
			// Incompatible vector space (even across different dimensions) -> explicit vector space rebuild!
			reasons = append(reasons, ReasonVectorSpaceRebuild)
			v.RebuildsVectors = true
		}
	}

	if len(reasons) == 0 {
		v.Action = ActionDirectOpen
		v.Message = "资料库与当前版本完全兼容，无需数据迁移"
		return v
	}

	v.Action = ActionUpgradeRequired
	v.Reasons = reasons
	v.RequiresPause = true
	// Post-switch write rollback is supported ONLY when format, derived schema/layout,
	// and all contracts are identical AND vector equivalence is explicitly bidirectional.
	if len(reasons) == 1 && reasons[0] == ReasonCompatibleSpaceRelabel &&
		embedding.BidirectionalCompatibleSpace(ins.ActiveVectorSpace, target.VectorSpace) {
		v.PostWriteRollbackSupported = true
	}
	v.Message = fmt.Sprintf("当前资料库需完成显式升级（%s）；原资料未修改", strings.Join(reasons, ", "))
	return v
}

// InspectAndAssess runs preflight composition verification, read-only deployment
// inspection, and pure compatibility assessment without writing any bytes to dataDir.
func InspectAndAssess(ctx context.Context, dataDir string, mode ProductSemantics, vectorBundleDir string, opts ...boundedstore.InspectOptions) (CompatibilityVerdict, composition.Verification, error) {
	manifest, err := currentManifest()
	if err != nil {
		return CompatibilityVerdict{}, composition.Verification{}, err
	}
	verification, err := verifyComposition(manifest, mode)
	if err != nil {
		return CompatibilityVerdict{}, composition.Verification{}, err
	}
	if mode == Collaborative && strings.TrimSpace(vectorBundleDir) != "" {
		absBundle, err := requireAbsolute("向量能力目录", vectorBundleDir)
		if err != nil {
			return CompatibilityVerdict{}, composition.Verification{}, err
		}
		if _, err := inspectProductionVector(absBundle, manifest); err != nil {
			return CompatibilityVerdict{}, composition.Verification{}, err
		}
	}
	targetContract, err := BuildDataContract(manifest, mode)
	if err != nil {
		return CompatibilityVerdict{}, composition.Verification{}, err
	}
	absData, err := requireAbsolute("数据目录", dataDir)
	if err != nil {
		return CompatibilityVerdict{}, composition.Verification{}, err
	}
	ins, err := boundedstore.InspectDeployment(ctx, absData, opts...)
	if err != nil {
		return CompatibilityVerdict{Inspection: ins, TargetContract: targetContract}, verification, err
	}
	verdict := AssessCompatibility(ins, targetContract)
	return verdict, verification, nil
}

// CurrentDataContract returns the compiled & manifest-verified DataContract for
// the embedded collaborative composition.
func CurrentDataContract(mode ProductSemantics) (boundedstore.DataContract, error) {
	manifest, err := currentManifest()
	if err != nil {
		return boundedstore.DataContract{}, err
	}
	return BuildDataContract(manifest, mode)
}

// AssessHandoffCompatibility checks whether a remote receiver with targetContract
// can safely accept a frozen deployment snapshot from sourceContract without
// incompatible vector rebuild or physical format downgrade.
func AssessHandoffCompatibility(sourceContract, targetContract boundedstore.DataContract) (needsRelabel bool, err error) {
	if sourceContract.StorageFormat != targetContract.StorageFormat ||
		sourceContract.AssetSchema != targetContract.AssetSchema ||
		sourceContract.OwnerWorkSchema != targetContract.OwnerWorkSchema ||
		sourceContract.DerivedSchema != targetContract.DerivedSchema {
		return false, errors.New("源体系与目的地数据契约不兼容")
	}
	if sourceContract.SQLiteFormat != targetContract.SQLiteFormat {
		if sourceContract.SQLiteFormat > targetContract.SQLiteFormat {
			return false, fmt.Errorf("目的地数据库格式（v%d）低于源体系（v%d），拒绝降级交接", targetContract.SQLiteFormat, sourceContract.SQLiteFormat)
		}
		return false, fmt.Errorf("源体系数据库格式（v%d）与目的地（v%d）不一致，请先完成源端或目标端格式统一后再交接", sourceContract.SQLiteFormat, targetContract.SQLiteFormat)
	}
	if sourceContract.DerivedLayout != targetContract.DerivedLayout {
		return false, fmt.Errorf("源体系派生布局（%d）与目的地（%d）不一致", sourceContract.DerivedLayout, targetContract.DerivedLayout)
	}
	if sourceContract.VectorSpace == targetContract.VectorSpace {
		return false, nil
	}
	if sourceContract.VectorSpace == "" || targetContract.VectorSpace == "" {
		return false, errors.New("源体系与目的地向量模式不兼容")
	}
	if embedding.CompatibleSpace(sourceContract.VectorSpace, targetContract.VectorSpace) {
		if sourceContract.VectorDimensions != targetContract.VectorDimensions {
			return false, errors.New("源体系与目的地向量维度不一致")
		}
		return true, nil
	}
	return false, errors.New("源体系与目的地向量空间不兼容，请先完成目标或源端版本统一")
}
