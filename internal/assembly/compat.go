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
	"github.com/HJSunDev/ownward/internal/resourcebudget"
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
	ReasonResumeMigration        = "resume_migration"
)

var (
	ErrUpgradeRequired   = errors.New("当前资料库需要运行 ownward migrate 显式升级后再打开")
	ErrIncompatibleStore = errors.New("当前资料库与本版本不兼容，未修改任何内容")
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

func BuildDataContract(manifest composition.Manifest, mode ProductSemantics) (boundedstore.DataContract, error) {
	sub, ok := component(manifest, "authority-substrate")
	if !ok {
		return boundedstore.DataContract{}, errors.New("组合清单缺少 authority-substrate 组件")
	}
	storageFmt := configString(sub.Config, "storage_format")
	assetSchema := configString(sub.Config, "asset_schema")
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
	if controlSchema != contract.ControlStateSchema {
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

func AssessCompatibility(ins boundedstore.DeploymentInspection, target boundedstore.DataContract) CompatibilityVerdict {
	v := CompatibilityVerdict{
		Inspection:     ins,
		TargetContract: target,
	}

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
			v.Message = "资料目录缺少有效存储指针，拒绝打开"
		}
		return v
	case boundedstore.DeploymentPendingRestore:
		v.Action = ActionReject
		v.Message = "备份恢复尚未完成，请使用同一备份继续恢复"
		return v
	}

	if ins.HasMigrationJournal {
		if !ins.StructureValid {
			v.Action = ActionReject
			v.Message = "资料库结构校验未通过：" + ins.StructureIssue
			return v
		}
		if ins.StoreID == ins.MigrationSourceID {
			v.Action = ActionUpgradeRequired
			v.Reasons = []string{ReasonResumeMigration}
			v.RequiresPause = true
			v.ChangesFormat = true
			v.Message = fmt.Sprintf("资料向 v2 迁移尚未完成（阶段：%s），请运行 ownward migrate 继续完成，或运行 ownward migrate --abort 安全回退", ins.MigrationPhase)
			return v
		}
	}

	if ins.SQLiteFormat < boundedstore.MinSQLiteFormat || ins.SQLiteFormat > boundedstore.CurrentSQLiteFormat {
		v.Action = ActionReject
		if ins.SQLiteFormat > boundedstore.CurrentSQLiteFormat {
			v.Message = fmt.Sprintf("资料库格式版本（%d）高于当前程序支持上限（%d），请升级到更新版本的 Ownward 打开；当前资料未修改", ins.SQLiteFormat, boundedstore.CurrentSQLiteFormat)
		} else {
			v.Message = fmt.Sprintf("不支持的资料库格式版本（%d）；当前资料未修改", ins.SQLiteFormat)
		}
		return v
	}

	if !ins.StructureValid {
		v.Action = ActionReject
		if ins.StructureIssue != "" {
			v.Message = "资料库结构校验未通过：" + ins.StructureIssue
		} else {
			v.Message = "资料库结构无效，拒绝打开"
		}
		return v
	}

	if ins.LegacyRetired {
		v.Action = ActionReject
		v.Message = informationcontrol.ErrInactive.Error()
		return v
	}
	if ins.LegacyFrozen {
		v.Action = ActionReject
		v.Message = "该资料库处于已冻结状态，拒绝直接可写打开；如需分叉为全新体系，请使用备份配合 `ownward restore --new-system-id`"
		return v
	}
	if ins.OwnerDraftCount > 0 {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库含 %d 份旧版未发布草稿；请先运行 `ownward export-drafts` 导出草稿，再运行 `ownward migrate --drop-drafts --draft-export <manifest>` 升级", ins.OwnerDraftCount)
		return v
	}

	srcContract := boundedstore.DataContract{
		StorageFormat:    boundedstore.StorageFormatV1,
		SQLiteFormat:     ins.SQLiteFormat,
		MinSQLiteFormat:  boundedstore.MinSQLiteFormat,
		AssetSchema:      boundedstore.AssetSchemaV1,
		ControlSchemas:   target.ControlSchemas,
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
		if val, ok := ins.StoreCompat["vector_capability"]; ok && val != "" {
			srcContract.VectorCapability = val
		}
		if val, ok := ins.StoreCompat["derived_schema"]; ok && val != "" {
			srcContract.DerivedSchema = val
		}
		if val, ok := ins.StoreCompat["derived_layout"]; ok {
			if val != "" {
				parsed, err := strconv.Atoi(val)
				if err != nil || parsed < 1 {
					v.Action = ActionReject
					v.Message = fmt.Sprintf("资料库记录的派生布局代次无效：%q", val)
					return v
				}
				srcContract.DerivedLayout = parsed
			}
		}
	}
	v.SourceContract = srcContract

	if srcContract.StorageFormat != target.StorageFormat || srcContract.AssetSchema != target.AssetSchema {
		v.Action = ActionReject
		v.Message = fmt.Sprintf("资料库权威契约与当前程序不兼容（storage=%s, asset=%s）", srcContract.StorageFormat, srcContract.AssetSchema)
		return v
	}
	if ins.SQLiteFormat >= 2 {
		if !ins.HasControl || ins.ControlState.InformationControl == nil || strings.TrimSpace(ins.ControlState.InformationControl.SystemID) == "" {
			v.Action = ActionReject
			v.Message = "资料库缺少唯一的权威控制头记录，拒绝打开或按新体系初始化"
			return v
		}
		if !ins.HasAccessHeader || ins.AccessSystemID != strings.TrimSpace(ins.ControlState.InformationControl.SystemID) {
			v.Action = ActionReject
			v.Message = "资料库权威控制头与访问控制头体系身份不一致，拒绝打开"
			return v
		}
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
			v.Message = fmt.Sprintf("资料库物理格式需从 v%d 升级到 v%d，请运行 ownward migrate", ins.SQLiteFormat, target.SQLiteFormat)
			return v
		}
		if ins.HasStoreCompat && srcContract.DerivedLayout < target.DerivedLayout {
			v.Action = ActionUpgradeRequired
			v.Reasons = []string{ReasonDerivedLayoutRebuild}
			v.RequiresPause = true
			v.Message = fmt.Sprintf("资料库派生布局代次需从 %d 升级到 %d，请运行 ownward rebuild", srcContract.DerivedLayout, target.DerivedLayout)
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

	if target.VectorSpace == "" && (ins.ActiveVectorSpace != "" || ins.VectorCount > 0) {
		v.Action = ActionReject
		v.Message = "该资料库包含向量检索契约，不能以无向量的 basic 模式打开"
		return v
	}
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
	if len(reasons) == 1 && reasons[0] == ReasonCompatibleSpaceRelabel &&
		embedding.BidirectionalCompatibleSpace(ins.ActiveVectorSpace, target.VectorSpace) {
		v.PostWriteRollbackSupported = true
	}
	if v.ChangesFormat {
		v.Message = fmt.Sprintf("当前资料库需运行 ownward migrate 完成格式升级（%s）；原资料未修改", strings.Join(reasons, ", "))
	} else {
		v.Message = fmt.Sprintf("当前资料库需运行 ownward rebuild 完成派生重建（%s）；原资料未修改", strings.Join(reasons, ", "))
	}
	return v
}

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

func CurrentDataContract(mode ProductSemantics) (boundedstore.DataContract, error) {
	manifest, err := currentManifest()
	if err != nil {
		return boundedstore.DataContract{}, err
	}
	return BuildDataContract(manifest, mode)
}

func ReadLocalIdentity(ctx context.Context, dataDir string) (contract.ControlState, error) {
	absData, err := requireAbsolute("数据目录", dataDir)
	if err != nil {
		return contract.ControlState{}, err
	}
	ins, err := boundedstore.InspectDeployment(ctx, absData)
	if err != nil {
		return contract.ControlState{}, err
	}
	if !ins.HasControl {
		return contract.ControlState{}, errors.New("资料目录尚未包含权威控制状态")
	}
	return ins.ControlState, nil
}

func ReadControlAt(dataDir string) (contract.ControlState, error) {
	return ReadLocalIdentity(context.Background(), dataDir)
}

type MigrateRequest struct {
	DataDir             string
	VectorBundleDir     string
	DropDrafts          bool
	DraftExportManifest string
}

func Migrate(ctx context.Context, req MigrateRequest) (boundedstore.MigrateResult, error) {
	manifest, err := currentManifest()
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	if _, err := verifyComposition(manifest, Collaborative); err != nil {
		return boundedstore.MigrateResult{}, err
	}
	absBundle, err := requireAbsolute("向量能力目录", req.VectorBundleDir)
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	if _, err := inspectProductionVector(absBundle, manifest); err != nil {
		return boundedstore.MigrateResult{}, err
	}
	targetContract, err := BuildDataContract(manifest, Collaborative)
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	initial, err := authorityInitial(manifest)
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return boundedstore.MigrateResult{}, err
	}
	return boundedstore.MigrateDeployment(ctx, absData, boundedstore.MigrateOptions{
		Budget:                budget,
		DataContract:          targetContract,
		InitialControl:        initial,
		DropDrafts:            req.DropDrafts,
		DraftExportManifest:   req.DraftExportManifest,
		CompatibleVectorSpace: embedding.CompatibleSpace,
	})
}

func AbortMigration(ctx context.Context, dataDir string) error {
	absData, err := requireAbsolute("数据目录", dataDir)
	if err != nil {
		return err
	}
	return boundedstore.AbortMigration(ctx, absData)
}

func ExportDrafts(ctx context.Context, dataDir, archivePath, outputDir string) (boundedstore.DraftExportManifest, error) {
	absOut, err := requireAbsolute("导出目录", outputDir)
	if err != nil {
		return boundedstore.DraftExportManifest{}, err
	}
	if strings.TrimSpace(archivePath) != "" {
		absArchive, err := requireAbsolute("备份文件", archivePath)
		if err != nil {
			return boundedstore.DraftExportManifest{}, err
		}
		return boundedstore.ExportDraftsFromArchive(ctx, absArchive, absOut)
	}
	absData, err := requireAbsolute("数据目录", dataDir)
	if err != nil {
		return boundedstore.DraftExportManifest{}, err
	}
	return boundedstore.ExportDraftsFromDeployment(ctx, absData, absOut)
}
