package assembly

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

// LiveServiceStatus captures the live running service state probed over local IPC.
type LiveServiceStatus struct {
	Alive               bool   `json:"alive"`
	Managed             bool   `json:"managed"`
	ManagedRoot         string `json:"managed_root,omitempty"`
	ServiceIdentity     string `json:"service_identity,omitempty"`
	CompositionIdentity string `json:"composition_identity,omitempty"`
	UpgradeProtocol     string `json:"upgrade_protocol,omitempty"`
	Admitting           bool   `json:"admitting"`
	Probing             bool   `json:"probing,omitempty"`
	PID                 int    `json:"pid,omitempty"`
	Executable          string `json:"executable,omitempty"`
}

// LiveServiceClient decouples the assembly upgrade orchestrator from cmd/ownward
// HTTP/OS-process/shortcut implementations while enabling deterministic unit
// and fault-injection testing.
type LiveServiceClient interface {
	ProbeStatus(ctx context.Context) (LiveServiceStatus, error)
	InspectLive(ctx context.Context) (boundedstore.DeploymentInspection, bool, error)
	AcquireServiceLock(ctx context.Context) (io.Closer, error)
	StopUnmanaged(ctx context.Context) error
	StartSession(ctx context.Context, req boundedstore.UpgradeJournal) (boundedstore.UpgradeSessionInfo, error)
	ResumeSession(sessionID, fenceToken string)
	WatchSession(ctx context.Context, sessionID string) (revoked bool, err error)
	AdvanceProgress(ctx context.Context, sessionID, fenceToken, nextPhase, copyState string) error
	ManifestPage(ctx context.Context, cursor string, limit int) ([]boundedstore.ManifestDiffItem, string, uint64, error)
	ReadEmbeddingInput(ctx context.Context, assetID string, revision uint64) (boundedstore.EmbeddingInput, error)
	StartProbingService(ctx context.Context, executable string) (serviceIdentity string, probePID int, err error)
	StopProbingService(ctx context.Context) error
	AdmitLive(ctx context.Context, opID, targetStoreID, serviceIdentity string) (boundedstore.AdmitResult, error)
	CommitLive(ctx context.Context) (boundedstore.AdmitResult, error)
	MarkEntryUpdatedLive(ctx context.Context, opID string) (boundedstore.AdmitResult, error)
	SyncActivationLive(ctx context.Context, opID string, act boundedstore.UpgradeActivation, entryState string) (boundedstore.AdmitResult, error)
	UpdateEntrypoints(ctx context.Context, journal *boundedstore.UpgradeJournal) error
	RestoreEntrypoints(ctx context.Context, journal boundedstore.UpgradeJournal) error
	RestartOldService(ctx context.Context, oldExecutable string) error
}

type UpgradeProgressEvent struct {
	Phase   string `json:"phase"`
	Message string `json:"message"`
}

type UpgradeRequest struct {
	DataDir                    string
	ProductSemantics           ProductSemantics
	VectorBundleDir            string
	KeepRollback               bool
	ExpectedSystemID           string
	RequireInitializedIdentity bool
	Activation                 boundedstore.UpgradeActivation
	Live                       LiveServiceClient
	OnProgress                 func(UpgradeProgressEvent)
	// Test-only hooks for deterministic fault injection at exact state boundaries.
	FaultHook func(phase string) error
	// Optional overrides for unit testing without sealed production vector bundles.
	Manifest *composition.Manifest
	Vector   contract.VectorCapability
}

type UpgradeResult struct {
	Status              string                       `json:"status"` // "ready" | "activated" | "committed" | "rolled_back" | "cancelled"
	Phase               string                       `json:"phase"`
	OperationID         string                       `json:"operation_id,omitempty"`
	SystemID            string                       `json:"system_id,omitempty"`
	Mode                string                       `json:"mode,omitempty"`
	Reasons             []string                     `json:"reasons,omitempty"`
	Finalized           bool                         `json:"finalized"`
	RollbackAvailable   bool                         `json:"rollback_available"`
	PostWriteRollback   bool                         `json:"post_write_rollback_supported"`
	RollbackSourceState string                       `json:"rollback_source_state,omitempty"`
	EntryState          string                       `json:"entry_state,omitempty"`
	Message             string                       `json:"message"`
	Verdict             *CompatibilityVerdict        `json:"verdict,omitempty"`
	Journal             *boundedstore.UpgradeJournal `json:"journal,omitempty"`
	Admit               *boundedstore.AdmitResult    `json:"admit,omitempty"`
}

type UpgradeStatusReport struct {
	HasJournal        bool                              `json:"has_journal"`
	Journal           *boundedstore.UpgradeJournal      `json:"journal,omitempty"`
	HasHandover       bool                              `json:"has_handover,omitempty"`
	Handover          *boundedstore.HandoverJournal     `json:"handover,omitempty"`
	Inspection        boundedstore.DeploymentInspection `json:"inspection"`
	LiveService       LiveServiceStatus                 `json:"live_service"`
	RetainedCopyBytes int64                             `json:"retained_copy_bytes"`
}

func controlSystemID(state contract.ControlState) string {
	if state.InformationControl == nil {
		return ""
	}
	return strings.TrimSpace(state.InformationControl.SystemID)
}

func verifySystemIdentity(req UpgradeRequest, actualSystemID string) error {
	actual := strings.TrimSpace(actualSystemID)
	expected := strings.TrimSpace(req.ExpectedSystemID)
	if expected != "" && actual != expected {
		return errors.New("已选择的资料身份与日常入口绑定不一致；当前资料与入口未更改")
	}
	if req.RequireInitializedIdentity && actual == "" {
		return errors.New("资料尚未完成首次启用，未修改当前入口")
	}
	return nil
}

func stampDesktopStateSystemID(raw json.RawMessage, systemID string) json.RawMessage {
	systemID = strings.TrimSpace(systemID)
	if systemID == "" || len(raw) == 0 {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	binding, ok := doc["binding"].(map[string]any)
	if !ok || binding == nil {
		return raw
	}
	if cur, _ := binding["system"].(string); strings.TrimSpace(cur) != "" {
		return raw
	}
	binding["system"] = systemID
	b, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return json.RawMessage(b)
}

func desktopStateSystemID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var doc struct {
		Binding *struct {
			System string `json:"system"`
		} `json:"binding"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Binding == nil {
		return ""
	}
	return strings.TrimSpace(doc.Binding.System)
}

// resolveOldExecutableOrFail captures the authentic running executable BEFORE
// stopping any unmanaged old service, always preferring the live process image
// over stale desktop metadata, and failing closed BEFORE StopUnmanaged when
// the running executable cannot be verified.
func resolveOldExecutableOrFail(act *boundedstore.UpgradeActivation, liveStatus LiveServiceStatus) error {
	if liveStatus.Alive && !liveStatus.Probing {
		act.WasServiceRunning = true
		if !liveStatus.Managed && act.Kind != "managed_service" {
			if strings.TrimSpace(liveStatus.Executable) != "" {
				act.OldExecutable = strings.TrimSpace(liveStatus.Executable)
			} else if liveStatus.PID > 0 {
				return errors.New("无法确认当前运行中旧版本服务的可执行文件路径，为确保失败时可自动恢复旧服务，已中止停服并保持原服务运行；请先手动停止该服务后再执行升级")
			}
			if strings.TrimSpace(act.OldExecutable) == "" {
				return errors.New("无法确认当前运行中旧版本服务的可执行文件路径，为确保失败时可自动恢复旧服务，已中止停服并保持原服务运行；请先手动停止该服务后再执行升级")
			}
		}
		return nil
	}
	if strings.TrimSpace(act.OldExecutable) == "" && strings.TrimSpace(liveStatus.Executable) != "" {
		act.OldExecutable = strings.TrimSpace(liveStatus.Executable)
	}
	return nil
}

func upgradeHexID() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (r UpgradeRequest) emit(phase, msg string) {
	if r.OnProgress != nil {
		r.OnProgress(UpgradeProgressEvent{Phase: phase, Message: msg})
	}
}

func (r UpgradeRequest) inject(phase string) error {
	if r.FaultHook != nil {
		return r.FaultHook(phase)
	}
	return nil
}

func (r UpgradeRequest) loadManifestAndContract() (composition.Manifest, composition.Verification, boundedstore.DataContract, contract.ControlState, error) {
	var manifest composition.Manifest
	var err error
	if r.Manifest != nil {
		manifest = *r.Manifest
	} else {
		manifest, err = currentManifest()
		if err != nil {
			return composition.Manifest{}, composition.Verification{}, boundedstore.DataContract{}, contract.ControlState{}, err
		}
	}
	mode := r.ProductSemantics
	if mode == "" {
		mode = Collaborative
	}
	verification, err := verifyComposition(manifest, mode)
	if err != nil {
		return composition.Manifest{}, composition.Verification{}, boundedstore.DataContract{}, contract.ControlState{}, err
	}
	dc, err := BuildDataContract(manifest, mode)
	if err != nil {
		return composition.Manifest{}, composition.Verification{}, boundedstore.DataContract{}, contract.ControlState{}, err
	}
	initial, err := authorityInitial(manifest)
	if err != nil {
		return composition.Manifest{}, composition.Verification{}, boundedstore.DataContract{}, contract.ControlState{}, err
	}
	return manifest, verification, dc, initial, nil
}

func (r UpgradeRequest) openVector(manifest composition.Manifest) (contract.VectorCapability, func(), error) {
	if r.Vector != nil {
		return r.Vector, func() {}, nil
	}
	mode := r.ProductSemantics
	if mode == "" {
		mode = Collaborative
	}
	if mode == Basic {
		return nil, func() {}, nil
	}
	v, err := openProductionVector(r.VectorBundleDir, manifest)
	if err != nil {
		return nil, func() {}, err
	}
	return v, func() { _ = v.Close() }, nil
}

func acquireUpgradeLock(ctx context.Context, root string) (io.Closer, error) {
	lockPath := filepath.Join(filepath.Clean(root), "runtime", "upgrade.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	return boundedstore.LockDirectory(lockPath)
}

func acquireAssetsLockWait(ctx context.Context, root string, timeout time.Duration) (io.Closer, error) {
	lockPath := filepath.Join(filepath.Clean(root), "assets", ".ownward.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		l, err := boundedstore.LockDirectory(lockPath)
		if err == nil {
			return l, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("等待释放资料库写锁超时: %w", err)
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// PlanUpgrade performs a strictly read-only compatibility & impact evaluation
// without modifying any files in DataDir.
func PlanUpgrade(ctx context.Context, req UpgradeRequest) (CompatibilityVerdict, LiveServiceStatus, error) {
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return CompatibilityVerdict{}, LiveServiceStatus{}, err
	}
	manifest, _, targetContract, _, err := req.loadManifestAndContract()
	if err != nil {
		return CompatibilityVerdict{}, LiveServiceStatus{}, err
	}
	if req.ProductSemantics == Collaborative && req.Vector == nil && strings.TrimSpace(req.VectorBundleDir) != "" {
		absBundle, err := requireAbsolute("向量能力目录", req.VectorBundleDir)
		if err != nil {
			return CompatibilityVerdict{}, LiveServiceStatus{}, err
		}
		if _, err := inspectProductionVector(absBundle, manifest); err != nil {
			return CompatibilityVerdict{}, LiveServiceStatus{}, err
		}
	}
	var liveStatus LiveServiceStatus
	var inspectOpts boundedstore.InspectOptions
	if req.Live != nil {
		var probeErr error
		liveStatus, probeErr = req.Live.ProbeStatus(ctx)
		if probeErr != nil {
			return CompatibilityVerdict{}, LiveServiceStatus{}, probeErr
		}
		inspectOpts.LiveInspect = func(c context.Context, _ string) (boundedstore.DeploymentInspection, bool, error) {
			return req.Live.InspectLive(c)
		}
	}
	ins, err := boundedstore.InspectDeployment(ctx, absData, inspectOpts)
	if err != nil {
		return CompatibilityVerdict{Inspection: ins, TargetContract: targetContract}, liveStatus, err
	}
	verdict := AssessCompatibility(ins, targetContract)
	return verdict, liveStatus, nil
}

// StatusUpgrade returns the exact durable state of upgrade.json and retained
// copy disk usage without mutating any state.
func StatusUpgrade(ctx context.Context, dataDir string, live LiveServiceClient) (UpgradeStatusReport, error) {
	absData, err := requireAbsolute("数据目录", dataDir)
	if err != nil {
		return UpgradeStatusReport{}, err
	}
	report := UpgradeStatusReport{}
	var inspectOpts boundedstore.InspectOptions
	if live != nil {
		var probeErr error
		report.LiveService, probeErr = live.ProbeStatus(ctx)
		if probeErr != nil {
			return report, probeErr
		}
		inspectOpts.LiveInspect = func(c context.Context, _ string) (boundedstore.DeploymentInspection, bool, error) {
			return live.InspectLive(c)
		}
	}
	ins, err := boundedstore.InspectDeployment(ctx, absData, inspectOpts)
	if err != nil && !errors.Is(err, boundedstore.ErrNeedsExclusiveRecovery) {
		return report, err
	}
	report.Inspection = ins
	if j, jErr := boundedstore.ReadUpgradeJournal(absData); jErr == nil {
		report.HasJournal = true
		report.Journal = &j
		for _, c := range j.Copies {
			if c.ID == ins.StoreID || c.State == boundedstore.CopyStateDeleted {
				continue
			}
			for _, dirID := range []string{c.ID, c.ReclaimID} {
				if dirID == "" {
					continue
				}
				_ = filepath.WalkDir(filepath.Join(absData, "stores", dirID), func(p string, d os.DirEntry, e error) error {
					if e == nil && !d.IsDir() {
						if info, iErr := d.Info(); iErr == nil {
							report.RetainedCopyBytes += info.Size()
						}
					}
					return nil
				})
			}
		}
	}
	if h, hErr := boundedstore.ReadHandoverJournal(absData); hErr == nil {
		report.HasHandover = true
		report.Handover = &h
	}
	return report, nil
}

// ExecuteUpgrade runs or resumes the unified durable upgrade state machine
// (Regime A exclusive_legacy or Regime B collaborative_online) strictly
// following the global lock DAG L1 < L2 < L3 < L4.
func ExecuteUpgrade(ctx context.Context, req UpgradeRequest) (UpgradeResult, error) {
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return UpgradeResult{}, err
	}
	req.DataDir = absData
	manifest, verification, targetContract, initial, err := req.loadManifestAndContract()
	if err != nil {
		return UpgradeResult{}, err
	}
	if req.Activation.Kind == "" {
		req.Activation.Kind = "cli"
	}

	// Acquire L1: runtime/upgrade.lock (outermost).
	l1, err := acquireUpgradeLock(ctx, absData)
	if err != nil {
		return UpgradeResult{}, fmt.Errorf("另一升级操作正在进行: %w", err)
	}
	defer l1.Close()

	var liveStatus LiveServiceStatus
	if req.Live != nil {
		var probeErr error
		liveStatus, probeErr = req.Live.ProbeStatus(ctx)
		if probeErr != nil {
			return UpgradeResult{}, probeErr
		}
	}

	// Check existing durable upgrade.json first (resumption / recovery).
	if existing, jErr := boundedstore.ReadUpgradeJournal(absData); jErr == nil {
		if existing.Activation.Kind == "managed_service" && req.Activation.Kind != "managed_service" {
			return UpgradeResult{}, fmt.Errorf("此资料库存在未完成的系统托管服务升级（操作 %s，阶段 %s），请使用 ownward service-install --data-dir %s --upgrade 续接，或使用 --cancel / --rollback 处理", existing.ID, existing.Phase, existing.Activation.ServiceRoot)
		}
		return resumeUpgrade(ctx, req, existing, manifest, targetContract, initial, liveStatus)
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return UpgradeResult{}, fmt.Errorf("升级日志损坏: %w", jErr)
	}

	// Check existing durable runtime/handover.json: reconcile forward first if target
	// already admitted (R10-2); otherwise finish any already-entered rollback/restoring_service cleanly!
	var heldL2 io.Closer
	defer func() {
		if heldL2 != nil {
			_ = heldL2.Close()
		}
	}()
	if existingHandover, hErr := boundedstore.ReadHandoverJournal(absData); hErr == nil {
		if existingHandover.Activation.Kind == "managed_service" && req.Activation.Kind != "managed_service" {
			return UpgradeResult{}, fmt.Errorf("此资料库存在未完成的系统托管服务兼容切换（阶段 %s），请使用 ownward service-install --data-dir %s --upgrade 续接，或使用 --rollback 回退", existingHandover.Phase, existingHandover.Activation.ServiceRoot)
		}
		if existingHandover.Phase == boundedstore.UpgradePhaseAdmitting ||
			existingHandover.Phase == boundedstore.UpgradePhaseRollingBack ||
			existingHandover.Phase == boundedstore.UpgradePhaseRestoringService {
			if req.Live != nil {
				heldL2, err = req.Live.AcquireServiceLock(ctx)
				if err != nil {
					return UpgradeResult{}, err
				}
			}
			if existingHandover.Phase != boundedstore.UpgradePhaseRestoringService {
				if fwdRes, handled, fwdErr := tryReconcileHandoverForward(ctx, req, existingHandover, nil); handled || fwdErr != nil {
					return fwdRes, fwdErr
				}
			}
			if existingHandover.Phase == boundedstore.UpgradePhaseRollingBack || existingHandover.Phase == boundedstore.UpgradePhaseRestoringService {
				if err := completeHandoverRollback(ctx, req, existingHandover); err != nil {
					return UpgradeResult{}, err
				}
				return UpgradeResult{
					Status:    "rolled_back",
					Phase:     "rolled_back",
					Finalized: true,
					Message:   "已续完中断的兼容切换回退，原版本资料、入口与服务已恢复",
				}, nil
			}
		}
	} else if !errors.Is(hErr, os.ErrNotExist) {
		return UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
	}

	// Fresh upgrade planning.
	var inspectOpts boundedstore.InspectOptions
	if req.Live != nil {
		inspectOpts.LiveInspect = func(c context.Context, _ string) (boundedstore.DeploymentInspection, bool, error) {
			return req.Live.InspectLive(c)
		}
	}
	ins, iErr := boundedstore.InspectDeployment(ctx, absData, inspectOpts)
	needsExclusiveRecovery := errors.Is(iErr, boundedstore.ErrNeedsExclusiveRecovery)
	if iErr != nil && !needsExclusiveRecovery {
		return UpgradeResult{}, iErr
	}

	if liveStatus.Alive && liveStatus.Managed && req.Activation.Kind != "managed_service" {
		return UpgradeResult{}, errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --upgrade 办理升级")
	}

	// If WAL needs exclusive recovery (SQLITE_READONLY_RECOVERY), inspect under exclusive L2+L3
	// via isolated Regime A copy without mutating source!
	if !needsExclusiveRecovery {
		verdict := AssessCompatibility(ins, targetContract)
		switch verdict.Action {
		case ActionReject:
			return UpgradeResult{}, &CompatibilityError{Err: ErrIncompatibleStore, Verdict: verdict}
		case ActionFresh:
			insSysID := controlSystemID(ins.ControlState)
			if idErr := verifySystemIdentity(req, insSysID); idErr != nil {
				return UpgradeResult{}, idErr
			}
			return UpgradeResult{Status: "ready", Phase: "direct", SystemID: insSysID, Finalized: true, Message: verdict.Message, Verdict: &verdict}, nil
		case ActionDirectOpen:
			return executeDirectHandover(ctx, req, verdict, verification, liveStatus, heldL2)
		case ActionUpgradeRequired:
			if heldL2 != nil {
				_ = heldL2.Close()
				heldL2 = nil
			}
			return startNewUpgrade(ctx, req, verdict, manifest, targetContract, initial, liveStatus)
		}
	}

	if heldL2 != nil {
		_ = heldL2.Close()
		heldL2 = nil
	}
	// Exclusive recovery path: stop unmanaged service if any, copy under isolated Regime A to inspect/upgrade.
	verdict := CompatibilityVerdict{
		Action:         ActionUpgradeRequired,
		Reasons:        []string{ReasonFormatUpgrade},
		Inspection:     ins,
		TargetContract: targetContract,
		RequiresPause:  true,
		ChangesFormat:  true,
		Message:        "检测到未恢复日志，将在独占隔离副本中由 SQLite 原生恢复并完成升级",
	}
	return startNewUpgrade(ctx, req, verdict, manifest, targetContract, initial, liveStatus)
}

// adoptDesktopInstallHandover transitions a non-desktop HandoverJournal (such as
// a CLI compatible handover interrupted at probing/admitting) into a full
// desktop_install commit boundary, adopting Kind, DesktopStatePath, Old/New
// desktop state snapshots, and resetting EntryUpdated=false so UpdateEntrypoints
// ALWAYS runs and is durably tracked BEFORE /admit (R17-3).
func adoptDesktopInstallHandover(req UpgradeRequest, h *boundedstore.HandoverJournal, resolvedSystemID string) bool {
	if req.Activation.Kind == "desktop_install" && len(req.Activation.NewDesktopState) > 0 &&
		(h.Activation.Kind != "desktop_install" || len(h.Activation.NewDesktopState) == 0) {
		h.Activation.Kind = "desktop_install"
		if h.Activation.NewExecutable == "" {
			h.Activation.NewExecutable = req.Activation.NewExecutable
		}
		if h.Activation.DesktopStatePath == "" {
			h.Activation.DesktopStatePath = req.Activation.DesktopStatePath
		}
		if len(h.Activation.OldDesktopState) == 0 {
			h.Activation.OldDesktopState = append(json.RawMessage(nil), req.Activation.OldDesktopState...)
		}
		h.Activation.NewDesktopState = stampDesktopStateSystemID(req.Activation.NewDesktopState, resolvedSystemID)
		if len(h.Activation.PreexistingDesktopEntries) == 0 && len(req.Activation.PreexistingDesktopEntries) > 0 {
			h.Activation.PreexistingDesktopEntries = append([]string(nil), req.Activation.PreexistingDesktopEntries...)
		}
		if len(h.Activation.PreexistingDesktopBackups) == 0 && len(req.Activation.PreexistingDesktopBackups) > 0 {
			copied := make(map[string][]byte, len(req.Activation.PreexistingDesktopBackups))
			for k, v := range req.Activation.PreexistingDesktopBackups {
				copied[k] = append([]byte(nil), v...)
			}
			h.Activation.PreexistingDesktopBackups = copied
		}
		h.EntryUpdated = false
		if h.Phase == "entry_updated" {
			h.Phase = "probing"
		}
		return true
	}
	if resolvedSystemID != "" && len(h.Activation.NewDesktopState) > 0 {
		updated := stampDesktopStateSystemID(h.Activation.NewDesktopState, resolvedSystemID)
		if !bytes.Equal(updated, h.Activation.NewDesktopState) {
			h.Activation.NewDesktopState = updated
			return true
		}
	}
	return false
}

func executeDirectHandover(ctx context.Context, req UpgradeRequest, verdict CompatibilityVerdict, verification composition.Verification, liveStatus LiveServiceStatus, heldL2 io.Closer) (UpgradeResult, error) {
	req.emit("plan", "资料库与当前版本完全兼容，无需数据迁移")
	existingHandover, hErr := boundedstore.ReadHandoverJournal(req.DataDir)
	hasHandover := hErr == nil
	if hErr != nil && !errors.Is(hErr, os.ErrNotExist) {
		return UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
	}

	insSysID := controlSystemID(verdict.Inspection.ControlState)
	if !liveStatus.Alive && !hasHandover && req.Activation.Kind != "managed_service" {
		if idErr := verifySystemIdentity(req, insSysID); idErr != nil {
			return UpgradeResult{}, idErr
		}
		return UpgradeResult{
			Status:    "ready",
			Phase:     "direct",
			SystemID:  insSysID,
			Finalized: true,
			Message:   "资料库与当前版本直接兼容，无需迁移",
			Verdict:   &verdict,
		}, nil
	}
	if liveStatus.Alive && !liveStatus.Probing && liveStatus.CompositionIdentity == verification.Composition && liveStatus.Admitting && !hasHandover {
		if idErr := verifySystemIdentity(req, insSysID); idErr != nil {
			return UpgradeResult{}, idErr
		}
		return UpgradeResult{
			Status:    "ready",
			Phase:     "direct",
			SystemID:  insSysID,
			Finalized: true,
			Message:   "当前运行服务已是目标版本且兼容就绪",
			Verdict:   &verdict,
		}, nil
	}
	if liveStatus.Managed && req.Activation.Kind != "managed_service" {
		return UpgradeResult{}, errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --upgrade 完成版本切换")
	}
	if req.Live == nil {
		return UpgradeResult{}, errors.New("后台运行着另一版本的本地服务，请先停止旧服务或经正式入口切换")
	}

	if heldL2 == nil {
		l2, err := req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
	}

	// Re-probe under L2 to observe any surviving probing service or live change.
	var err error
	liveStatus, err = req.Live.ProbeStatus(ctx)
	if err != nil {
		return UpgradeResult{}, err
	}

	// Build or preserve durable HandoverJournal BEFORE stopping any service or touching the store
	// so retries and rollbacks ALWAYS keep the exact original executable, entrypoint config,
	// and running state. The authoritative quiescent BaselineBusinessWriteSeq and source
	// admission snapshot are finalized under L3 AFTER the old writer has fully drained (R10-1)!
	var h boundedstore.HandoverJournal
	if hasHandover {
		h = existingHandover
		if idErr := verifySystemIdentity(req, insSysID); idErr != nil {
			return UpgradeResult{}, idErr
		}
		changed := false
		if h.Activation.NewExecutable == "" && req.Activation.NewExecutable != "" {
			h.Activation.NewExecutable = req.Activation.NewExecutable
			changed = true
		}
		if adoptDesktopInstallHandover(req, &h, insSysID) {
			changed = true
		}
		if changed {
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, err
			}
		}
	} else {
		insSnap := verdict.Inspection
		if liveIns, ok, lErr := req.Live.InspectLive(ctx); lErr == nil && ok {
			insSnap = liveIns
		}
		act := req.Activation
		if err := resolveOldExecutableOrFail(&act, liveStatus); err != nil {
			return UpgradeResult{}, err
		}
		h = boundedstore.HandoverJournal{
			Schema:                 boundedstore.HandoverJournalSchema,
			SourceComposition:      insSnap.ControlState.ActiveComposition,
			SourceKernelGeneration: insSnap.ControlState.ActiveKernelGeneration,
			SourceHasStoreCompat:   insSnap.HasStoreCompat,
			SourceStoreCompat:      insSnap.StoreCompat,
			TargetComposition:      verification.Composition,
			StoreID:                insSnap.StoreID,
			Phase:                  "switching",
			Activation:             act,
			CreatedAt:              time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, err
		}
	}

	rollbackHandover := func(cause error) error {
		if rbErr := completeHandoverRollback(ctx, req, h); rbErr != nil {
			return fmt.Errorf("%w（自动回退未完整收口，切换日志已保留供重试：%v）", cause, rbErr)
		}
		return cause
	}

	// Step 1: If a target service from a prior interrupted attempt ALREADY admitted, or is
	// still alive in probing mode, reconcile forward cleanly (never deadlocking on L3!).
	if hasHandover && liveStatus.Alive && !liveStatus.Probing && liveStatus.Admitting && liveStatus.CompositionIdentity == verification.Composition {
		if fwdRes, handled, fwdErr := tryReconcileHandoverForward(ctx, req, h, &verdict); handled || fwdErr != nil {
			return fwdRes, fwdErr
		}
	}
	if liveStatus.Alive && liveStatus.Probing && liveStatus.CompositionIdentity == verification.Composition && liveStatus.ServiceIdentity != "" {
		req.emit("activating", "检测到上次未收口的新版本探测服务，正在向前续接开放业务…")
		h.StoreTouched = true
		h.Activation.ServiceIdentity = liveStatus.ServiceIdentity
		if !h.EntryUpdated && h.Phase != "entry_updated" && (h.Activation.Kind == "desktop_install" || h.Activation.Kind == "managed_service") {
			// Durably mark EntryDirty BEFORE invoking UpdateEntrypoints so partial shortcut/config writes are ALWAYS restored on failure!
			h.EntryDirty = true
			h.Phase = "entry_updating"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, rollbackHandover(err)
			}
			dummy := boundedstore.UpgradeJournal{Activation: h.Activation}
			if uErr := req.Live.UpdateEntrypoints(ctx, &dummy); uErr != nil {
				h.Activation = dummy.Activation
				_ = boundedstore.WriteHandoverJournal(req.DataDir, h)
				return UpgradeResult{}, rollbackHandover(uErr)
			}
			h.Activation = dummy.Activation
			h.EntryUpdated = true
			h.Phase = "entry_updated"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, rollbackHandover(err)
			}
		}
		h.Phase = boundedstore.UpgradePhaseAdmitting
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, rollbackHandover(err)
		}
		if _, aErr := req.Live.AdmitLive(ctx, "", verdict.Inspection.StoreID, liveStatus.ServiceIdentity); aErr == nil {
			if remErr := boundedstore.RemoveHandoverJournal(req.DataDir); remErr != nil {
				return UpgradeResult{}, remErr
			}
			return UpgradeResult{
				Status:    "ready",
				Phase:     "direct_switched",
				Finalized: true,
				Message:   "已向前续接完成兼容版本平滑切换（零数据迁移）",
				Verdict:   &verdict,
			}, nil
		} else {
			if fwdRes, handled, fwdErr := tryReconcileHandoverForward(ctx, req, h, &verdict); handled || fwdErr != nil {
				return fwdRes, fwdErr
			}
			return UpgradeResult{}, fmt.Errorf("兼容切换开放业务失败（探测服务与切换日志已保留供重试或回退）: %w", aErr)
		}
	} else if liveStatus.Alive && liveStatus.Probing {
		if err := req.Live.StopProbingService(ctx); err != nil {
			return UpgradeResult{}, fmt.Errorf("停止旧探测服务失败: %w", err)
		}
	}

	// Step 2: Stop any remaining old service (unmanaged OR managed) strictly AFTER
	// handover.json has durably recorded OldExecutable/WasServiceRunning/OldServiceConfig (R12-2).
	if h.Activation.Kind == "managed_service" || !liveStatus.Managed {
		req.emit("switching", "正在平滑停止旧版本本地服务…")
		if err := req.Live.StopUnmanaged(ctx); err != nil {
			if h.Activation.Kind != "managed_service" {
				probeCtx, cancelProbe := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				stAfter, pErr := req.Live.ProbeStatus(probeCtx)
				cancelProbe()
				if pErr == nil && stAfter.Alive && !stAfter.Probing && stAfter.Admitting &&
					!h.StoreTouched && !h.EntryDirty &&
					(stAfter.CompositionIdentity == "" || h.SourceComposition == "" || stAfter.CompositionIdentity == h.SourceComposition) {
					_ = boundedstore.RemoveHandoverJournal(req.DataDir)
					return UpgradeResult{}, err
				}
			}
			return UpgradeResult{}, rollbackHandover(err)
		}
	}

	// Step 3: Acquire L3 FIRST, capture the TRUE quiescent post-stop source baseline &
	// admission identity BEFORE target opens SQLite (R10-1!), then verify real open with
	// target binary (with PauseMaintenance+DeferForgetCompletion so verification never
	// mutates business_write_seq or finalizes pending forgets), clear any stale handover
	// admission marker, and RELEASE L3 before starting probe!
	l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, rollbackHandover(err)
	}
	if !h.StoreTouched {
		quiescentIns, qErr := boundedstore.InspectDeployment(ctx, req.DataDir, boundedstore.InspectOptions{LockHeld: true})
		if qErr != nil {
			_ = l3.Close()
			return UpgradeResult{}, rollbackHandover(qErr)
		}
		if quiescentIns.StoreID != "" {
			h.StoreID = quiescentIns.StoreID
		}
		if quiescentIns.ControlState.ActiveComposition != "" {
			h.SourceComposition = quiescentIns.ControlState.ActiveComposition
		}
		if quiescentIns.ControlState.ActiveKernelGeneration != "" {
			h.SourceKernelGeneration = quiescentIns.ControlState.ActiveKernelGeneration
		}
		h.SourceHasStoreCompat = quiescentIns.HasStoreCompat
		h.SourceStoreCompat = quiescentIns.StoreCompat
		h.HasBaselineBusinessSeq = true
		if quiescentIns.Stamp.HasWriteSeq {
			h.BaselineBusinessWriteSeq = quiescentIns.Stamp.BusinessWriteSeq
		} else {
			h.BaselineBusinessWriteSeq = 0
		}
		h.StoreTouched = true
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			_ = l3.Close()
			return UpgradeResult{}, rollbackHandover(err)
		}
	}
	r, openErr := openBoundedInternal(Request{
		DataDir:          req.DataDir,
		ProductSemantics: req.ProductSemantics,
		VectorBundleDir:  req.VectorBundleDir,
	}, mustManifestOr(req), productionResourcesWithOverride(req), l3, "", true)
	if openErr != nil {
		_ = l3.Close()
		return UpgradeResult{}, rollbackHandover(openErr)
	}
	actualSystemID := r.UserControl().SystemID()
	if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
		_ = r.Close()
		_ = l3.Close()
		return UpgradeResult{}, rollbackHandover(idErr)
	}
	if stamped := stampDesktopStateSystemID(h.Activation.NewDesktopState, actualSystemID); string(stamped) != string(h.Activation.NewDesktopState) {
		h.Activation.NewDesktopState = stamped
		if wErr := boundedstore.WriteHandoverJournal(req.DataDir, h); wErr != nil {
			_ = r.Close()
			_ = l3.Close()
			return UpgradeResult{}, rollbackHandover(wErr)
		}
	}
	if clearErr := r.Streaming().Store.ClearDirectHandoverAdmitted(ctx); clearErr != nil {
		_ = r.Close()
		_ = l3.Close()
		return UpgradeResult{}, rollbackHandover(clearErr)
	}
	closeErr := r.Close()
	_ = l3.Close()
	if closeErr != nil {
		return UpgradeResult{}, rollbackHandover(closeErr)
	}

	// Step 4: Start new probing service, update entrypoints, admit atomically, and clean up handover.json!
	if h.Activation.NewExecutable != "" || h.Activation.Kind == "managed_service" {
		req.emit("activating", "正在启动新版本探测服务…")
		if h.Activation.Kind == "managed_service" {
			// Managed StartProbingService updates vault settings & SCM BinaryPathName before starting.
			h.EntryDirty = true
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, rollbackHandover(err)
			}
		}
		svcID, pid, startErr := req.Live.StartProbingService(ctx, h.Activation.NewExecutable)
		if startErr != nil {
			return UpgradeResult{}, rollbackHandover(fmt.Errorf("启动新版本探测服务失败: %w", startErr))
		}
		h.Phase = "probing"
		h.Activation.ServiceIdentity = svcID
		h.Activation.ProbePID = pid
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, rollbackHandover(err)
		}
		if h.Activation.Kind == "desktop_install" || h.Activation.Kind == "managed_service" {
			// Persist EntryDirty + entry_updating BEFORE calling UpdateEntrypoints so partial
			// shortcut/state writes are ALWAYS rolled back or retained for retry on error!
			h.EntryDirty = true
			h.Phase = "entry_updating"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, rollbackHandover(err)
			}
			dummy := boundedstore.UpgradeJournal{Activation: h.Activation}
			if uErr := req.Live.UpdateEntrypoints(ctx, &dummy); uErr != nil {
				h.Activation = dummy.Activation
				_ = boundedstore.WriteHandoverJournal(req.DataDir, h)
				return UpgradeResult{}, rollbackHandover(uErr)
			}
			h.Activation = dummy.Activation
			h.EntryUpdated = true
			h.Phase = "entry_updated"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				return UpgradeResult{}, rollbackHandover(err)
			}
		}
		h.Phase = boundedstore.UpgradePhaseAdmitting
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, rollbackHandover(err)
		}
		if _, aErr := req.Live.AdmitLive(ctx, "", h.StoreID, svcID); aErr != nil {
			// R10-2: NEVER blindly write rolling_back when /admit response is uncertain!
			// Reconcile against live status & durable admission/business_write_seq facts FIRST.
			if fwdRes, handled, fwdErr := tryReconcileHandoverForward(ctx, req, h, &verdict); handled || fwdErr != nil {
				return fwdRes, fwdErr
			}
			return UpgradeResult{}, rollbackHandover(aErr)
		}
	}
	if err := boundedstore.RemoveHandoverJournal(req.DataDir); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{
		Status:    "ready",
		Phase:     "direct_switched",
		SystemID:  actualSystemID,
		Finalized: true,
		Message:   "已完成兼容版本平滑切换（零数据迁移）",
		Verdict:   &verdict,
	}, nil
}

// tryReconcileHandoverForward checks live & durable admission facts when an
// /admit response was lost or a compatible handover was interrupted (R10-2).
// If the target definitively admitted (live admitting OR exited with durable
// last_handover_admitted / post-baseline business writes), it completes forward
// activation and NEVER traps the journal into rolling_back.
func tryReconcileHandoverForward(ctx context.Context, req UpgradeRequest, h boundedstore.HandoverJournal, verdict *CompatibilityVerdict) (UpgradeResult, bool, error) {
	if req.Live != nil {
		if st, err := req.Live.ProbeStatus(ctx); err == nil && st.Alive && !st.Probing && st.Admitting {
			compMatch := h.TargetComposition == "" || st.CompositionIdentity == "" || st.CompositionIdentity == h.TargetComposition
			svcMatch := h.Activation.ServiceIdentity == "" || st.ServiceIdentity == "" || st.ServiceIdentity == h.Activation.ServiceIdentity
			if compMatch && svcMatch {
				if adoptDesktopInstallHandover(req, &h, "") {
					if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
						return UpgradeResult{}, true, err
					}
				}
				if !h.TargetAdmitted {
					h.TargetAdmitted = true
					h.Phase = boundedstore.UpgradePhaseAdmitting
					if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
						return UpgradeResult{}, true, err
					}
				}
				if (h.Activation.Kind == "desktop_install" || h.Activation.Kind == "managed_service") && !h.EntryUpdated && h.Phase != "entry_updated" {
					h.EntryDirty = true
					h.Phase = "entry_updating"
					if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
						return UpgradeResult{}, true, err
					}
					dummy := boundedstore.UpgradeJournal{Activation: h.Activation}
					if err := req.Live.UpdateEntrypoints(ctx, &dummy); err != nil {
						h.Activation = dummy.Activation
						_ = boundedstore.WriteHandoverJournal(req.DataDir, h)
						return UpgradeResult{}, true, err
					}
					h.Activation = dummy.Activation
					h.EntryUpdated = true
					h.Phase = "entry_updated"
					if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
						return UpgradeResult{}, true, err
					}
				}
				// R14-3: Gate open alone does NOT prove post-flip audit receipt and
				// maintenance activation completed. Verify durable handover receipt on
				// the live service and idempotently re-invoke AdmitLive if incomplete
				// BEFORE deleting handover.json and declaring Finalized=true.
				admitSvc := strings.TrimSpace(h.Activation.ServiceIdentity)
				if admitSvc == "" {
					admitSvc = strings.TrimSpace(st.ServiceIdentity)
				}
				if liveIns, ok, lErr := req.Live.InspectLive(ctx); lErr == nil && ok {
					receiptOK := liveIns.StoreCompat["last_handover_admitted"] == "true" &&
						(admitSvc == "" || liveIns.StoreCompat["last_handover_service"] == admitSvc)
					if !receiptOK {
						if _, aErr := req.Live.AdmitLive(ctx, "", h.StoreID, admitSvc); aErr != nil {
							return UpgradeResult{}, true, fmt.Errorf("目标服务已开放业务但补全准入收尾失败（切换日志已保留供重试）: %w", aErr)
						}
					}
				}
				if err := boundedstore.RemoveHandoverJournal(req.DataDir); err != nil {
					return UpgradeResult{}, true, err
				}
				return UpgradeResult{
					Status:    "ready",
					Phase:     "direct_switched",
					Finalized: true,
					Message:   "已核实目标版本已开放业务并完成兼容切换收口（零数据迁移）",
					Verdict:   verdict,
				}, true, nil
			}
		} else if err == nil && st.Alive && st.Probing && !st.Admitting && !h.TargetAdmitted {
			return UpgradeResult{}, false, nil
		}
	}

	if !h.TargetAdmitted {
		if !h.StoreTouched || h.StoreID == "" {
			return UpgradeResult{}, false, nil
		}
		l3, err := acquireAssetsLockWait(ctx, req.DataDir, 15*time.Second)
		if err != nil {
			return UpgradeResult{}, false, err
		}
		ins, iErr := boundedstore.InspectDeployment(ctx, req.DataDir, boundedstore.InspectOptions{LockHeld: true})
		_ = l3.Close()
		if iErr != nil {
			return UpgradeResult{}, false, iErr
		}
		admittedFact := h.Activation.ServiceIdentity != "" &&
			ins.StoreCompat["last_handover_service"] == h.Activation.ServiceIdentity &&
			ins.StoreCompat["last_handover_admitted"] == "true"
		hasTargetBizWrites := h.HasBaselineBusinessSeq && ins.Stamp.HasWriteSeq && ins.Stamp.BusinessWriteSeq > h.BaselineBusinessWriteSeq
		if !admittedFact && !hasTargetBizWrites {
			return UpgradeResult{}, false, nil
		}
		// Durably latch TargetAdmitted BEFORE mutating ServiceIdentity for restart so
		// any multi-retry failure can NEVER flip direction back to rollback!
		h.TargetAdmitted = true
		h.Phase = boundedstore.UpgradePhaseAdmitting
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, true, err
		}
	}

	// Target definitively admitted before exiting! Keep forward direction and finish cleanly.
	if adoptDesktopInstallHandover(req, &h, "") {
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return UpgradeResult{}, true, err
		}
	}
	if req.Live != nil && (h.Activation.NewExecutable != "" || h.Activation.Kind == "managed_service") {
		svcID, pid, startErr := req.Live.StartProbingService(ctx, h.Activation.NewExecutable)
		if startErr != nil {
			return UpgradeResult{}, true, fmt.Errorf("目标版本已生效但重启目标服务失败（切换日志已保留供向前续接）: %w", startErr)
		}
		h.Activation.ServiceIdentity = svcID
		h.Activation.ProbePID = pid
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			_ = req.Live.StopProbingService(ctx)
			return UpgradeResult{}, true, err
		}
		if (h.Activation.Kind == "desktop_install" || h.Activation.Kind == "managed_service") && !h.EntryUpdated && h.Phase != "entry_updated" {
			h.EntryDirty = true
			h.Phase = "entry_updating"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				_ = req.Live.StopProbingService(ctx)
				return UpgradeResult{}, true, err
			}
			dummy := boundedstore.UpgradeJournal{Activation: h.Activation}
			if err := req.Live.UpdateEntrypoints(ctx, &dummy); err != nil {
				h.Activation = dummy.Activation
				_ = boundedstore.WriteHandoverJournal(req.DataDir, h)
				_ = req.Live.StopProbingService(ctx)
				return UpgradeResult{}, true, err
			}
			h.Activation = dummy.Activation
			h.EntryUpdated = true
			h.Phase = "entry_updated"
			if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
				_ = req.Live.StopProbingService(ctx)
				return UpgradeResult{}, true, err
			}
		}
		if _, aErr := req.Live.AdmitLive(ctx, "", h.StoreID, svcID); aErr != nil {
			if st2, pErr := req.Live.ProbeStatus(ctx); pErr == nil && st2.Alive && !st2.Probing && st2.Admitting {
				// Target flipped admitting despite lost reply.
			} else {
				_ = req.Live.StopProbingService(ctx)
				return UpgradeResult{}, true, fmt.Errorf("目标版本已生效但重新开放业务失败（切换日志已保留供向前续接）: %w", aErr)
			}
		}
	}
	if err := boundedstore.RemoveHandoverJournal(req.DataDir); err != nil {
		return UpgradeResult{}, true, err
	}
	return UpgradeResult{
		Status:    "ready",
		Phase:     "direct_switched",
		Finalized: true,
		Message:   "已核实目标版本已生效并完成向前对账与收口（零数据丢失）",
		Verdict:   verdict,
	}, true, nil
}

// completeHandoverRollback implements the single unified rollback & old-service
// restoration state machine for compatible zero-migration handovers:
//  1. Persists Phase=rolling_back (unless already narrowed to restoring_service).
//  2. Stops any surviving probing service.
//  3. Restores original admission identity (ActiveComposition / ActiveKernelGeneration /
//     store_compat) under L3 (refusing if business writes already landed) and releases L3.
//  4. Restores desktop shortcuts/state or managed config/SCM whenever EntryDirty or
//     entrypoint update was attempted.
//  5. Persists Phase=restoring_service, restarts the original service when WasServiceRunning,
//     and removes handover.json ONLY after every obligation succeeds!
func completeHandoverRollback(ctx context.Context, req UpgradeRequest, h boundedstore.HandoverJournal) error {
	if h.Phase != boundedstore.UpgradePhaseRestoringService {
		h.Phase = boundedstore.UpgradePhaseRollingBack
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return err
		}
	}

	if req.Live != nil {
		if err := req.Live.StopProbingService(ctx); err != nil {
			return fmt.Errorf("停止探测服务失败: %w", err)
		}
	}

	if h.StoreTouched && h.StoreID != "" && h.SourceComposition != "" && h.SourceKernelGeneration != "" {
		l3, err := acquireAssetsLockWait(ctx, req.DataDir, 15*time.Second)
		if err != nil {
			return fmt.Errorf("获取资料库锁以恢复原版本准入身份失败: %w", err)
		}
		budget, bErr := resourcebudget.New(8*resourcebudget.MiB, 2*resourcebudget.MiB)
		var restoreErr error
		if bErr != nil {
			restoreErr = bErr
		} else {
			restoreErr = boundedstore.RestoreHandoverSourceAdmission(
				ctx,
				req.DataDir,
				h.StoreID,
				h.SourceComposition,
				h.SourceKernelGeneration,
				h.SourceHasStoreCompat,
				h.SourceStoreCompat,
				h.HasBaselineBusinessSeq,
				h.BaselineBusinessWriteSeq,
				budget,
			)
		}
		_ = l3.Close()
		if restoreErr != nil {
			return fmt.Errorf("恢复原版本准入身份失败: %w", restoreErr)
		}
		h.StoreTouched = false
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return err
		}
	}

	needEntryRestore := h.EntryDirty ||
		h.Phase == "entry_updating" ||
		h.Phase == "entry_updated" ||
		(h.Activation.Kind == "managed_service" && (len(h.Activation.OldServiceConfig) > 0 || h.Activation.OldExecutable != ""))
	if needEntryRestore && req.Live != nil {
		dummy := boundedstore.UpgradeJournal{
			EntryState: boundedstore.EntryStateUpdated,
			Activation: h.Activation,
		}
		if err := req.Live.RestoreEntrypoints(ctx, dummy); err != nil {
			return fmt.Errorf("恢复原产品入口失败: %w", err)
		}
		h.EntryDirty = false
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return err
		}
	}

	if requiresOldServiceRecovery(h.Activation) {
		h.Phase = boundedstore.UpgradePhaseRestoringService
		if err := boundedstore.WriteHandoverJournal(req.DataDir, h); err != nil {
			return err
		}
		if req.Live == nil {
			return errors.New("原资料与入口已恢复，但缺少服务控制客户端，无法自动重启原运行中的旧版本服务（恢复日志已保留；请经正式入口重试以收口）")
		}
		if st, err := req.Live.ProbeStatus(ctx); err == nil && st.Alive && !st.Probing && st.Admitting &&
			(st.CompositionIdentity == "" || h.SourceComposition == "" || st.CompositionIdentity == h.SourceComposition) {
			return boundedstore.RemoveHandoverJournal(req.DataDir)
		}
		if h.Activation.Kind != "managed_service" && strings.TrimSpace(h.Activation.OldExecutable) == "" {
			return errors.New("原资料与入口已恢复，但切换日志缺少旧版本服务可执行文件路径，无法自动重启旧服务（恢复日志已保留；请手动启动原版本服务后重试回退以收口）")
		}
		if err := req.Live.RestartOldService(ctx, h.Activation.OldExecutable); err != nil {
			return fmt.Errorf("原资料与入口已恢复，但重启旧版本服务失败: %w", err)
		}
	}
	return boundedstore.RemoveHandoverJournal(req.DataDir)
}

func mustManifestOr(req UpgradeRequest) composition.Manifest {
	if req.Manifest != nil {
		return *req.Manifest
	}
	m, _ := currentManifest()
	return m
}

func productionResourcesWithOverride(req UpgradeRequest) resources {
	res := productionResources
	if req.Vector != nil {
		res.openVector = func(string, composition.Manifest) (contract.VectorCapability, error) {
			return req.Vector, nil
		}
	}
	return res
}

func upgradeNeedsModelRebuild(reasons []string, _, _ boundedstore.DataContract) bool {
	if slices.Contains(reasons, ReasonVectorSpaceRebuild) {
		return true
	}
	if slices.Contains(reasons, ReasonDerivedLayoutRebuild) {
		return true
	}
	return false
}

func startNewUpgrade(ctx context.Context, req UpgradeRequest, verdict CompatibilityVerdict, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, liveStatus LiveServiceStatus) (UpgradeResult, error) {
	ins := verdict.Inspection
	sourceID := ins.StoreID
	if sourceID == "" {
		return UpgradeResult{}, errors.New("无法确定源活动存储身份")
	}
	needsRebuild := upgradeNeedsModelRebuild(verdict.Reasons, verdict.SourceContract, targetContract)
	dimRatio := 1.0
	if ins.ActiveVectorDimensions > 0 && targetContract.VectorDimensions > ins.ActiveVectorDimensions {
		dimRatio = float64(targetContract.VectorDimensions) / float64(ins.ActiveVectorDimensions)
	}

	// Decide Regime B (collaborative_online) vs Regime A (exclusive_legacy).
	useRegimeB := liveStatus.Alive && !liveStatus.Managed && liveStatus.UpgradeProtocol == "v1" && req.Live != nil && req.Activation.Kind != "managed_service" && !slices.Contains(verdict.Reasons, ReasonFormatUpgrade)
	mode := boundedstore.UpgradeModeExclusiveLegacy
	if useRegimeB {
		mode = boundedstore.UpgradeModeCollaborativeOnline
	}

	if err := boundedstore.CheckUpgradeFreeSpace(req.DataDir, sourceID, dimRatio, mode, needsRebuild); err != nil {
		return UpgradeResult{}, err
	}

	opID, err := upgradeHexID()
	if err != nil {
		return UpgradeResult{}, err
	}
	entryState := boundedstore.EntryStateNotApplicable
	if req.Activation.Kind == "desktop_install" || req.Activation.Kind == "managed_service" {
		entryState = boundedstore.EntryStatePending
	}
	act := req.Activation
	if err := resolveOldExecutableOrFail(&act, liveStatus); err != nil {
		return UpgradeResult{}, err
	}

	baseJournal := boundedstore.UpgradeJournal{
		Schema:                 boundedstore.UpgradeJournalSchema,
		ID:                     opID,
		Mode:                   mode,
		SourceID:               sourceID,
		SourceFormat:           ins.SQLiteFormat,
		TargetFormat:           targetContract.SQLiteFormat,
		SourceComposition:      ins.ControlState.ActiveComposition,
		SourceKernelGeneration: ins.ControlState.ActiveKernelGeneration,
		SourceContract:         verdict.SourceContract,
		TargetComposition:      initial.ActiveComposition,
		TargetKernelGeneration: initial.ActiveKernelGeneration,
		TargetContract:         targetContract,
		Reasons:                verdict.Reasons,
		RollbackSourceState:    boundedstore.RollbackStateRetained,
		EntryState:             entryState,
		KeepRollback:           req.KeepRollback,
		Activation:             act,
		CreatedAt:              time.Now().UTC().Format(time.RFC3339Nano),
	}

	if useRegimeB {
		req.emit("prepare", "检测到支持在线协作的现役服务，启动在线隔离准备（Regime B）…")
		sess, err := req.Live.StartSession(ctx, baseJournal)
		if err != nil {
			return UpgradeResult{}, err
		}
		// Read authoritative journal written by live source vN.
		journal, err := boundedstore.ReadUpgradeJournal(req.DataDir)
		if err != nil {
			return UpgradeResult{}, err
		}
		journal.SessionID = sess.SessionID
		journal.FenceToken = sess.FenceToken
		journal.TargetID = sess.TargetStoreID
		journal.SnapshotStamp = sess.SnapshotStamp
		return runRegimeBOnlineAndSwitch(ctx, req, journal, manifest, targetContract, initial)
	}

	// Regime A (exclusive_legacy): durably persist upgrade.json with authentic
	// OldExecutable/WasServiceRunning/OldServiceConfig BEFORE stopping ANY service
	// (unmanaged OR managed), then acquire L3 and write upgrading-v1 BEFORE copying
	// a single byte (R12-2)!
	req.emit("isolating", "正在登记恢复日志、暂停旧服务并建立隔离屏障（Regime A）…")
	candID, err := upgradeHexID()
	if err != nil {
		return UpgradeResult{}, err
	}
	baseJournal.TargetID = candID
	baseJournal.Phase = boundedstore.UpgradePhaseIsolating
	baseJournal.Copies = []boundedstore.UpgradeCopy{
		{ID: sourceID, Role: boundedstore.CopyRoleSourceRetained, State: boundedstore.CopyStateActive},
		{ID: candID, Role: boundedstore.CopyRoleCandidate, State: boundedstore.CopyStateAllocated},
	}

	var l2 io.Closer
	var st LiveServiceStatus
	if req.Live != nil {
		l2, err = req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		st, err = req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if st.Alive && st.Managed && baseJournal.Activation.Kind != "managed_service" {
			return UpgradeResult{}, errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --upgrade 办理升级")
		}
		if st.Alive && !st.Probing && !st.Managed && baseJournal.Activation.Kind != "managed_service" {
			if err := resolveOldExecutableOrFail(&baseJournal.Activation, st); err != nil {
				return UpgradeResult{}, err
			}
		}
	}

	// Persist durable upgrade.json registering Copies[cand] AND full old-service
	// recovery facts STRICTLY BEFORE stopping any service!
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, baseJournal); err != nil {
		return UpgradeResult{}, err
	}
	if err := req.inject("before_stop_after_journal"); err != nil {
		return UpgradeResult{}, err
	}

	var l3 io.Closer
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()
	recoverPreIsolationFailure := func(cause error) error {
		if req.Live != nil && baseJournal.Activation.Kind != "managed_service" {
			probeCtx, cancelProbe := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			stAfter, pErr := req.Live.ProbeStatus(probeCtx)
			cancelProbe()
			if pErr == nil && stAfter.Alive && !stAfter.Probing && stAfter.Admitting &&
				(stAfter.CompositionIdentity == "" || baseJournal.SourceComposition == "" || stAfter.CompositionIdentity == baseJournal.SourceComposition) {
				_ = boundedstore.RemoveUpgradeJournal(req.DataDir)
				return cause
			}
		}
		for i := range baseJournal.Copies {
			c := &baseJournal.Copies[i]
			if c.ID == baseJournal.SourceID || c.State == boundedstore.CopyStateDeleted {
				continue
			}
			if delErr := boundedstore.DeleteStoreCopyDir(req.DataDir, baseJournal.SourceID, c.ID); delErr != nil {
				return fmt.Errorf("%w（且清理候选副本失败，升级日志已保留：%v）", cause, delErr)
			}
			c.State = boundedstore.CopyStateDeleted
		}
		baseJournal.RollbackTargetID = baseJournal.SourceID
		if rErr := finishOldServiceRestartAndClearJournal(ctx, req, baseJournal, &l3); rErr != nil {
			return fmt.Errorf("%w（且恢复原服务未完整收口，恢复日志已保留供 --cancel / --rollback 续完：%v）", cause, rErr)
		}
		return cause
	}

	if req.Live != nil {
		if baseJournal.Activation.Kind == "managed_service" {
			if st.Alive && st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, recoverPreIsolationFailure(err)
				}
			}
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, recoverPreIsolationFailure(err)
			}
		} else if st.Alive && !st.Managed {
			if st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, recoverPreIsolationFailure(err)
				}
			} else {
				if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, recoverPreIsolationFailure(err)
				}
			}
		} else if liveStatus.Alive && !liveStatus.Managed {
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, recoverPreIsolationFailure(err)
			}
		}
	}
	if err := req.inject("after_stop_before_l3"); err != nil {
		return UpgradeResult{}, err
	}

	l3, err = acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, recoverPreIsolationFailure(err)
	}
	if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.UpgradingMarkerFormat, candID); err != nil {
		return UpgradeResult{}, recoverPreIsolationFailure(err)
	}
	if err := req.inject(boundedstore.UpgradePhaseIsolating); err != nil {
		return UpgradeResult{}, err
	}
	return runRegimeAFromLocked(ctx, req, baseJournal, manifest, targetContract, initial, l2, &l3)
}

func runRegimeAFromLocked(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, l2 io.Closer, l3Ptr *io.Closer) (UpgradeResult, error) {
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return UpgradeResult{}, err
	}
	srcDir := filepath.Join(req.DataDir, "stores", j.SourceID)
	candDir := filepath.Join(req.DataDir, "stores", j.TargetID)

	if j.Phase == boundedstore.UpgradePhaseIsolating || j.Phase == boundedstore.UpgradePhaseCopying {
		// Ensure upgrading-v1 lockout marker is always written before copying even when
		// resuming from a crash between pre-stop journal write and WriteIsolationMarker!
		if j.Phase == boundedstore.UpgradePhaseIsolating {
			if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.UpgradingMarkerFormat, j.TargetID); err != nil {
				return UpgradeResult{}, err
			}
		}
		j.Phase = boundedstore.UpgradePhaseCopying
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
		if err := req.inject(boundedstore.UpgradePhaseCopying); err != nil {
			return UpgradeResult{}, err
		}
		// Wipe any partial copy before restarting fresh copy.
		_ = boundedstore.DeleteStoreCopyDir(req.DataDir, j.SourceID, j.TargetID)
		req.emit("copying", "正在隔离复制现役数据库…")
		abortIsolatedCopy := func() {
			j.SetCopyState(j.TargetID, boundedstore.CopyStateDeleting)
			_ = boundedstore.WriteUpgradeJournal(req.DataDir, j)
			if delErr := boundedstore.DeleteStoreCopyDir(req.DataDir, j.SourceID, j.TargetID); delErr == nil {
				j.SetCopyState(j.TargetID, boundedstore.CopyStateDeleted)
				if mErr := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.ActiveMarkerFormat, j.SourceID); mErr == nil {
					_ = boundedstore.RemoveUpgradeJournal(req.DataDir)
				}
			}
		}
		digest, err := boundedstore.CopyQuiescentStore(ctx, srcDir, candDir, budget, true)
		if err != nil {
			if ctx.Err() == nil && !requiresOldServiceRecovery(j.Activation) &&
				(strings.Contains(err.Error(), "不支持的数据库格式") ||
					strings.Contains(err.Error(), "数据库物理格式不匹配") ||
					strings.Contains(err.Error(), "完整性检查失败") ||
					boundedstore.IsDefiniteInvalidSQLiteError(err)) {
				abortIsolatedCopy()
			}
			return UpgradeResult{}, err
		}
		// Re-assess actual recovered source copy BEFORE SanitizeUpgradeTarget, relabel,
		// entrypoint updates, pointer flip, or source deletion! Native SQLite recovery
		// only proves SQLite readability — ownership (storage_migration == j.SourceID),
		// durable contracts, and system identity must pass the exact ordinary admission rules.
		recIns, recErr := boundedstore.InspectStoreCopyAsSource(ctx, req.DataDir, j.TargetID, j.SourceID)
		if recErr != nil {
			if ctx.Err() == nil && !requiresOldServiceRecovery(j.Activation) {
				abortIsolatedCopy()
			}
			return UpgradeResult{}, recErr
		}
		recVerdict := AssessCompatibility(recIns, targetContract)
		if recVerdict.Action == ActionFresh {
			recVerdict.Action = ActionReject
			recVerdict.Message = "活动存储副本为空库，与活动部署指针不一致"
		}
		if recVerdict.Action == ActionReject {
			if !requiresOldServiceRecovery(j.Activation) {
				abortIsolatedCopy()
			} else {
				_ = rollbackBeforePublish(ctx, req, j, l3Ptr)
			}
			return UpgradeResult{}, &CompatibilityError{Err: ErrIncompatibleStore, Verdict: recVerdict}
		}
		if idErr := verifySystemIdentity(req, controlSystemID(recIns.ControlState)); idErr != nil {
			if !requiresOldServiceRecovery(j.Activation) {
				abortIsolatedCopy()
			} else {
				_ = rollbackBeforePublish(ctx, req, j, l3Ptr)
			}
			return UpgradeResult{}, idErr
		}
		j.SourceFormat = recIns.SQLiteFormat
		j.SourceComposition = recIns.ControlState.ActiveComposition
		j.SourceKernelGeneration = recIns.ControlState.ActiveKernelGeneration
		j.SourceContract = recVerdict.SourceContract
		for _, r := range recVerdict.Reasons {
			if !slices.Contains(j.Reasons, r) {
				j.Reasons = append(j.Reasons, r)
			}
		}
		j.SetCopySHA256(j.TargetID, digest)
		j.Phase = boundedstore.UpgradePhaseUpgrading
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
	}

	if j.Phase == boundedstore.UpgradePhaseUpgrading {
		req.emit("upgrading", "正在隔离副本中执行格式/空间/派生升级…")
		if err := transformTargetStore(ctx, req, j, candDir, manifest, targetContract, initial, budget); err != nil {
			return UpgradeResult{}, err
		}
		j.SetCopyState(j.TargetID, boundedstore.CopyStateReady)
		j.Phase = boundedstore.UpgradePhaseVerifying
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
		if err := req.inject(boundedstore.UpgradePhaseUpgrading); err != nil {
			return UpgradeResult{}, err
		}
	}

	return finishUpgradeTail(ctx, req, j, manifest, targetContract, initial, l2, l3Ptr)
}

func runRegimeBOnlineAndSwitch(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState) (UpgradeResult, error) {
	if req.Live != nil && j.SessionID != "" && j.FenceToken != "" {
		// R10-3: Restore durable session fence headers in any fresh CLI process resuming Regime B!
		req.Live.ResumeSession(j.SessionID, j.FenceToken)
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return UpgradeResult{}, err
	}
	candDir := filepath.Join(req.DataDir, "stores", j.TargetID)
	lockPath, err := boundedstore.SessionLockPath(req.DataDir, j.SessionID)
	if err != nil {
		return UpgradeResult{}, err
	}
	revPath, err := boundedstore.SessionRevokedPath(req.DataDir, j.SessionID)
	if err != nil {
		return UpgradeResult{}, err
	}
	isRevoked := func() bool {
		_, err := os.Stat(revPath)
		return err == nil
	}

	// Phase I: Hold ONLY L1 -> L4 (NEVER L2 or L3!).
	if j.Phase == boundedstore.UpgradePhaseUpgrading || j.Phase == boundedstore.UpgradePhasePrepared {
		if isRevoked() {
			return UpgradeResult{}, boundedstore.ErrSessionRevoked
		}
		l4, err := boundedstore.LockDirectory(lockPath)
		if err != nil {
			return UpgradeResult{}, fmt.Errorf("获取升级会话锁失败: %w", err)
		}
		prepCtx, cancelPrep := context.WithCancel(ctx)
		var watchRevoked atomic.Bool
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			if revoked, _ := req.Live.WatchSession(prepCtx, j.SessionID); revoked {
				watchRevoked.Store(true)
				cancelPrep()
			}
		}()

		var prepErr error
		if j.Phase == boundedstore.UpgradePhaseUpgrading {
			req.emit("upgrading", "在线准备中（旧服务继续提供读写服务）…")
			prepErr = transformTargetStore(prepCtx, req, j, candDir, manifest, targetContract, initial, budget)
			if prepErr == nil && !isRevoked() {
				if err := req.inject("before_progress_prepared"); err != nil {
					prepErr = err
				}
			}
			if prepErr == nil && !isRevoked() {
				prepErr = req.Live.AdvanceProgress(prepCtx, j.SessionID, j.FenceToken, boundedstore.UpgradePhasePrepared, boundedstore.CopyStateReady)
			}
		}

		// Pre-stop online paginated manifest diff pre-warm (max 3 rounds, strictly bounded O(1) memory).
		if prepErr == nil && !isRevoked() && upgradeNeedsModelRebuild(j.Reasons, j.SourceContract, targetContract) {
			req.emit("prewarm", "正在执行停服前在线增量预热…")
			prepErr = prewarmRegimeBOnline(prepCtx, req, j, candDir, manifest, targetContract, budget)
		}

		cancelPrep()
		<-watchDone
		// CRITICAL R3-2 INVARIANT: Close ALL handles to <cand-id> and RELEASE L4 BEFORE taking L2 / stopping vN / taking L3!
		_ = l4.Close()

		if isRevoked() || watchRevoked.Load() || errors.Is(prepErr, boundedstore.ErrSessionRevoked) {
			return UpgradeResult{}, boundedstore.ErrSessionRevoked
		}
		if prepErr != nil {
			return UpgradeResult{}, prepErr
		}
		if err := req.inject("after_release_l4_before_stop"); err != nil {
			return UpgradeResult{}, err
		}
	}

	// Phase II: Acquire L2 -> Stop vN -> Acquire L3 strictly following L1 < L2 < L3 < L4!
	l2, err := req.Live.AcquireServiceLock(ctx)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer l2.Close()
	req.emit("switching", "正在短暂暂停旧服务进行终态核对与切换…")
	if err := req.Live.StopUnmanaged(ctx); err != nil {
		return UpgradeResult{}, err
	}
	l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()

	return finishRegimeBQuiescentLocked(ctx, req, j, manifest, targetContract, initial, l2, &l3)
}

// finishRegimeBQuiescentLocked is the SINGLE mandatory Phase II quiescent
// convergence gate for Regime B (both fresh online stop AND offline resumption
// after any crash during copying/upgrading/prepared/catching_up). It ALWAYS
// re-verifies revocation fence, source write sequence, and pending forgets
// under L3 before deciding between exact zero-change fast-path vs authoritative
// sibling final catch-up.
func finishRegimeBQuiescentLocked(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, l2 io.Closer, l3Ptr *io.Closer) (UpgradeResult, error) {
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		return UpgradeResult{}, err
	}
	abortQuiescent := func(cause error) (UpgradeResult, error) {
		if rbErr := rollbackBeforePublish(ctx, req, j, l3Ptr); rbErr != nil {
			return UpgradeResult{}, fmt.Errorf("%w（且清理隔离状态与副本未完整收口：%v）", cause, rbErr)
		}
		return UpgradeResult{}, cause
	}
	if j.SessionID != "" {
		if revPath, rErr := boundedstore.SessionRevokedPath(req.DataDir, j.SessionID); rErr == nil {
			if _, statErr := os.Stat(revPath); statErr == nil {
				return abortQuiescent(boundedstore.ErrSessionRevoked)
			}
		}
	}
	j, err = boundedstore.ReadUpgradeJournal(req.DataDir)
	if err != nil {
		return UpgradeResult{}, fmt.Errorf("停服后升级会话已被清理或中止: %w", err)
	}
	// Verify the EXACT (SessionID, FenceToken) is still active in quiescent <SourceID>.
	sessionOK, fErr := boundedstore.VerifyQuiescentSessionActive(ctx, req.DataDir, j.SourceID, j.SessionID, j.FenceToken)
	if fErr != nil {
		return UpgradeResult{}, fErr
	}
	if !sessionOK {
		return abortQuiescent(boundedstore.ErrSessionRevoked)
	}

	srcIns, err := boundedstore.InspectDeployment(ctx, req.DataDir, boundedstore.InspectOptions{LockHeld: true})
	if err != nil {
		return UpgradeResult{}, err
	}
	if srcIns.HasPendingForget {
		return abortQuiescent(errors.New("源库仍有未排空的遗忘清理任务，已中止本次升级切换"))
	}

	// Clean any half-built sibling final_catchup copy from a prior interrupted catching_up attempt.
	if j.Phase == boundedstore.UpgradePhaseCatchingUp {
		cleanedAny := false
		for i := range j.Copies {
			if j.Copies[i].Role == boundedstore.CopyRoleFinalCatchup && j.Copies[i].ID != j.TargetID && j.Copies[i].State != boundedstore.CopyStateDeleted {
				j.Copies[i].State = boundedstore.CopyStateDeleting
				if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
					return UpgradeResult{}, err
				}
				if err := boundedstore.DeleteStoreCopyDir(req.DataDir, j.SourceID, j.Copies[i].ID); err != nil {
					return UpgradeResult{}, err
				}
				j.Copies[i].State = boundedstore.CopyStateDeleted
				cleanedAny = true
			}
		}
		if cleanedAny {
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		}
	}

	// Lock out unmodified legacy binaries BEFORE final catch-up / verifying.
	if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.UpgradingMarkerFormat, j.TargetID); err != nil {
		return UpgradeResult{}, err
	}

	candDir := filepath.Join(req.DataDir, "stores", j.TargetID)
	_, candStatErr := os.Stat(filepath.Join(candDir, "ownward.sqlite"))

	// Exact zero-change fast-path proof: candidate MUST have completed online prep (Phase==prepared),
	// candidate DB must exist, AND BOTH snapshots must have WriteSeq AND full StoreStamp equality!
	noChange := j.Phase == boundedstore.UpgradePhasePrepared &&
		candStatErr == nil &&
		j.SnapshotStamp.HasWriteSeq &&
		srcIns.Stamp.HasWriteSeq &&
		srcIns.Stamp == j.SnapshotStamp

	if noChange {
		s, err := boundedstore.Open(ctx, filepath.Join(candDir, "ownward.sqlite"), boundedstore.Options{
			Budget:                budget,
			LockPath:              filepath.Join(req.DataDir, "runtime", "upgrade-stage.lock"),
			AllowFormatUpgrade:    false,
			PauseMaintenance:      true,
			DeferForgetCompletion: true,
		})
		if err != nil {
			return UpgradeResult{}, err
		}
		_, sanErr := s.SanitizeUpgradeTarget(ctx, j.TargetID, initial, targetContract)
		sanErr = errors.Join(sanErr, s.Close())
		if sanErr != nil {
			return UpgradeResult{}, sanErr
		}
		j.Phase = boundedstore.UpgradePhaseVerifying
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
	} else {
		// Authoritative quiescent final copy in registered sibling directory stores/<final-id>/ + harvest precomputed vectors!
		j, err = executeRegimeBFinalCatchUp(ctx, req, j, manifest, targetContract, initial, budget)
		if err != nil {
			return UpgradeResult{}, err
		}
	}

	return finishUpgradeTail(ctx, req, j, manifest, targetContract, initial, l2, l3Ptr)
}

func prewarmRegimeBOnline(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, candDir string, manifest composition.Manifest, targetContract boundedstore.DataContract, budget *resourcebudget.Budget) error {
	vec, closeVec, err := req.openVector(manifest)
	if err != nil {
		return err
	}
	defer closeVec()
	if vec == nil {
		return nil
	}
	s, err := boundedstore.Open(ctx, filepath.Join(candDir, "ownward.sqlite"), boundedstore.Options{
		Budget:                budget,
		LockPath:              filepath.Join(req.DataDir, "runtime", "upgrade-stage.lock"),
		AllowFormatUpgrade:    false,
		PauseMaintenance:      true,
		DeferForgetCompletion: true,
	})
	if err != nil {
		return err
	}
	defer s.Close()

	targetSpace := targetContract.VectorSpace
	prevPending := -1
	const prewarmPageLimit = 64

	for round := 0; round < 3; round++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		pendingCount := 0
		var pendingBytes int64
		cursor := ""
		// Stream page-by-page in strictly O(1) bounded memory (never accumulating across pages).
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			release, bErr := budget.Acquire(ctx, 4*resourcebudget.MiB, false)
			if bErr != nil {
				return bErr
			}
			items, next, _, pErr := req.Live.ManifestPage(ctx, cursor, prewarmPageLimit)
			if pErr != nil {
				release()
				return pErr
			}
			candGen, _, _ := s.Generation(ctx)
			var pageWorkErr error
			for _, it := range items {
				if err := ctx.Err(); err != nil {
					pageWorkErr = err
					break
				}
				// Fast-path skip long assets without valid semantic organization: under the canonical
				// representation rule they remain pending and must NEVER be prefix-truncated.
				if (!it.OrgValid || it.OrgSnapshot == "") && it.ContentBytes > core.MaxRawEmbeddingBytes {
					continue
				}
				if _, ok, _ := s.LookupPrecomputedVector(ctx, it.AssetID, it.Revision, it.PayloadDigest, it.OrgSnapshot, targetSpace); ok {
					continue
				}
				if candGen != "" {
					if v, err := s.CurrentOrganization(ctx, candGen, it.AssetID); err == nil && v.Revision == it.Revision && v.Snapshot == it.OrgSnapshot {
						if pd, pErr := s.PayloadDigest(ctx, it.AssetID, it.Revision); pErr == nil && pd == it.PayloadDigest {
							continue
						}
					}
				}
				if err := s.CheckRuntimeDiskFloor(); err != nil {
					pageWorkErr = err
					break
				}
				embIn, err := req.Live.ReadEmbeddingInput(ctx, it.AssetID, it.Revision)
				if err != nil {
					if errors.Is(err, boundedstore.ErrSessionRevoked) {
						pageWorkErr = err
						break
					}
					continue
				}
				if !embIn.Eligible {
					continue
				}
				pendingCount++
				if embIn.HasSemantic {
					pendingBytes += int64(len(embIn.Analysis.Summary))
				} else {
					pendingBytes += int64(len(embIn.RawShortText))
				}
				v, ok, err := core.EmbedCanonicalRepresentation(ctx, vec, embIn.HasSemantic, embIn.Analysis, embIn.RawShortText, embIn.ContentBytes)
				if err != nil || !ok {
					continue
				}
				if err := s.PutPrecomputedVector(ctx, it.AssetID, it.Revision, it.PayloadDigest, embIn.OrgSnapshot, targetSpace, v); err != nil {
					pageWorkErr = err
					break
				}
			}
			release()
			if pageWorkErr != nil {
				return pageWorkErr
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if pendingCount <= 16 && pendingBytes <= 256*1024 {
			return nil
		}
		if prevPending >= 0 && pendingCount >= prevPending {
			return boundedstore.ErrRebuildBusyRetryable
		}
		prevPending = pendingCount
	}
	return nil
}

func executeRegimeBFinalCatchUp(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, budget *resourcebudget.Budget) (boundedstore.UpgradeJournal, error) {
	finalID, err := upgradeHexID()
	if err != nil {
		return j, err
	}
	oldCandID := j.TargetID
	// Register sibling final_catchup copy in upgrade.json BEFORE MkdirAll!
	if err := j.RegisterCopy(boundedstore.UpgradeCopy{
		ID:    finalID,
		Role:  boundedstore.CopyRoleFinalCatchup,
		State: boundedstore.CopyStateAllocated,
	}); err != nil {
		return j, err
	}
	j.Phase = boundedstore.UpgradePhaseCatchingUp
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return j, err
	}
	if err := req.inject(boundedstore.UpgradePhaseCatchingUp); err != nil {
		return j, err
	}

	req.emit("catching_up", "正在构建终态追平库并收割预计算向量…")
	srcDir := filepath.Join(req.DataDir, "stores", j.SourceID)
	finalDir := filepath.Join(req.DataDir, "stores", finalID)
	candDB := filepath.Join(req.DataDir, "stores", oldCandID, "ownward.sqlite")

	digest, err := boundedstore.CopyQuiescentStore(ctx, srcDir, finalDir, budget, true)
	if err != nil {
		return j, err
	}
	j.SetCopySHA256(finalID, digest)

	// Open finalDir with AllowFormatUpgrade if format upgrade needed, harvest precomputed vectors from <oldCandID> if present, then finish transform!
	finalStore, err := boundedstore.Open(ctx, filepath.Join(finalDir, "ownward.sqlite"), boundedstore.Options{
		Budget:                budget,
		LockPath:              filepath.Join(req.DataDir, "runtime", "upgrade-stage.lock"),
		AllowFormatUpgrade:    slices.Contains(j.Reasons, ReasonFormatUpgrade),
		PauseMaintenance:      true,
		DeferForgetCompletion: true,
	})
	if err != nil {
		return j, err
	}
	if upgradeNeedsModelRebuild(j.Reasons, j.SourceContract, targetContract) {
		if _, statErr := os.Stat(candDB); statErr == nil {
			if _, err := finalStore.HarvestPrecomputedVectors(ctx, candDB, targetContract.VectorSpace); err != nil {
				_ = finalStore.Close()
				return j, err
			}
		}
	}
	if err := finalStore.Close(); err != nil {
		return j, err
	}

	finalJ := j
	finalJ.TargetID = finalID
	if err := transformTargetStore(ctx, req, finalJ, finalDir, manifest, targetContract, initial, budget); err != nil {
		return j, err
	}

	// Update journal atomically: TargetID = finalID, oldCand = deleting, isolation marker = finalID!
	j.TargetID = finalID
	j.SetCopyState(finalID, boundedstore.CopyStateReady)
	j.SetCopyState(oldCandID, boundedstore.CopyStateDeleting)
	j.Phase = boundedstore.UpgradePhaseVerifying
	if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.UpgradingMarkerFormat, finalID); err != nil {
		return j, err
	}
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return j, err
	}

	// Clean superseded candidate directory and mark deleted.
	if err := boundedstore.DeleteStoreCopyDir(req.DataDir, j.SourceID, oldCandID); err != nil {
		return j, err
	}
	j.SetCopyState(oldCandID, boundedstore.CopyStateDeleted)
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return j, err
	}
	return j, nil
}

func transformTargetStore(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, targetDir string, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, budget *resourcebudget.Budget) error {
	dbPath := filepath.Join(targetDir, "ownward.sqlite")
	s, err := boundedstore.Open(ctx, dbPath, boundedstore.Options{
		Budget:                budget,
		LockPath:              filepath.Join(req.DataDir, "runtime", "upgrade-stage.lock"),
		AllowFormatUpgrade:    slices.Contains(j.Reasons, ReasonFormatUpgrade),
		PauseMaintenance:      true,
		DeferForgetCompletion: true,
	})
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()

	relabelSpace := j.SourceContract.VectorSpace
	needsRelabel := slices.Contains(j.Reasons, ReasonCompatibleSpaceRelabel)
	needsRebuild := upgradeNeedsModelRebuild(j.Reasons, j.SourceContract, targetContract)
	if j.SourceFormat == 0 && targetContract.VectorSpace != "" {
		if _, curSpace, gErr := s.Generation(ctx); gErr == nil && curSpace != "" && curSpace != targetContract.VectorSpace {
			if embedding.CompatibleSpace(curSpace, targetContract.VectorSpace) {
				needsRelabel = true
				relabelSpace = curSpace
			} else {
				needsRebuild = true
			}
		}
	}

	if needsRelabel {
		if err := s.RelabelVectorSpace(ctx, relabelSpace, targetContract.VectorSpace); err != nil {
			return err
		}
	}

	if needsRebuild {
		vec, closeVec, err := req.openVector(manifest)
		if err != nil {
			return err
		}
		defer closeVec()
		scratch := filepath.Join(req.DataDir, "scratch")
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			return err
		}
		kernel := &core.StreamingAssets{
			Store:            s,
			Budget:           budget,
			Scratch:          scratch,
			DiskBytes:        256 * resourcebudget.MiB,
			Embedder:         vec,
			KernelGeneration: initial.ActiveKernelGeneration,
		}
		if _, err := kernel.Maintain(ctx, true); err != nil {
			return err
		}
		if err := s.PackAllVectors(ctx); err != nil {
			return err
		}
		// Drain maintenance inside isolated target so retired old generation is reclaimed before switch.
		if err := s.DrainMaintenance(ctx); err != nil {
			return err
		}
	} else if slices.Contains(j.Reasons, ReasonFormatUpgrade) {
		if err := s.PackAllVectors(ctx); err != nil {
			return err
		}
		if err := s.DrainMaintenance(ctx); err != nil {
			return err
		}
	}

	// Sanitize target BEFORE closing: removes controlled_copies, upgrade_sessions, rebuild_state,
	// sets storage_migration(id=j.TargetID, activated=1), updates audit identities & store_compat!
	if _, err := s.SanitizeUpgradeTarget(ctx, j.TargetID, initial, targetContract); err != nil {
		return err
	}
	if needsRebuild || slices.Contains(j.Reasons, ReasonFormatUpgrade) {
		if err := s.CompactIsolated(ctx); err != nil {
			return err
		}
	}
	closed = true
	return s.Close()
}

// adoptDesktopInstallActivation transitions a non-desktop journal (such as a CLI
// upgrade interrupted at publishing) into a full desktop_install commit boundary
// by adopting the desktop activation snapshot AND setting EntryState=pending so
// UpdateEntrypoints ALWAYS runs BEFORE /admit and rollback-source deletion (R15-2).
func adoptDesktopInstallActivation(req UpgradeRequest, j *boundedstore.UpgradeJournal, resolvedSystemID string) bool {
	if req.Activation.Kind == "desktop_install" && len(req.Activation.NewDesktopState) > 0 && (j.Activation.Kind != "desktop_install" || len(j.Activation.NewDesktopState) == 0) {
		j.Activation.Kind = "desktop_install"
		if j.Activation.NewExecutable == "" {
			j.Activation.NewExecutable = req.Activation.NewExecutable
		}
		if j.Activation.DesktopStatePath == "" {
			j.Activation.DesktopStatePath = req.Activation.DesktopStatePath
		}
		if len(j.Activation.OldDesktopState) == 0 {
			j.Activation.OldDesktopState = req.Activation.OldDesktopState
		}
		j.Activation.NewDesktopState = stampDesktopStateSystemID(req.Activation.NewDesktopState, resolvedSystemID)
		if len(j.Activation.PreexistingDesktopEntries) == 0 {
			j.Activation.PreexistingDesktopEntries = req.Activation.PreexistingDesktopEntries
		}
		if len(j.Activation.PreexistingDesktopBackups) == 0 {
			j.Activation.PreexistingDesktopBackups = req.Activation.PreexistingDesktopBackups
		}
		if j.EntryState == "" || j.EntryState == boundedstore.EntryStateNotApplicable {
			j.EntryState = boundedstore.EntryStatePending
		}
		return true
	}
	if resolvedSystemID != "" && len(j.Activation.NewDesktopState) > 0 {
		updated := stampDesktopStateSystemID(j.Activation.NewDesktopState, resolvedSystemID)
		if !bytes.Equal(updated, j.Activation.NewDesktopState) {
			j.Activation.NewDesktopState = updated
			return true
		}
	}
	return false
}

// finishUpgradeTail executes the unified verifying -> publishing -> activating -> admitting_handoff -> admit/commit sequence.
func finishUpgradeTail(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, l2 io.Closer, l3Ptr *io.Closer) (UpgradeResult, error) {
	resolvedSystemID := desktopStateSystemID(j.Activation.NewDesktopState)
	// 1. VERIFYING (while assets/manifest.json STILL holds upgrading-v1 and storage.json STILL points to SourceID!).
	if j.Phase == boundedstore.UpgradePhaseVerifying {
		req.emit("verifying", "正在隔离验证升级目标库…")
		if err := req.inject(boundedstore.UpgradePhaseVerifying); err != nil {
			return UpgradeResult{}, err
		}
		mode := req.ProductSemantics
		if mode == "" {
			mode = Collaborative
		}
		rt, vErr := openBoundedInternal(Request{
			DataDir:          req.DataDir,
			ProductSemantics: mode,
			VectorBundleDir:  req.VectorBundleDir,
		}, manifest, productionResourcesWithOverride(req), *l3Ptr, j.TargetID, true)
		if vErr != nil {
			if rErr := rollbackBeforePublish(ctx, req, j, l3Ptr); rErr != nil {
				return UpgradeResult{}, fmt.Errorf("升级目标库自检失败（%v），且自动回退未完整收口（操作日志已保留，可重试 ownward upgrade --rollback 续完）: %w", vErr, rErr)
			}
			return UpgradeResult{}, fmt.Errorf("升级目标库自检失败，已自动回退原库: %w", vErr)
		}
		// Verify recovered/upgraded system identity BEFORE publishing storage.json or updating entrypoints!
		actualSystemID := rt.UserControl().SystemID()
		if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
			_ = rt.Close()
			if rErr := rollbackBeforePublish(ctx, req, j, l3Ptr); rErr != nil {
				return UpgradeResult{}, fmt.Errorf("%v，且自动回退未完整收口（操作日志已保留）: %w", idErr, rErr)
			}
			return UpgradeResult{}, idErr
		}
		resolvedSystemID = actualSystemID
		j.Activation.NewDesktopState = stampDesktopStateSystemID(j.Activation.NewDesktopState, actualSystemID)
		// Verify active generation & capture SwitchBaselineBusinessSeq AFTER OpenControlAuthority completed!
		if targetContract.VectorSpace != "" {
			if _, sp, gErr := rt.Streaming().Store.Generation(ctx); gErr == nil && sp != "" && sp != targetContract.VectorSpace {
				_ = rt.Close()
				if rErr := rollbackBeforePublish(ctx, req, j, l3Ptr); rErr != nil {
					return UpgradeResult{}, fmt.Errorf("升级目标库向量空间自检不匹配 (%s != %s)，且自动回退未完整收口（操作日志已保留）: %w", sp, targetContract.VectorSpace, rErr)
				}
				return UpgradeResult{}, fmt.Errorf("升级目标库向量空间自检不匹配 (%s != %s)，已自动回退", sp, targetContract.VectorSpace)
			}
		}
		stamp, stErr := rt.Streaming().Store.StoreStamp(ctx)
		closeErr := rt.Close()
		if stErr != nil || closeErr != nil {
			baseErr := errors.Join(stErr, closeErr)
			if rErr := rollbackBeforePublish(ctx, req, j, l3Ptr); rErr != nil {
				return UpgradeResult{}, fmt.Errorf("读取目标库基线失败（%v），且自动回退未完整收口（操作日志已保留）: %w", baseErr, rErr)
			}
			return UpgradeResult{}, baseErr
		}
		j.SwitchBaselineBusinessSeq = stamp.BusinessWriteSeq
		j.Phase = boundedstore.UpgradePhasePublishing
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
	}

	// 2. PUBLISHING (atomic pointers flip while still holding L1, L2, L3!).
	if j.Phase == boundedstore.UpgradePhasePublishing {
		// R14-5: When resuming publishing directly (e.g., after publishing_between_pointers
		// crash), verify target SystemID strictly read-only BEFORE flipping storage.json
		// or adopting desktop entrypoints, so a mismatched bound entry fails closed!
		if resolvedSystemID == "" || strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
			actualSystemID, idReadErr := boundedstore.ReadStoreSystemID(ctx, req.DataDir, j.TargetID)
			if idReadErr != nil {
				return UpgradeResult{}, fmt.Errorf("核实待发布目标库体系身份失败: %w", idReadErr)
			}
			if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
				return UpgradeResult{}, idErr
			}
			resolvedSystemID = actualSystemID
		}
		if adoptDesktopInstallActivation(req, &j, resolvedSystemID) {
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		}
		req.emit("publishing", "正在原子切换活动存储指针…")
		if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.ActiveMarkerFormat, j.TargetID); err != nil {
			return UpgradeResult{}, err
		}
		if err := req.inject("publishing_between_pointers"); err != nil {
			return UpgradeResult{}, err
		}
		if err := boundedstore.WriteStoragePointer(req.DataDir, j.TargetID); err != nil {
			return UpgradeResult{}, err
		}
		j.SetCopyState(j.SourceID, boundedstore.CopyStateReady)
		j.SetCopyState(j.TargetID, boundedstore.CopyStateActive)
		j.Phase = boundedstore.UpgradePhaseActivating
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
	}

	// 3. ACTIVATING (Service probe -> Entrypoint update while admitting==false -> Admitting handoff -> AdmitLive!).
	if j.Phase == boundedstore.UpgradePhaseActivating {
		if resolvedSystemID == "" || strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
			if actualSystemID, idReadErr := boundedstore.ReadStoreSystemID(ctx, req.DataDir, j.TargetID); idReadErr == nil {
				if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
					return UpgradeResult{}, idErr
				}
				resolvedSystemID = actualSystemID
			} else if strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
				return UpgradeResult{}, fmt.Errorf("核实目标库体系身份失败: %w", idReadErr)
			}
		}
		if adoptDesktopInstallActivation(req, &j, resolvedSystemID) {
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		}
		// CLI with no running service and no desktop/managed entrypoints needs no live service admission.
		needsService := j.Activation.Kind == "desktop_install" || j.Activation.Kind == "managed_service" || j.Activation.WasServiceRunning
		if !needsService || req.Live == nil {
			if j.EntryState == boundedstore.EntryStatePending {
				if req.Live == nil {
					return UpgradeResult{}, errors.New("缺少服务控制客户端，无法完成入口更新与提交")
				}
				if err := req.Live.UpdateEntrypoints(ctx, &j); err != nil {
					_ = boundedstore.WriteUpgradeJournal(req.DataDir, j)
					return UpgradeResult{}, err
				}
				j.EntryState = boundedstore.EntryStateUpdated
			}
			j.Activation.ServiceHealthy = true
			j.Activation.Admitted = true
			if j.KeepRollback {
				j.Phase = boundedstore.UpgradePhaseActivated
				if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
					return UpgradeResult{}, err
				}
				return UpgradeResult{
					Status:              "activated",
					Phase:               j.Phase,
					OperationID:         j.ID,
					SystemID:            resolvedSystemID,
					Mode:                j.Mode,
					Reasons:             j.Reasons,
					Finalized:           false,
					RollbackAvailable:   true,
					PostWriteRollback:   isPostWriteRollbackEligible(j),
					RollbackSourceState: j.RollbackSourceState,
					EntryState:          j.EntryState,
					Message:             "升级已激活并保留观察期回退副本；确认无误后可执行 ownward upgrade --commit 回收旧源，或 --rollback 回退",
					Journal:             &j,
				}, nil
			}
			// Auto-commit cleanly under L1, L2, L3!
			res, err := finalizeOfflineCommit(ctx, req.DataDir, j)
			if err == nil && res.SystemID == "" {
				res.SystemID = resolvedSystemID
			}
			return res, err
		}

		// Release L3 so the new service can acquire L3 in probing mode (L1 + L2 remain held!).
		if l3Ptr != nil && *l3Ptr != nil {
			_ = (*l3Ptr).Close()
			*l3Ptr = nil
		}

		// Step A1: Start new service in probing mode (admitting == false -> 503 on all business/remote routes!).
		// Reconcile any surviving target probing service BEFORE spawning a duplicate process (R13-3).
		if !j.Activation.ServiceHealthy {
			liveProbe, probeErr := req.Live.ProbeStatus(ctx)
			if probeErr != nil {
				return UpgradeResult{}, probeErr
			}
			if liveProbe.Alive && liveProbe.Probing && !liveProbe.Admitting && liveProbe.ServiceIdentity != "" &&
				(liveProbe.CompositionIdentity == "" || liveProbe.CompositionIdentity == initial.ActiveComposition) {
				j.Activation.ServiceIdentity = liveProbe.ServiceIdentity
				j.Activation.ProbePID = liveProbe.PID
				j.Activation.ServiceHealthy = true
				if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
					return UpgradeResult{}, err
				}
			} else {
				req.emit("activating", "正在启动新版本服务并执行隔离健康探测（业务门禁暂未开放）…")
				svcID, pid, startErr := req.Live.StartProbingService(ctx, j.Activation.NewExecutable)
				if startErr != nil {
					stopErr := req.Live.StopProbingService(ctx)
					if stopErr != nil {
						return UpgradeResult{}, fmt.Errorf("新版本服务探测失败（%v），且停止探测服务失败（操作日志已保留）: %w", startErr, stopErr)
					}
					if rErr := rollbackZeroWriteAfterPublish(ctx, req, j); rErr != nil {
						return UpgradeResult{}, fmt.Errorf("新版本服务探测失败（%v），且自动回退未完整收口（操作日志已保留，可重试 ownward upgrade --rollback 续完）: %w", startErr, rErr)
					}
					return UpgradeResult{}, fmt.Errorf("新版本服务探测失败，已自动回退至原库与旧版本: %w", startErr)
				}
				if err := req.inject("activating_after_probe_before_healthy"); err != nil {
					return UpgradeResult{}, err
				}
				j.Activation.ServiceIdentity = svcID
				j.Activation.ProbePID = pid
				j.Activation.ServiceHealthy = true
				if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
					return UpgradeResult{}, err
				}
			}
		}

		// Step A2: Update desktop shortcuts/state or managed service registration BEFORE admitting == true!
		if j.EntryState == boundedstore.EntryStatePending {
			req.emit("activating", "正在更新产品入口与快捷方式…")
			if err := req.inject("activating_before_entry_update"); err != nil {
				_ = req.Live.StopProbingService(ctx)
				return UpgradeResult{}, err
			}
			if err := req.Live.UpdateEntrypoints(ctx, &j); err != nil {
				// Keep journal in activating / EntryState=pending / RollbackSourceState=retained (0 business writes!).
				_ = req.Live.StopProbingService(ctx)
				_ = boundedstore.WriteUpgradeJournal(req.DataDir, j)
				return UpgradeResult{}, fmt.Errorf("入口更新未完成（旧源已完整保留，可重试或 --rollback 回退）: %w", err)
			}
			j.EntryState = boundedstore.EntryStateUpdated
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		}

		// Step A3.1: Write-ownership handoff point -> admitting_handoff!
		j.Phase = boundedstore.UpgradePhaseAdmitting
		if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
			return UpgradeResult{}, err
		}
		if err := req.inject(boundedstore.UpgradePhaseAdmitting); err != nil {
			return UpgradeResult{}, err
		}
	}

	// 4. ADMITTING_HANDOFF: Live service is now sole writer of upgrade.json -> idempotent AdmitLive!
	if j.Phase == boundedstore.UpgradePhaseAdmitting {
		if req.Live == nil {
			return UpgradeResult{}, errors.New("缺少服务控制客户端，无法完成开放业务握手")
		}
		if resolvedSystemID == "" || strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
			if actualSystemID, idReadErr := boundedstore.ReadStoreSystemID(ctx, req.DataDir, j.TargetID); idReadErr == nil {
				if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
					return UpgradeResult{}, idErr
				}
				resolvedSystemID = actualSystemID
			} else if strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
				return UpgradeResult{}, fmt.Errorf("核实目标库体系身份失败: %w", idReadErr)
			}
		}
		// R15-2 / R16-2: If desktop_install adopts a CLI journal at admitting_handoff
		// (or EntryState is still pending), durably register the adopted activation
		// snapshot & EntryState transitions THROUGH the live service's upgradeJournalMu
		// (SyncActivationLive) BEFORE touching external entrypoints AND BEFORE AdmitLive,
		// so both failed-entry recovery and observation-window rollback see full metadata!
		if adopted := adoptDesktopInstallActivation(req, &j, resolvedSystemID); adopted || j.EntryState == boundedstore.EntryStatePending {
			j.EntryState = boundedstore.EntryStatePending
			if _, err := req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStatePending); err != nil {
				return UpgradeResult{}, fmt.Errorf("登记桌面入口接管状态失败（旧源已完整保留）: %w", err)
			}
			req.emit("activating", "正在更新产品入口与快捷方式…")
			if err := req.Live.UpdateEntrypoints(ctx, &j); err != nil {
				_, _ = req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStatePending)
				return UpgradeResult{}, fmt.Errorf("入口更新未完成（旧源已完整保留，可重试或 --rollback 回退）: %w", err)
			}
			j.EntryState = boundedstore.EntryStateUpdated
			if _, err := req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStateUpdated); err != nil {
				return UpgradeResult{}, fmt.Errorf("持久化入口更新完成状态失败（旧源已完整保留，可重试）: %w", err)
			}
		}
		req.emit("admitting", "正在向新版本服务发送幂等开放业务指令…")
		admitRes, err := req.Live.AdmitLive(ctx, j.ID, j.TargetID, j.Activation.ServiceIdentity)
		if err != nil {
			return UpgradeResult{}, fmt.Errorf("开放业务握手未确认（操作日志已保留，重跑即可幂等续接）: %w", err)
		}
		status := "committed"
		msg := "升级已完成、新服务已开放业务且旧副本已回收"
		if !admitRes.Finalized {
			status = "activated"
			msg = "升级已激活并开放业务（保留观察期回退副本）"
		}
		return UpgradeResult{
			Status:              status,
			Phase:               admitRes.Phase,
			OperationID:         j.ID,
			SystemID:            resolvedSystemID,
			Mode:                j.Mode,
			Reasons:             j.Reasons,
			Finalized:           admitRes.Finalized,
			RollbackAvailable:   admitRes.RollbackSourceState == boundedstore.RollbackStateRetained,
			PostWriteRollback:   isPostWriteRollbackEligible(j),
			RollbackSourceState: admitRes.RollbackSourceState,
			EntryState:          j.EntryState,
			Message:             msg,
			Admit:               &admitRes,
		}, nil
	}

	return UpgradeResult{}, fmt.Errorf("未知的升级尾阶段 %q", j.Phase)
}

func finalizeOfflineCommit(ctx context.Context, root string, j boundedstore.UpgradeJournal) (UpgradeResult, error) {
	j.Phase = boundedstore.UpgradePhaseCommitting
	if j.RollbackSourceState != boundedstore.RollbackStateDeleted {
		j.RollbackSourceState = boundedstore.RollbackStateDeleting
	}
	type copyTarget struct {
		id       string
		retained bool
	}
	var toDelete []copyTarget
	for i := range j.Copies {
		if j.Copies[i].ID == j.TargetID || j.Copies[i].State == boundedstore.CopyStateDeleted {
			continue
		}
		j.Copies[i].State = boundedstore.CopyStateDeleting
		toDelete = append(toDelete, copyTarget{
			id:       j.Copies[i].ID,
			retained: j.Copies[i].Role == boundedstore.CopyRoleSourceRetained || (j.SourceID != "" && j.Copies[i].ID == j.SourceID),
		})
	}
	if err := boundedstore.WriteUpgradeJournal(root, j); err != nil {
		return UpgradeResult{}, err
	}
	mutateJ := func(fn func(*boundedstore.UpgradeJournal) error) error {
		if err := fn(&j); err != nil {
			return err
		}
		return boundedstore.WriteUpgradeJournal(root, j)
	}
	for _, item := range toDelete {
		if err := boundedstore.DeleteUpgradeJournalCopyDir(ctx, root, j.TargetID, item.id, item.retained, false, mutateJ); err != nil {
			return UpgradeResult{}, err
		}
		if err := mutateJ(func(cur *boundedstore.UpgradeJournal) error {
			return cur.MarkCopyVerifiedDeleted(root, j.TargetID, item.id)
		}); err != nil {
			return UpgradeResult{}, err
		}
	}
	j.RollbackSourceState = boundedstore.RollbackStateDeleted
	resolvedSysID := desktopStateSystemID(j.Activation.NewDesktopState)
	if j.CanDeleteJournal(j.TargetID) {
		if err := boundedstore.RemoveUpgradeJournal(root); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{
			Status:              "committed",
			Phase:               "committed",
			OperationID:         j.ID,
			SystemID:            resolvedSysID,
			Mode:                j.Mode,
			Reasons:             j.Reasons,
			Finalized:           true,
			RollbackAvailable:   false,
			RollbackSourceState: boundedstore.RollbackStateDeleted,
			EntryState:          j.EntryState,
			Message:             "升级已完成并回收旧存储副本",
		}, nil
	}
	if err := boundedstore.WriteUpgradeJournal(root, j); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{
		Status:              "activated",
		Phase:               j.Phase,
		OperationID:         j.ID,
		SystemID:            resolvedSysID,
		Mode:                j.Mode,
		Reasons:             j.Reasons,
		Finalized:           false,
		RollbackAvailable:   false,
		RollbackSourceState: j.RollbackSourceState,
		EntryState:          j.EntryState,
		Message:             "旧副本已回收，仍有待完成入口收口项",
		Journal:             &j,
	}, nil
}

func requiresOldServiceRecovery(act boundedstore.UpgradeActivation) bool {
	return act.WasServiceRunning
}

// finishOldServiceRestartAndClearJournal is the SINGLE completion gate for
// pre-publish rollback, post-publish rollback, explicit cancel, and interrupted
// rollback recovery:
//   - If an old service must be restarted, it FIRST persists Phase=restoring_service
//     (preserving OldExecutable, WasServiceRunning, and entrypoint snapshots while
//     data rollback, copy deletion, and retired-v1 restoration are already verified),
//     THEN releases L3 so both legacy and new-protocol old binaries open cleanly,
//     and deletes upgrade.json ONLY AFTER RestartOldService returns nil!
//   - If req.Live is nil, OldExecutable is missing for an unmanaged service, or
//     RestartOldService fails, upgrade.json remains on disk with Phase=restoring_service
//     so recovery facts are NEVER silently discarded and a fresh session can complete
//     recovery cleanly.
// isUntouchedAdmittedTargetActiveUnderL3 proves under caller-held L3 that:
//  1. TargetID was already business-admitted (j.Activation.Admitted == true),
//  2. storage.json still points to TargetID,
//  3. assets/manifest.json is still retired-v1 pointing to TargetID (no isolation/pointer switch toward SourceID started),
//  4. Desktop/managed entrypoints were never reverted away from TargetID, and
//  5. stores/<TargetID>/ownward.sqlite inspects cleanly via native SQLite.
func isUntouchedAdmittedTargetActiveUnderL3(ctx context.Context, dataDir string, j boundedstore.UpgradeJournal) bool {
	if j.TargetID == "" || !j.Activation.Admitted {
		return false
	}
	ptrID, pErr := boundedstore.ReadStoragePointerID(dataDir)
	if pErr != nil || ptrID != j.TargetID {
		return false
	}
	mFmt, mID, mErr := boundedstore.ReadIsolationMarker(dataDir)
	if mErr != nil || mFmt != boundedstore.ActiveMarkerFormat || mID != j.TargetID {
		return false
	}
	if (j.Activation.Kind == "desktop_install" || j.Activation.Kind == "managed_service") && j.EntryState != boundedstore.EntryStateUpdated {
		return false
	}
	ins, insErr := boundedstore.InspectStoreCopy(ctx, dataDir, j.TargetID)
	return insErr == nil && ins.StructureValid
}

func restoreUntouchedAdmittedTargetUnderL3(ctx context.Context, dataDir string, j *boundedstore.UpgradeJournal) bool {
	if j == nil || !isUntouchedAdmittedTargetActiveUnderL3(ctx, dataDir, *j) {
		return false
	}
	j.Phase = boundedstore.UpgradePhaseActivated
	j.RollbackTargetID = ""
	return boundedstore.WriteUpgradeJournal(dataDir, *j) == nil
}

// isPostPublishRecoveryState reconciles the actual active storage.json pointer,
// durable recovery intent, and completed activation/entrypoint actions so every
// resume/cancel/rollback entrypoint shares one deterministic boundary between
// pre-publish cancellation and post-publish rollback.
func isPostPublishRecoveryState(dataDir string, j boundedstore.UpgradeJournal) (string, bool, error) {
	currentPtrID, ptrErr := boundedstore.ReadStoragePointerID(dataDir)
	if ptrErr != nil && !errors.Is(ptrErr, os.ErrNotExist) {
		return "", false, ptrErr
	}
	switch j.Phase {
	case boundedstore.UpgradePhaseActivating, boundedstore.UpgradePhaseAdmitting, boundedstore.UpgradePhaseActivated, boundedstore.UpgradePhaseCommitting:
		return currentPtrID, true, nil
	}
	if currentPtrID != "" && j.SourceID != "" && currentPtrID != j.SourceID {
		return currentPtrID, true, nil
	}
	if j.Activation.Admitted {
		return currentPtrID, true, nil
	}
	if j.Phase == boundedstore.UpgradePhaseRollingBack || j.Phase == boundedstore.UpgradePhaseRestoringService {
		if j.RollbackTargetID != "" && j.RollbackTargetID != j.SourceID {
			return currentPtrID, true, nil
		}
		if j.EntryState == boundedstore.EntryStateUpdated || j.Activation.ServiceHealthy {
			return currentPtrID, true, nil
		}
	}
	return currentPtrID, false, nil
}

func finishOldServiceRestartAndClearJournal(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, l3Ptr *io.Closer) error {
	activeID := j.RollbackTargetID
	if activeID == "" {
		activeID = j.SourceID
	}
	// Never report success or delete upgrade.json when storage.json points elsewhere or target store is unverified!
	_, postPublish, pCheckErr := isPostPublishRecoveryState(req.DataDir, j)
	if pCheckErr != nil {
		return pCheckErr
	}
	ptrID, ptrErr := boundedstore.ReadStoragePointerID(req.DataDir)
	if postPublish || !errors.Is(ptrErr, os.ErrNotExist) {
		if ptrErr != nil || ptrID != activeID {
			return fmt.Errorf("活动存储指针 %q 尚未切换至已核验目标库 %s，保留恢复日志: %v", ptrID, activeID, ptrErr)
		}
		if _, insErr := boundedstore.InspectStoreCopy(ctx, req.DataDir, activeID); insErr != nil {
			return fmt.Errorf("目标活动库 %s 尚未就绪或仍需独占恢复，保留恢复日志: %w", activeID, insErr)
		}
	}
	if !requiresOldServiceRecovery(j.Activation) {
		if err := boundedstore.RemoveUpgradeJournal(req.DataDir); err != nil {
			return err
		}
		if l3Ptr != nil && *l3Ptr != nil {
			_ = (*l3Ptr).Close()
			*l3Ptr = nil
		}
		return nil
	}
	j.Phase = boundedstore.UpgradePhaseRestoringService
	j.RollbackTargetID = activeID
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return err
	}
	// Release L3 BEFORE restarting the old service so it can acquire assets/.ownward.lock!
	if l3Ptr != nil && *l3Ptr != nil {
		_ = (*l3Ptr).Close()
		*l3Ptr = nil
	}
	if req.Live == nil {
		return errors.New("原资料与入口已恢复，但缺少服务控制客户端，无法自动重启原运行中的旧版本服务（恢复日志已保留；请经正式入口重试以收口）")
	}
	if st, err := req.Live.ProbeStatus(ctx); err == nil && st.Alive && !st.Probing && st.Admitting &&
		(st.CompositionIdentity == "" || j.SourceComposition == "" || st.CompositionIdentity == j.SourceComposition) {
		return boundedstore.RemoveUpgradeJournal(req.DataDir)
	}
	if j.Activation.Kind != "managed_service" && strings.TrimSpace(j.Activation.OldExecutable) == "" {
		return errors.New("原资料与入口已恢复，但恢复日志缺少旧版本服务可执行文件路径，无法自动重启旧服务（恢复日志已保留；请手动启动原版本服务后重试 ownward upgrade --rollback 以收口）")
	}
	if err := req.Live.RestartOldService(ctx, j.Activation.OldExecutable); err != nil {
		return fmt.Errorf("原资料与入口已恢复，但重启旧版本服务失败（恢复日志已保留，可重试 ownward upgrade --rollback 续完旧服务恢复）: %w", err)
	}
	return boundedstore.RemoveUpgradeJournal(req.DataDir)
}

// rollbackBeforePublish shares completeInterruptedRollback + finishOldServiceRestartAndClearJournal
// so pre-publish failure cleanup verifies SourceID, clears online sessions, removes candidate copies,
// restores retired-v1, and removes upgrade.json under the exact unified contract.
func rollbackBeforePublish(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, l3Ptr *io.Closer) error {
	j.Phase = boundedstore.UpgradePhaseRollingBack
	j.RollbackTargetID = j.SourceID
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return err
	}
	if err := completeInterruptedRollback(ctx, req, &j); err != nil {
		return err
	}
	return finishOldServiceRestartAndClearJournal(ctx, req, j, l3Ptr)
}

// rollbackZeroWriteAfterPublish reverses a published pointer flip before any
// business write occurred, obeying identical durable completion checks,
// verifying current durable facts (journal + live source copy + target zero-write)
// under L3 BEFORE modifying pointers or deleting target (R14-1), releasing L3
// BEFORE restarting the old service, and deleting upgrade.json ONLY AFTER
// RestartOldService succeeds.
func rollbackZeroWriteAfterPublish(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal) error {
	l3, err := acquireAssetsLockWait(ctx, req.DataDir, 15*time.Second)
	if err != nil {
		return err
	}
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()
	// Re-read authoritative upgrade.json under L3 rather than trusting caller cache.
	currentJ, readErr := boundedstore.ReadUpgradeJournal(req.DataDir)
	if readErr != nil {
		return fmt.Errorf("自动回退前核查升级日志失败，拒绝删除目标库: %w", readErr)
	}
	j = currentJ
	if j.RollbackSourceState == boundedstore.RollbackStateDeleted || j.RollbackSourceState == boundedstore.RollbackStateDeleting {
		return fmt.Errorf("回退源已处于 %s 状态，拒绝删除当前活动目标库 %s", j.RollbackSourceState, j.TargetID)
	}
	for _, c := range j.Copies {
		if c.ID == j.SourceID && (c.State == boundedstore.CopyStateDeleted || c.State == boundedstore.CopyStateDeleting) {
			return fmt.Errorf("回退源副本 %s 已处于 %s 状态，拒绝删除当前活动目标库 %s", j.SourceID, c.State, j.TargetID)
		}
	}
	// Verify current on-disk facts for BOTH target (no business writes) and source (usable SQLite).
	if targetIns, tErr := boundedstore.InspectStoreCopy(ctx, req.DataDir, j.TargetID); tErr == nil {
		if targetIns.Stamp.HasWriteSeq && targetIns.Stamp.BusinessWriteSeq > j.SwitchBaselineBusinessSeq {
			return fmt.Errorf("%w（目标库已产生业务写入 %d > %d，拒绝自动回退删除目标库）", ErrRollbackBlockedByPostSwitchWrites, targetIns.Stamp.BusinessWriteSeq, j.SwitchBaselineBusinessSeq)
		}
	}
	if _, srcErr := boundedstore.InspectStoreCopy(ctx, req.DataDir, j.SourceID); srcErr != nil && !errors.Is(srcErr, boundedstore.ErrNeedsExclusiveRecovery) {
		return fmt.Errorf("回退源库 %s 不可用，拒绝回写指针或删除当前目标库 %s: %w", j.SourceID, j.TargetID, srcErr)
	}
	j.Phase = boundedstore.UpgradePhaseRollingBack
	j.RollbackTargetID = j.SourceID
	if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
		return err
	}
	if err := completeInterruptedRollback(ctx, req, &j); err != nil {
		return err
	}
	return finishOldServiceRestartAndClearJournal(ctx, req, j, &l3)
}

func resumeUpgrade(ctx context.Context, req UpgradeRequest, j boundedstore.UpgradeJournal, manifest composition.Manifest, targetContract boundedstore.DataContract, initial contract.ControlState, liveStatus LiveServiceStatus) (UpgradeResult, error) {
	if j.Phase == boundedstore.UpgradePhaseActivated {
		return UpgradeResult{}, fmt.Errorf("存在未收口的上一次升级观察期（操作 %s）；请先执行 ownward upgrade --commit 确认回收，或 --rollback 回退", j.ID)
	}
	if j.Phase == boundedstore.UpgradePhaseRestoringService {
		var l2 io.Closer
		if req.Live != nil {
			var err error
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
		}
		if err := finishOldServiceRestartAndClearJournal(ctx, req, j, nil); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{Status: "rolled_back", Phase: "rolled_back", OperationID: j.ID, Finalized: true, Message: "已续完旧版本服务恢复并清净回退日志"}, nil
	}
	if j.Phase == boundedstore.UpgradePhaseRollingBack {
		var l2 io.Closer
		if req.Live != nil {
			var err error
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
			st, err := req.Live.ProbeStatus(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			if j.Activation.Kind == "managed_service" {
				if st.Alive && st.Probing {
					if err := req.Live.StopProbingService(ctx); err != nil {
						return UpgradeResult{}, err
					}
				} else if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else if st.Alive && !st.Managed {
				if st.Probing {
					if err := req.Live.StopProbingService(ctx); err != nil {
						return UpgradeResult{}, err
					}
				}
				if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
		}
		l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer func() {
			if l3 != nil {
				_ = l3.Close()
			}
		}()
		if err := completeInterruptedRollback(ctx, req, &j); err != nil {
			_ = restoreUntouchedAdmittedTargetUnderL3(ctx, req.DataDir, &j)
			return UpgradeResult{}, err
		}
		if err := finishOldServiceRestartAndClearJournal(ctx, req, j, &l3); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{Status: "rolled_back", Phase: "rolled_back", OperationID: j.ID, Finalized: true, Message: "已续完中断的回退操作，原资料与入口已恢复"}, nil
	}
	if j.Phase == boundedstore.UpgradePhaseCommitting {
		if liveStatus.Alive && req.Live != nil {
			res, err := req.Live.CommitLive(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			return UpgradeResult{Status: "committed", Phase: res.Phase, OperationID: j.ID, Finalized: res.Finalized, RollbackSourceState: res.RollbackSourceState, Admit: &res, Message: "已续完中断的旧源回收"}, nil
		}
		l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l3.Close()
		return finalizeOfflineCommit(ctx, req.DataDir, j)
	}

	if j.TargetComposition != initial.ActiveComposition {
		return UpgradeResult{}, fmt.Errorf("存在面向另一版本组合的未完成升级（%s，阶段 %s），请使用原版本续接或先执行 ownward upgrade --cancel", j.ID, j.Phase)
	}

	// Resume admitting_handoff (forward reconciliation even after probe crash / lost /admit response!).
	if j.Phase == boundedstore.UpgradePhaseAdmitting {
		if req.Live == nil {
			return UpgradeResult{}, errors.New("缺少服务控制客户端，无法续接开放业务")
		}
		l2, err := req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		// Re-probe under L2 to reconcile any surviving probe or admitting service.
		liveStatus, err = req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if liveStatus.Alive && liveStatus.Probing && !liveStatus.Admitting && liveStatus.ServiceIdentity != "" &&
			(liveStatus.CompositionIdentity == "" || liveStatus.CompositionIdentity == initial.ActiveComposition) {
			j.Activation.ServiceIdentity = liveStatus.ServiceIdentity
			j.Activation.ProbePID = liveStatus.PID
			j.Activation.ServiceHealthy = true
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		} else if !liveStatus.Alive {
			svcID, pid, err := req.Live.StartProbingService(ctx, j.Activation.NewExecutable)
			if err != nil {
				return UpgradeResult{}, err
			}
			j.Activation.ServiceIdentity = svcID
			j.Activation.ProbePID = pid
			j.Activation.ServiceHealthy = true
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		}
		return finishUpgradeTail(ctx, req, j, manifest, targetContract, initial, l2, nil)
	}

	// Resume activating (e.g. EntryState == pending after shortcut failure or crash before ServiceHealthy persisted).
	if j.Phase == boundedstore.UpgradePhaseActivating {
		if liveStatus.Alive && liveStatus.Admitting && req.Live != nil {
			resolvedSysID := desktopStateSystemID(j.Activation.NewDesktopState)
			if resolvedSysID == "" || strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
				if actualSystemID, idReadErr := boundedstore.ReadStoreSystemID(ctx, req.DataDir, j.TargetID); idReadErr == nil {
					if idErr := verifySystemIdentity(req, actualSystemID); idErr != nil {
						return UpgradeResult{}, idErr
					}
					resolvedSysID = actualSystemID
				} else if strings.TrimSpace(req.ExpectedSystemID) != "" || req.RequireInitializedIdentity {
					return UpgradeResult{}, fmt.Errorf("核实目标库体系身份失败: %w", idReadErr)
				}
			}
			adopted := adoptDesktopInstallActivation(req, &j, resolvedSysID)
			if adopted || j.EntryState == boundedstore.EntryStatePending {
				if adopted {
					if _, err := req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStatePending); err != nil {
						return UpgradeResult{}, err
					}
				}
				// Live service is already admitting; update OS entrypoints externally and persist via live service's upgradeJournalMu!
				if err := req.Live.UpdateEntrypoints(ctx, &j); err != nil {
					if adopted {
						_, _ = req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStatePending)
					}
					return UpgradeResult{}, err
				}
				var res boundedstore.AdmitResult
				var err error
				if adopted {
					res, err = req.Live.SyncActivationLive(ctx, j.ID, j.Activation, boundedstore.EntryStateUpdated)
				} else {
					res, err = req.Live.MarkEntryUpdatedLive(ctx, j.ID)
				}
				if err != nil {
					return UpgradeResult{}, err
				}
				st := "committed"
				if !res.Finalized {
					st = "activated"
				}
				return UpgradeResult{Status: st, Phase: res.Phase, OperationID: j.ID, SystemID: resolvedSysID, Finalized: res.Finalized, RollbackAvailable: res.RollbackSourceState == boundedstore.RollbackStateRetained, RollbackSourceState: res.RollbackSourceState, EntryState: boundedstore.EntryStateUpdated, Admit: &res, Message: "已补完产品入口更新并收口"}, nil
			}
		}
		var l2 io.Closer
		if req.Live != nil {
			var err error
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
			liveStatus, err = req.Live.ProbeStatus(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
		}
		if liveStatus.Alive && liveStatus.Probing && !liveStatus.Admitting && liveStatus.ServiceIdentity != "" &&
			(liveStatus.CompositionIdentity == "" || liveStatus.CompositionIdentity == initial.ActiveComposition) {
			j.Activation.ServiceIdentity = liveStatus.ServiceIdentity
			j.Activation.ProbePID = liveStatus.PID
			j.Activation.ServiceHealthy = true
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, j); err != nil {
				return UpgradeResult{}, err
			}
		} else if !liveStatus.Alive {
			j.Activation.ServiceHealthy = false
		}
		return finishUpgradeTail(ctx, req, j, manifest, targetContract, initial, l2, nil)
	}

	// Regime B online-to-offline boundary (R8-1 invariant):
	// NEVER fall through into Regime A when Mode == collaborative_online!
	// If source is still alive & not isolated, continue online prep; otherwise
	// ALWAYS acquire L2 -> stop -> L3 and run finishRegimeBQuiescentLocked so
	// revocation fence, source StoreStamp, and sibling final catch-up NEVER get skipped!
	if j.Mode == boundedstore.UpgradeModeCollaborativeOnline &&
		(j.Phase == boundedstore.UpgradePhaseCopying ||
			j.Phase == boundedstore.UpgradePhaseUpgrading ||
			j.Phase == boundedstore.UpgradePhasePrepared ||
			j.Phase == boundedstore.UpgradePhaseCatchingUp) {
		isolated := false
		if insCheck, iErr := boundedstore.InspectDeployment(ctx, req.DataDir); iErr == nil && insCheck.MarkerFormat == boundedstore.UpgradingMarkerFormat {
			isolated = true
		}
		if liveStatus.Alive && !liveStatus.Probing && !isolated && req.Live != nil &&
			(j.Phase == boundedstore.UpgradePhaseUpgrading || j.Phase == boundedstore.UpgradePhasePrepared) {
			return runRegimeBOnlineAndSwitch(ctx, req, j, manifest, targetContract, initial)
		}
		var l2 io.Closer
		if req.Live != nil {
			var err error
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
			st, err := req.Live.ProbeStatus(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			if j.Activation.Kind == "managed_service" {
				if st.Alive && st.Probing {
					if err := req.Live.StopProbingService(ctx); err != nil {
						return UpgradeResult{}, err
					}
				} else if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else if st.Alive && !st.Managed {
				if st.Probing {
					if err := req.Live.StopProbingService(ctx); err != nil {
						return UpgradeResult{}, err
					}
				}
				if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
		}
		l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer func() {
			if l3 != nil {
				_ = l3.Close()
			}
		}()
		return finishRegimeBQuiescentLocked(ctx, req, j, manifest, targetContract, initial, l2, &l3)
	}

	// Exclusive resume for Regime A or verifying/publishing.
	var l2 io.Closer
	if req.Live != nil {
		var err error
		l2, err = req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		st, err := req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if j.Activation.Kind == "managed_service" {
			if st.Alive && st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		} else if st.Alive && !st.Managed {
			if st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		} else if liveStatus.Alive && !liveStatus.Managed {
			if liveStatus.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		}
	}
	l3, err := acquireAssetsLockWait(ctx, req.DataDir, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()

	return runRegimeAFromLocked(ctx, req, j, manifest, targetContract, initial, l2, &l3)
}

// CancelUpgrade safely cancels a pre-switch upgrade, physically removes ALL
// registered non-active Copies[] (verifying ErrNotExist), restores
// assets/manifest.json to retired-v1 if isolated, and removes upgrade.json.
func CancelUpgrade(ctx context.Context, req UpgradeRequest) (UpgradeResult, error) {
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return UpgradeResult{}, err
	}
	req.DataDir = absData
	l1, err := acquireUpgradeLock(ctx, absData)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer l1.Close()

	j, err := boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		if h, hErr := boundedstore.ReadHandoverJournal(absData); hErr == nil {
			if h.Activation.Kind == "managed_service" && strings.TrimSpace(h.Activation.ServiceRoot) != "" {
				return UpgradeResult{}, fmt.Errorf("存在未完成的托管兼容版本切换（阶段 %s）；--cancel 不适用于兼容交接，请执行 ownward service-install --data-dir %s --upgrade 续接，或 --rollback 回退至原版本", h.Phase, h.Activation.ServiceRoot)
			}
			return UpgradeResult{}, fmt.Errorf("存在未完成的兼容版本切换（阶段 %s）；--cancel 不适用于兼容交接，请执行 ownward upgrade 续接完成，或 --rollback 回退至原版本", h.Phase)
		} else if !errors.Is(hErr, os.ErrNotExist) {
			return UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
		}
		return UpgradeResult{Status: "cancelled", Phase: "none", Finalized: true, Message: "当前没有进行中的升级操作"}, nil
	}
	if err != nil {
		return UpgradeResult{}, err
	}
	if j.Activation.Kind == "managed_service" && req.Activation.Kind != "managed_service" {
		return UpgradeResult{}, fmt.Errorf("此资料库存在未完成的系统托管服务升级（操作 %s，阶段 %s），请使用 ownward service-install --data-dir %s --cancel 办理取消", j.ID, j.Phase, j.Activation.ServiceRoot)
	}
	_, prePostPublish, ptrCheckErr := isPostPublishRecoveryState(absData, j)
	if ptrCheckErr != nil {
		return UpgradeResult{}, ptrCheckErr
	}
	if prePostPublish {
		return UpgradeResult{}, fmt.Errorf("升级已进入发布后阶段或发布后回退流程（阶段 %s），不能取消；请使用 --rollback 完成回退，或 --commit 确认新版本", j.Phase)
	}
	switch j.Phase {
	case boundedstore.UpgradePhaseIsolating, boundedstore.UpgradePhaseCopying, boundedstore.UpgradePhaseUpgrading, boundedstore.UpgradePhasePrepared, boundedstore.UpgradePhaseCatchingUp, boundedstore.UpgradePhaseVerifying, boundedstore.UpgradePhaseRollingBack:
	case boundedstore.UpgradePhaseRestoringService:
		var l2 io.Closer
		if req.Live != nil {
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
		}
		if err := finishOldServiceRestartAndClearJournal(ctx, req, j, nil); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{Status: "cancelled", Phase: "cancelled", OperationID: j.ID, Finalized: true, Message: "已续完取消后的旧版本服务恢复"}, nil
	default:
		return UpgradeResult{}, fmt.Errorf("升级已进入阶段 %s，不能取消，请使用 --rollback 或续接完成", j.Phase)
	}

	var l2 io.Closer
	if req.Live != nil {
		preSt, err := req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if preSt.Alive && preSt.Managed && req.Activation.Kind != "managed_service" {
			return UpgradeResult{}, errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --data-dir <服务根目录> --cancel 办理取消")
		}
		l2, err = req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		st, err := req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		// R12-2: Distinguish "not yet stopped" (pre-stop isolating journal with live admitting
		// source, no upgrading-v1 marker, and zero candidate copies on disk) from "already stopped"
		// or "unknown stop outcome", avoiding unnecessary disruption when nothing was stopped yet!
		if j.Phase == boundedstore.UpgradePhaseIsolating && j.SessionID == "" &&
			st.Alive && !st.Probing && st.Admitting &&
			(st.CompositionIdentity == "" || j.SourceComposition == "" || st.CompositionIdentity == j.SourceComposition) {
			markerIns, mErr := boundedstore.InspectDeployment(ctx, absData, boundedstore.InspectOptions{
				LiveInspect: func(c context.Context, _ string) (boundedstore.DeploymentInspection, bool, error) {
					return req.Live.InspectLive(c)
				},
			})
			noCopiesOnDisk := true
			for _, c := range j.Copies {
				if c.ID == j.SourceID {
					continue
				}
				if _, statErr := os.Stat(filepath.Join(absData, "stores", c.ID)); !errors.Is(statErr, os.ErrNotExist) {
					noCopiesOnDisk = false
					break
				}
			}
			if mErr == nil && markerIns.MarkerFormat != boundedstore.UpgradingMarkerFormat && noCopiesOnDisk {
				if err := boundedstore.RemoveUpgradeJournal(absData); err != nil {
					return UpgradeResult{}, err
				}
				return UpgradeResult{
					Status:      "cancelled",
					Phase:       "cancelled",
					OperationID: j.ID,
					Finalized:   true,
					Message:     "升级已在停服前取消，原版本服务保持运行且资料未修改",
				}, nil
			}
		}
		if req.Activation.Kind == "managed_service" {
			if st.Alive && st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		} else if st.Alive && !st.Managed {
			if st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		}
	}
	l3, err := acquireAssetsLockWait(ctx, absData, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()

	// Re-read journal and active storage pointer under held L3 so pre-publish vs post-publish
	// reconciliation cannot race with any prior publisher or rollback coordinator.
	j, err = boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		return UpgradeResult{Status: "cancelled", Phase: "none", Finalized: true, Message: "当前没有进行中的升级操作"}, nil
	}
	if err != nil {
		return UpgradeResult{}, err
	}
	_, underLockPostPublish, ptrErr := isPostPublishRecoveryState(absData, j)
	if ptrErr != nil {
		return UpgradeResult{}, ptrErr
	}
	if underLockPostPublish {
		return UpgradeResult{}, fmt.Errorf("升级已进入发布后阶段或发布后回退流程（阶段 %s），不能取消；请使用 --rollback 完成回退，或 --commit 确认新版本", j.Phase)
	}

	j.Phase = boundedstore.UpgradePhaseRollingBack
	j.RollbackTargetID = j.SourceID
	if err := boundedstore.WriteUpgradeJournal(absData, j); err != nil {
		return UpgradeResult{}, err
	}
	if err := completeInterruptedRollback(ctx, req, &j); err != nil {
		return UpgradeResult{}, err
	}
	if err := finishOldServiceRestartAndClearJournal(ctx, req, j, &l3); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{
		Status:      "cancelled",
		Phase:       "cancelled",
		OperationID: j.ID,
		Finalized:   true,
		Message:     "升级已取消，全部候选副本已清净且原资料入口已恢复",
	}, nil
}

// CommitUpgrade finalizes an activated observation window (delegating to live
// service's upgradeJournalMu if alive, or committing under L1->L2->L3 if stopped).
func CommitUpgrade(ctx context.Context, req UpgradeRequest) (UpgradeResult, error) {
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return UpgradeResult{}, err
	}
	req.DataDir = absData
	l1, err := acquireUpgradeLock(ctx, absData)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer l1.Close()

	j, err := boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		if h, hErr := boundedstore.ReadHandoverJournal(absData); hErr == nil {
			if h.Activation.Kind == "managed_service" && strings.TrimSpace(h.Activation.ServiceRoot) != "" {
				return UpgradeResult{}, fmt.Errorf("存在未完成的托管兼容版本切换（阶段 %s）；兼容切换无观察期不适用 --commit，请执行 ownward service-install --data-dir %s --upgrade 完成向前收口，或 --rollback 回退至原版本", h.Phase, h.Activation.ServiceRoot)
			}
			return UpgradeResult{}, fmt.Errorf("存在未完成的兼容版本切换（阶段 %s）；兼容切换无观察期不适用 --commit，请执行 ownward upgrade 完成向前收口，或 --rollback 回退至原版本", h.Phase)
		} else if !errors.Is(hErr, os.ErrNotExist) {
			return UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
		}
		return UpgradeResult{Status: "committed", Phase: "committed", Finalized: true, RollbackSourceState: boundedstore.RollbackStateDeleted, Message: "观察期已结束，无待回收副本"}, nil
	}
	if err != nil {
		return UpgradeResult{}, err
	}
	if j.Phase != boundedstore.UpgradePhaseActivated && j.Phase != boundedstore.UpgradePhaseCommitting && j.Phase != boundedstore.UpgradePhaseRollingBack {
		return UpgradeResult{}, fmt.Errorf("升级处于阶段 %s，尚未进入可提交确认状态", j.Phase)
	}

	if req.Live != nil && j.Phase != boundedstore.UpgradePhaseRollingBack {
		st, err := req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if st.Alive {
			res, err := req.Live.CommitLive(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			return UpgradeResult{
				Status:              "committed",
				Phase:               res.Phase,
				OperationID:         j.ID,
				Finalized:           res.Finalized,
				RollbackSourceState: res.RollbackSourceState,
				Admit:               &res,
				Message:             "升级已确认提交，旧源副本已回收",
			}, nil
		}
	}

	if req.Live != nil {
		l2, err := req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		if j.Phase == boundedstore.UpgradePhaseRollingBack {
			if st, sErr := req.Live.ProbeStatus(ctx); sErr == nil && st.Alive && st.Probing {
				_ = req.Live.StopProbingService(ctx)
			}
		}
	}
	l3, err := acquireAssetsLockWait(ctx, absData, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, err
	}
	closedL3 := false
	defer func() {
		if !closedL3 {
			_ = l3.Close()
		}
	}()
	// Re-read journal AFTER acquiring L3 (in case finishForget already finalized before shutdown!).
	j, err = boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		return UpgradeResult{Status: "committed", Phase: "committed", Finalized: true, RollbackSourceState: boundedstore.RollbackStateDeleted, Message: "观察期已因遗忘或提交自动收口"}, nil
	}
	if err != nil {
		return UpgradeResult{}, err
	}
	fromAbortedRollback := false
	if j.Phase == boundedstore.UpgradePhaseRollingBack {
		if !restoreUntouchedAdmittedTargetUnderL3(ctx, absData, &j) {
			return UpgradeResult{}, fmt.Errorf("升级处于阶段 %s，且回退切换已启动或目标库未处于已准入活动状态，不能转为提交；请修复回退源后续接回退", j.Phase)
		}
		fromAbortedRollback = true
	} else if j.Phase != boundedstore.UpgradePhaseActivated && j.Phase != boundedstore.UpgradePhaseCommitting {
		return UpgradeResult{}, fmt.Errorf("升级处于阶段 %s，尚未进入可提交确认状态", j.Phase)
	}
	res, commitErr := finalizeOfflineCommit(ctx, absData, j)
	if fromAbortedRollback && req.Live != nil && (j.Activation.WasServiceRunning || j.Activation.Kind == "managed_service") {
		closedL3 = true
		_ = l3.Close()
		if st, sErr := req.Live.ProbeStatus(ctx); sErr == nil && !st.Alive {
			if svcID, _, startErr := req.Live.StartProbingService(ctx, j.Activation.NewExecutable); startErr == nil {
				if _, admitErr := req.Live.AdmitLive(ctx, "", j.TargetID, svcID); admitErr != nil {
					_ = req.Live.StopProbingService(ctx)
					if commitErr == nil {
						return res, fmt.Errorf("新版本已恢复可用但重启服务开放业务失败: %w", admitErr)
					}
				}
			} else if commitErr == nil {
				return res, fmt.Errorf("新版本已恢复可用但重启服务失败: %w", startErr)
			}
		}
	}
	return res, commitErr
}

func isPostWriteRollbackEligible(j boundedstore.UpgradeJournal) bool {
	if j.SourceFormat != j.TargetFormat {
		return false
	}
	if j.SourceContract.StorageFormat != j.TargetContract.StorageFormat ||
		j.SourceContract.AssetSchema != j.TargetContract.AssetSchema ||
		j.SourceContract.OwnerWorkSchema != j.TargetContract.OwnerWorkSchema ||
		j.SourceContract.DerivedSchema != j.TargetContract.DerivedSchema ||
		j.SourceContract.DerivedLayout != j.TargetContract.DerivedLayout {
		return false
	}
	if j.SourceContract.VectorSpace == j.TargetContract.VectorSpace {
		return true
	}
	return embedding.BidirectionalCompatibleSpace(j.SourceContract.VectorSpace, j.TargetContract.VectorSpace)
}

// RollbackUpgrade executes honest, strictly verified rollback:
//   - Performs ALL read-only refusal checks BEFORE stopping any live service
//     (so invalid/no-window/irreversible-write rollback requests NEVER disrupt
//     a healthy running service).
//   - Only after read-only pre-flight passes: L1 -> L2 -> stop -> L3 -> re-verify.
//   - If a TOCTOU change after stop forces refusal or candidate build fails,
//     releases L3 and restores the healthy target service before returning error.
//   - NEVER relies on Admitted==false alone: always checks RollbackSourceState
//     AND compares actual <target-id> business_write_seq against SwitchBaselineBusinessSeq!
//   - Zero business writes -> instant 100% lossless rollback to untouched SourceID.
//   - Post-switch business writes -> permitted ONLY when format/schema/layout
//     are identical AND BidirectionalCompatibleSpace holds (reverse relabel in
//     registered sibling <rollback-id>); otherwise fails closed with
//     ErrRollbackBlockedByPostSwitchWrites!
func RollbackUpgrade(ctx context.Context, req UpgradeRequest) (UpgradeResult, error) {
	absData, err := requireAbsolute("数据目录", req.DataDir)
	if err != nil {
		return UpgradeResult{}, err
	}
	req.DataDir = absData
	l1, err := acquireUpgradeLock(ctx, absData)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer l1.Close()

	// Step 0: Strictly read-only pre-flight checks BEFORE acquiring L2 or stopping ANY live service!
	var preLive LiveServiceStatus
	var preInspectOpts boundedstore.InspectOptions
	if req.Live != nil {
		var probeErr error
		preLive, probeErr = req.Live.ProbeStatus(ctx)
		if probeErr != nil {
			return UpgradeResult{}, probeErr
		}
		if preLive.Alive && preLive.Managed && req.Activation.Kind != "managed_service" {
			return UpgradeResult{}, errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --data-dir <服务根目录> --rollback（或 ownward upgrade --data-dir <资料目录> --rollback）办理回退")
		}
		preInspectOpts.LiveInspect = func(c context.Context, _ string) (boundedstore.DeploymentInspection, bool, error) {
			return req.Live.InspectLive(c)
		}
	}

	preJ, err := boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		// Check whether an interrupted compatible handover rollback / service recovery exists.
		if h, hErr := boundedstore.ReadHandoverJournal(absData); hErr == nil {
			if h.Activation.Kind == "managed_service" && req.Activation.Kind != "managed_service" {
				return UpgradeResult{}, fmt.Errorf("此资料库存在未完成的系统托管服务兼容切换（阶段 %s），请使用 ownward service-install --data-dir %s --rollback 办理回退", h.Phase, h.Activation.ServiceRoot)
			}
			if h.TargetAdmitted {
				return UpgradeResult{}, fmt.Errorf("%w（目标版本已生效，不能回退兼容切换；可执行 ownward upgrade 向前收口）", ErrRollbackBlockedByPostSwitchWrites)
			}
			if preLive.Alive && !preLive.Probing && preLive.Admitting &&
				(h.TargetComposition == "" || preLive.CompositionIdentity == "" || preLive.CompositionIdentity == h.TargetComposition) &&
				(h.Activation.ServiceIdentity == "" || preLive.ServiceIdentity == "" || preLive.ServiceIdentity == h.Activation.ServiceIdentity) {
				return UpgradeResult{}, errors.New("目标版本已开放业务并完成兼容切换，无法回退；运行中的服务保持不变")
			}
			var l2 io.Closer
			if req.Live != nil {
				l2, err = req.Live.AcquireServiceLock(ctx)
				if err != nil {
					return UpgradeResult{}, err
				}
				defer l2.Close()
			}
			if h.Phase != boundedstore.UpgradePhaseRestoringService && h.StoreTouched && h.StoreID != "" {
				l3Check, cErr := acquireAssetsLockWait(ctx, absData, 15*time.Second)
				if cErr == nil {
					insCheck, iErr := boundedstore.InspectDeployment(ctx, absData, boundedstore.InspectOptions{LockHeld: true})
					_ = l3Check.Close()
					if iErr == nil {
						admittedFact := h.Activation.ServiceIdentity != "" &&
							insCheck.StoreCompat["last_handover_service"] == h.Activation.ServiceIdentity &&
							insCheck.StoreCompat["last_handover_admitted"] == "true"
						hasBiz := h.HasBaselineBusinessSeq && insCheck.Stamp.HasWriteSeq && insCheck.Stamp.BusinessWriteSeq > h.BaselineBusinessWriteSeq
						if admittedFact || hasBiz {
							return UpgradeResult{}, fmt.Errorf("%w（目标版本已生效，不能回退兼容切换；可执行 ownward upgrade 向前收口）", ErrRollbackBlockedByPostSwitchWrites)
						}
					}
				}
			}
			if err := completeHandoverRollback(ctx, req, h); err != nil {
				return UpgradeResult{}, err
			}
			return UpgradeResult{
				Status:    "rolled_back",
				Phase:     "rolled_back",
				Finalized: true,
				Message:   "已回退未完成的兼容版本切换，原版本资料、入口与服务已恢复",
			}, nil
		} else if !errors.Is(hErr, os.ErrNotExist) {
			return UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
		}
		if preLive.Alive {
			return UpgradeResult{}, errors.New("当前没有可用的升级回退点，无法回退；运行中的服务保持不变")
		}
		return UpgradeResult{}, errors.New("当前没有可用的升级回退点，无法回退；资料保持不变")
	}
	if err != nil {
		return UpgradeResult{}, err
	}
	if preJ.Activation.Kind == "managed_service" && req.Activation.Kind != "managed_service" {
		return UpgradeResult{}, fmt.Errorf("此资料库存在系统托管服务升级记录（操作 %s，阶段 %s），请使用 ownward service-install --data-dir %s --rollback 办理回退", preJ.ID, preJ.Phase, preJ.Activation.ServiceRoot)
	}
	if preJ.Phase == boundedstore.UpgradePhaseRestoringService {
		var l2 io.Closer
		if req.Live != nil {
			l2, err = req.Live.AcquireServiceLock(ctx)
			if err != nil {
				return UpgradeResult{}, err
			}
			defer l2.Close()
		}
		if err := finishOldServiceRestartAndClearJournal(ctx, req, preJ, nil); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{Status: "rolled_back", Phase: "rolled_back", OperationID: preJ.ID, Finalized: true, Message: "已续完旧版本服务恢复并清净回退日志"}, nil
	}
	if preJ.Phase != boundedstore.UpgradePhaseRollingBack {
		switch preJ.Phase {
		case boundedstore.UpgradePhaseActivating, boundedstore.UpgradePhaseAdmitting, boundedstore.UpgradePhaseActivated:
		default:
			return UpgradeResult{}, fmt.Errorf("当前升级阶段（%s）不支持回退；切换前请使用 --cancel", preJ.Phase)
		}
		if preJ.RollbackSourceState != boundedstore.RollbackStateRetained {
			return UpgradeResult{}, errors.New("旧源回退副本已回收或因遗忘清理，无法回退")
		}
		srcDB := filepath.Join(absData, "stores", preJ.SourceID, "ownward.sqlite")
		if _, err := os.Stat(srcDB); err != nil {
			return UpgradeResult{}, fmt.Errorf("旧源副本缺失，无法回退: %w", err)
		}
		if preIns, iErr := boundedstore.InspectDeployment(ctx, absData, preInspectOpts); iErr == nil {
			if preIns.HasPendingForget {
				return UpgradeResult{}, errors.New("当前库存在未完成的遗忘操作，拒绝回退以防复活已遗忘内容")
			}
			if preIns.Stamp.BusinessWriteSeq > preJ.SwitchBaselineBusinessSeq && !isPostWriteRollbackEligible(preJ) {
				return UpgradeResult{}, fmt.Errorf("%w（切换后已产生 %d 笔业务写入，且涉及不可逆格式/布局/向量空间变更；当前服务与资料保持健康可用，可执行 --commit 回收旧源）",
					ErrRollbackBlockedByPostSwitchWrites, preIns.Stamp.BusinessWriteSeq-preJ.SwitchBaselineBusinessSeq)
			}
		}
	}

	// Step 1: Read-only pre-flight passed -> acquire L2, stop running service, acquire L3, re-verify!
	var l2 io.Closer
	wasLiveTarget := false
	if req.Live != nil {
		l2, err = req.Live.AcquireServiceLock(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		defer l2.Close()
		st, err := req.Live.ProbeStatus(ctx)
		if err != nil {
			return UpgradeResult{}, err
		}
		if req.Activation.Kind == "managed_service" {
			if st.Alive && st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else {
				if st.Alive {
					wasLiveTarget = true
				}
				if err := req.Live.StopUnmanaged(ctx); err != nil {
					return UpgradeResult{}, err
				}
			}
		} else if st.Alive && !st.Managed {
			if st.Probing {
				if err := req.Live.StopProbingService(ctx); err != nil {
					return UpgradeResult{}, err
				}
			} else {
				wasLiveTarget = true
			}
			if err := req.Live.StopUnmanaged(ctx); err != nil {
				return UpgradeResult{}, err
			}
		}
	}
	l3, err := acquireAssetsLockWait(ctx, absData, 30*time.Second)
	if err != nil {
		return UpgradeResult{}, err
	}
	defer func() {
		if l3 != nil {
			_ = l3.Close()
		}
	}()

	restoreTargetOnRefusal := func(targetStoreID, targetExe string, cause error) error {
		if l3 != nil {
			_ = l3.Close()
			l3 = nil
		}
		if !wasLiveTarget || req.Live == nil {
			return cause
		}
		svcID, _, startErr := req.Live.StartProbingService(ctx, targetExe)
		if startErr != nil {
			_ = req.Live.StopProbingService(ctx)
			return fmt.Errorf("%w（且恢复目标服务失败：%v）", cause, startErr)
		}
		if _, admitErr := req.Live.AdmitLive(ctx, "", targetStoreID, svcID); admitErr != nil {
			_ = req.Live.StopProbingService(ctx)
			return fmt.Errorf("%w（且恢复目标服务开放业务失败：%v）", cause, admitErr)
		}
		return cause
	}

	// Re-read upgrade.json AFTER acquiring L3 (serialized with live service's finishForget!).
	j, err := boundedstore.ReadUpgradeJournal(absData)
	if errors.Is(err, os.ErrNotExist) {
		return UpgradeResult{}, restoreTargetOnRefusal(preJ.TargetID, preJ.Activation.NewExecutable, errors.New("观察期已结束（已提交或因遗忘操作自动清理旧源），无法回退"))
	}
	if err != nil {
		return UpgradeResult{}, restoreTargetOnRefusal(preJ.TargetID, preJ.Activation.NewExecutable, err)
	}
	if j.Phase == boundedstore.UpgradePhaseRollingBack {
		if err := completeInterruptedRollback(ctx, req, &j); err != nil {
			if restoreUntouchedAdmittedTargetUnderL3(ctx, absData, &j) {
				return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
			}
			return UpgradeResult{}, err
		}
		if err := finishOldServiceRestartAndClearJournal(ctx, req, j, &l3); err != nil {
			return UpgradeResult{}, err
		}
		return UpgradeResult{Status: "rolled_back", Phase: "rolled_back", OperationID: j.ID, Finalized: true, Message: "已续完回退，原资料已恢复"}, nil
	}
	switch j.Phase {
	case boundedstore.UpgradePhaseActivating, boundedstore.UpgradePhaseAdmitting, boundedstore.UpgradePhaseActivated:
	default:
		return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, fmt.Errorf("当前升级阶段（%s）不支持回退；切换前请使用 --cancel", j.Phase))
	}
	if j.RollbackSourceState != boundedstore.RollbackStateRetained {
		return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, errors.New("旧源回退副本已回收或因遗忘清理，无法回退"))
	}
	srcDB := filepath.Join(absData, "stores", j.SourceID, "ownward.sqlite")
	if _, err := os.Stat(srcDB); err != nil {
		return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, fmt.Errorf("旧源副本缺失，无法回退: %w", err))
	}

	// Authoritative re-inspection under L3 (catches any TOCTOU write right before StopUnmanaged!).
	targetIns, err := boundedstore.InspectDeployment(ctx, absData, boundedstore.InspectOptions{LockHeld: true})
	if err != nil {
		return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
	}
	if targetIns.HasPendingForget {
		return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, errors.New("当前库存在未完成的遗忘操作，拒绝回退以防复活已遗忘内容"))
	}
	hasPostSwitchWrites := targetIns.Stamp.BusinessWriteSeq > j.SwitchBaselineBusinessSeq

	rollbackTargetID := j.SourceID
	if hasPostSwitchWrites {
		if !isPostWriteRollbackEligible(j) {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, fmt.Errorf("%w（切换后已产生 %d 笔业务写入，且涉及不可逆格式/布局/向量空间变更；当前库保持健康可用，可执行 --commit 回收旧源）",
				ErrRollbackBlockedByPostSwitchWrites, targetIns.Stamp.BusinessWriteSeq-j.SwitchBaselineBusinessSeq))
		}
		// Build lossless reverse-relabeled sibling copy <rollback-id> preserving ALL post-switch writes & revocations!
		budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		rbID, err := upgradeHexID()
		if err != nil {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		// Register rollback_candidate in upgrade.json.Copies BEFORE MkdirAll!
		if err := j.RegisterCopy(boundedstore.UpgradeCopy{
			ID:    rbID,
			Role:  boundedstore.CopyRoleRollbackCandidate,
			State: boundedstore.CopyStateAllocated,
		}); err != nil {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		if err := boundedstore.WriteUpgradeJournal(absData, j); err != nil {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		cleanupFailedRollbackCopy := func() {
			if boundedstore.DeleteStoreCopyDir(absData, j.TargetID, rbID) == nil {
				j.SetCopyState(rbID, boundedstore.CopyStateDeleted)
				_ = boundedstore.WriteUpgradeJournal(absData, j)
			}
		}
		rbDir := filepath.Join(absData, "stores", rbID)
		targetDir := filepath.Join(absData, "stores", j.TargetID)
		digest, err := boundedstore.CopyQuiescentStore(ctx, targetDir, rbDir, budget, false)
		if err != nil {
			cleanupFailedRollbackCopy()
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		j.SetCopySHA256(rbID, digest)

		rbStore, err := boundedstore.Open(ctx, filepath.Join(rbDir, "ownward.sqlite"), boundedstore.Options{
			Budget:                budget,
			LockPath:              filepath.Join(absData, "runtime", "upgrade-stage.lock"),
			AllowFormatUpgrade:    false,
			PauseMaintenance:      true,
			DeferForgetCompletion: true,
		})
		if err != nil {
			cleanupFailedRollbackCopy()
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		var rbErr error
		if j.SourceContract.VectorSpace != j.TargetContract.VectorSpace {
			rbErr = rbStore.RelabelVectorSpace(ctx, j.TargetContract.VectorSpace, j.SourceContract.VectorSpace)
		}
		if rbErr == nil {
			srcInitial := contract.ControlState{
				Schema:                 contract.ControlStateSchema,
				Revision:               1,
				ActiveComposition:      j.SourceComposition,
				ActiveKernelGeneration: j.SourceKernelGeneration,
			}
			_, rbErr = rbStore.SanitizeUpgradeTarget(ctx, rbID, srcInitial, j.SourceContract)
		}
		rbErr = errors.Join(rbErr, rbStore.Close())
		if rbErr != nil {
			cleanupFailedRollbackCopy()
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, rbErr)
		}
		j.SetCopyState(rbID, boundedstore.CopyStateReady)
		rollbackTargetID = rbID
	}

	j.Phase = boundedstore.UpgradePhaseRollingBack
	j.RollbackTargetID = rollbackTargetID
	if err := boundedstore.WriteUpgradeJournal(absData, j); err != nil {
		return UpgradeResult{}, err
	}
	if err := completeInterruptedRollback(ctx, req, &j); err != nil {
		if restoreUntouchedAdmittedTargetUnderL3(ctx, absData, &j) {
			return UpgradeResult{}, restoreTargetOnRefusal(j.TargetID, j.Activation.NewExecutable, err)
		}
		return UpgradeResult{}, err
	}
	if err := finishOldServiceRestartAndClearJournal(ctx, req, j, &l3); err != nil {
		return UpgradeResult{}, err
	}
	return UpgradeResult{
		Status:      "rolled_back",
		Phase:       "rolled_back",
		OperationID: j.ID,
		Finalized:   true,
		Message:     "已安全回退至升级前版本（零数据丢失）",
	}, nil
}

// completeInterruptedRollback reconciles the actual active pointer and recovery
// intent under caller-held L3, verifies and recovers the destination store via
// native SQLite (using a journal-registered probe copy when exclusive recovery
// is required) and clears any online session BEFORE switching storage.json,
// restoring entrypoints, or deleting any previously active copy.
func completeInterruptedRollback(ctx context.Context, req UpgradeRequest, j *boundedstore.UpgradeJournal) error {
	activeID := j.RollbackTargetID
	if activeID == "" {
		activeID = j.SourceID
	}
	currentPtrID, postPublish, ptrErr := isPostPublishRecoveryState(req.DataDir, *j)
	if ptrErr != nil {
		return ptrErr
	}
	if j.SessionID != "" && activeID == j.SourceID {
		if revPath, rErr := boundedstore.SessionRevokedPath(req.DataDir, j.SessionID); rErr == nil {
			_ = os.WriteFile(revPath, []byte("deleted\n"), 0o600)
		}
	}
	budget, bErr := resourcebudget.New(8*resourcebudget.MiB, 2*resourcebudget.MiB)
	if bErr != nil {
		return bErr
	}

	deleteNonActiveCopies := func() error {
		type copyTarget struct {
			id       string
			retained bool
		}
		var targets []copyTarget
		for i := range j.Copies {
			if j.Copies[i].ID == activeID || j.Copies[i].State == boundedstore.CopyStateDeleted {
				continue
			}
			targets = append(targets, copyTarget{
				id:       j.Copies[i].ID,
				retained: j.Copies[i].Role == boundedstore.CopyRoleSourceRetained || (j.SourceID != "" && j.Copies[i].ID == j.SourceID),
			})
		}
		mutateJ := func(fn func(*boundedstore.UpgradeJournal) error) error {
			if err := fn(j); err != nil {
				return err
			}
			return boundedstore.WriteUpgradeJournal(req.DataDir, *j)
		}
		for _, item := range targets {
			j.SetCopyState(item.id, boundedstore.CopyStateDeleting)
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, *j); err != nil {
				return err
			}
			if err := boundedstore.DeleteUpgradeJournalCopyDir(ctx, req.DataDir, activeID, item.id, item.retained, false, mutateJ); err != nil {
				return err
			}
			if err := j.MarkCopyVerifiedDeleted(req.DataDir, activeID, item.id); err != nil {
				return err
			}
			if err := boundedstore.WriteUpgradeJournal(req.DataDir, *j); err != nil {
				return err
			}
		}
		if !j.AllNonActiveCopiesDeleted(activeID) {
			return errors.New("仍有未删除的非活动副本，保留升级日志")
		}
		return nil
	}

	if !postPublish {
		// Pre-publish cancel / failure: SourceID was never displaced from storage.json;
		// remove unpublished candidate copies first, then clear online session & verify active source if present.
		if err := deleteNonActiveCopies(); err != nil {
			return err
		}
		if j.SessionID != "" && activeID == j.SourceID {
			if err := boundedstore.ClearUpgradeSessionUnderJournal(ctx, req.DataDir, j, budget); err != nil {
				return err
			}
		}
		if currentPtrID != "" {
			if err := boundedstore.PrepareTakeoverStoreUnderJournal(ctx, req.DataDir, currentPtrID, activeID, j, budget); err != nil {
				return err
			}
		}
		return boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.ActiveMarkerFormat, activeID)
	}

	// Post-publish rollback: strictly verify (and if needed, recover via controlled probe copy + clear session)
	// the takeover destination BEFORE touching storage.json, entrypoints, or deleting the active published copy!
	if err := boundedstore.PrepareTakeoverStoreUnderJournal(ctx, req.DataDir, currentPtrID, activeID, j, budget); err != nil {
		return err
	}
	if err := boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.UpgradingMarkerFormat, activeID); err != nil {
		return err
	}
	if currentPtrID != activeID {
		if err := boundedstore.WriteStoragePointer(req.DataDir, activeID); err != nil {
			return err
		}
	}
	if req.Live != nil && (j.EntryState == boundedstore.EntryStateUpdated || len(j.Activation.OldDesktopState) > 0 || len(j.Activation.NewDesktopState) > 0 || len(j.Activation.OldServiceConfig) > 0) {
		if err := req.Live.RestoreEntrypoints(ctx, *j); err != nil {
			return err
		}
	}
	if err := deleteNonActiveCopies(); err != nil {
		return err
	}
	finalPtrID, fPtrErr := boundedstore.ReadStoragePointerID(req.DataDir)
	if fPtrErr != nil || finalPtrID != activeID {
		return fmt.Errorf("回退后活动指针校验失败（%q != %s）: %v", finalPtrID, activeID, fPtrErr)
	}
	if _, insErr := boundedstore.InspectStoreCopy(ctx, req.DataDir, activeID); insErr != nil {
		return fmt.Errorf("回退后目标库 %s 校验失败: %w", activeID, insErr)
	}
	return boundedstore.WriteIsolationMarker(req.DataDir, boundedstore.ActiveMarkerFormat, activeID)
}
