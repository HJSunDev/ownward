package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/config"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/desktop"
	"github.com/HJSunDev/ownward/internal/embedding"
)

type entryResult struct {
	Schema                     string   `json:"schema"`
	Status                     string   `json:"status"`
	Phase                      string   `json:"phase"`
	Message                    string   `json:"message,omitempty"`
	Retry                      bool     `json:"retry,omitempty"`
	Executable                 string   `json:"executable,omitempty"`
	Reasons                    []string `json:"reasons,omitempty"`
	RequiresPause              bool     `json:"requires_pause,omitempty"`
	RebuildsVectors            bool     `json:"rebuilds_vectors,omitempty"`
	ChangesFormat              bool     `json:"changes_format,omitempty"`
	PostWriteRollbackSupported bool     `json:"post_write_rollback_supported,omitempty"`
}

var readLocalIdentityFunc = assembly.ReadLocalIdentity

func runInstall(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	p, err := desktop.DefaultPaths()
	if err != nil {
		return err
	}
	return installAt(ctx, args, stdout, stderr, executable, p)
}

// 环境显式传入，集成测试可运行真实入口与子进程而不触碰用户安装。
func installAt(ctx context.Context, args []string, stdout, stderr io.Writer, executable string, p desktop.Paths) (resultErr error) {
	phase := "prepare"
	defer func() {
		if resultErr != nil {
			_ = writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "failed", Phase: phase, Message: resultErr.Error(), Retry: true})
		}
	}()
	f := flag.NewFlagSet("install", flag.ContinueOnError)
	f.SetOutput(stderr)
	source := f.String("source", "", "完整发布包位置")
	data := f.String("data-dir", "", "已有或首次启用的资料位置")
	initialize := f.Bool("new", false, "明确首次启用")
	open := f.Bool("open", false, "安装后打开页面")
	desk := f.Bool("desktop", false, "创建桌面入口")
	doUpgrade := f.Bool("upgrade", false, "显式确认执行跨组合资料升级与版本切换")
	keepRollback := f.Bool("keep-rollback", false, "升级切换后保留旧副本进入观察期")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("安装参数无效")
	}
	root, err := desktop.ReleaseRoot(executable)
	if err != nil {
		return err
	}
	if *source != "" {
		absolute, e := filepath.Abs(*source)
		if e != nil {
			return e
		}
		if absolute != root {
			return errors.New("请运行目标发布包自己的安装命令")
		}
	}
	if err = os.MkdirAll(filepath.Dir(p.State), 0700); err != nil {
		return err
	}
	lock, err := acquireServiceStartupLockContext(ctx, p.State+".lock", 30*time.Second)
	if err != nil {
		return err
	}
	defer lock.release()
	previous, loadErr := desktop.Load(p.State)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	}
	selected, err := config.Load(*data)
	if err != nil {
		return err
	}
	selected.DataDir, err = normalizeDataDirectory(selected.DataDir)
	if err != nil {
		return err
	}
	if previous.Binding != nil && !sameDataDirectory(previous.Binding.Data, selected.DataDir) {
		return errors.New("安装不会更换已选择的资料，请从 Ownward 入口明确切换")
	}
	verification, err := assembly.PreflightSharedConnector(assembly.Collaborative, filepath.Join(root, "bin", "embedding"))
	if err != nil {
		return err
	}
	pending, err := pendingInitialization(p.State, selected.DataDir, verification.Composition)
	if err != nil {
		return err
	}
	// R14-5: Check durable upgrade/handover journals BEFORE ordinary identity
	// admission so legitimate intermediate states (such as publishing_between_pointers
	// where assets/manifest.json and storage.json temporarily diverge) route directly
	// to journal recovery instead of failing as unavailable or select_data.
	existingJ, jErr := boundedstore.ReadUpgradeJournal(selected.DataDir)
	hasUpgradeJ := jErr == nil
	if jErr != nil && !errors.Is(jErr, os.ErrNotExist) {
		return fmt.Errorf("升级日志损坏: %w", jErr)
	}
	if hasUpgradeJ && existingJ.Phase == boundedstore.UpgradePhaseActivated {
		return fmt.Errorf("当前资料库处于升级观察期（操作 %s）；当前桌面入口保持不变，请先执行 ownward upgrade --data-dir %s --commit 确认回收，或 --rollback 回退", existingJ.ID, selected.DataDir)
	}
	_, hErr := boundedstore.ReadHandoverJournal(selected.DataDir)
	hasHandoverJ := hErr == nil
	if hErr != nil && !errors.Is(hErr, os.ErrNotExist) {
		return fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
	}
	journalRecovery := hasUpgradeJ || hasHandoverJ
	journalRequiresExplicitUpgrade := false
	if hasUpgradeJ {
		switch existingJ.Phase {
		case boundedstore.UpgradePhaseRollingBack, boundedstore.UpgradePhaseRestoringService, boundedstore.UpgradePhaseAdmitting, boundedstore.UpgradePhaseActivating, boundedstore.UpgradePhaseCommitting:
		default:
			journalRequiresExplicitUpgrade = true
		}
	}

	control, readErr := readLocalIdentityFunc(ctx, selected.DataDir)
	exclusiveRecovery := errors.Is(readErr, boundedstore.ErrNeedsExclusiveRecovery)
	expectedSystemID := selected.System
	if previous.Binding != nil && previous.Binding.System != "" {
		expectedSystemID = previous.Binding.System
	}
	if hasUpgradeJ && journalRequiresExplicitUpgrade && !*doUpgrade {
		return writeJSON(stdout, entryResult{
			Schema:        "ownward.install/v1",
			Status:        "needs_input",
			Phase:         "upgrade",
			Message:       fmt.Sprintf("当前资料库存在未完成的升级操作（%s，阶段 %s）；请附加 --upgrade 显式续接，或执行 ownward upgrade --cancel 取消；当前安装和资料保持不变", existingJ.ID, existingJ.Phase),
			Reasons:       existingJ.Reasons,
			RequiresPause: true,
		})
	}
	if exclusiveRecovery {
		if !*doUpgrade && !journalRecovery {
			return writeJSON(stdout, entryResult{
				Schema:        "ownward.install/v1",
				Status:        "needs_input",
				Phase:         "upgrade",
				Message:       "这份资料包含尚未恢复的日志，需要通过 --upgrade 在隔离副本中恢复并完成升级；当前安装和资料保持不变",
				Reasons:       []string{assembly.ReasonFormatUpgrade},
				RequiresPause: true,
				ChangesFormat: true,
			})
		}
	} else if !journalRecovery {
		if previous.Binding != nil && (readErr != nil || control.InformationControl == nil || control.InformationControl.SystemID != previous.Binding.System) {
			return errors.New("已选择的资料暂不可用，请从 Ownward 入口重新定位；未创建替代资料")
		}
	} else if readErr == nil && previous.Binding != nil && (control.InformationControl == nil || control.InformationControl.SystemID != previous.Binding.System) {
		return errors.New("已选择的资料暂不可用，请从 Ownward 入口重新定位；未创建替代资料")
	}
	initialized := control.InformationControl != nil && control.InformationControl.SystemID != ""
	if !exclusiveRecovery && !journalRecovery && (readErr != nil || !initialized) {
		if !*initialize && !pending {
			return writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "needs_input", Phase: "select_data", Message: "请选择已有的 Ownward 资料文件夹；首次使用请从入口选择“开始使用”。"})
		}
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) && !pending {
			return fmt.Errorf("资料位置无法核实，未初始化: %w", readErr)
		}
		if !pending && (readErr != nil || control.ActiveComposition == "") {
			if err = checkNewDataDirectory(selected.DataDir, p.State); err != nil {
				return err
			}
		}
	}
	if readErr == nil || exclusiveRecovery || journalRecovery || *initialize || pending {
		if !exclusiveRecovery && !journalRecovery {
			if err = os.MkdirAll(selected.DataDir, 0700); err != nil {
				return err
			}
		}
		if err = desktop.ValidateSharedDirectory(selected.DataDir); err != nil {
			return err
		}
	}
	// 修改入口前核对持久权威，普通安装不隐式迁移资料。
	vector, err := embedding.InspectBundle(filepath.Join(root, "bin", "embedding"))
	if err != nil {
		return err
	}
	if err = embedding.VerifyRuntimeTarget(vector, runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	targetContract, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		return err
	}
	needsUpgradeFlow := exclusiveRecovery || hasUpgradeJ || hasHandoverJ
	var verdict assembly.CompatibilityVerdict
	if !needsUpgradeFlow && initialized {
		if control.Access != nil && control.Access.Handoff != nil && control.Access.Handoff.Phase == "retired" {
			return errors.New("这份资料已经迁出，请在资料所在设备打开；原入口未更改")
		}
		var inspectErr error
		verdict, _, inspectErr = inspectDataDirWithLive(ctx, selected.DataDir, targetContract)
		if errors.Is(inspectErr, boundedstore.ErrNeedsExclusiveRecovery) {
			if !*doUpgrade {
				return writeJSON(stdout, entryResult{
					Schema:        "ownward.install/v1",
					Status:        "needs_input",
					Phase:         "upgrade",
					Message:       "这份资料包含尚未恢复的日志，需要通过 --upgrade 在隔离副本中恢复并完成升级；当前安装和资料保持不变",
					Reasons:       []string{assembly.ReasonFormatUpgrade},
					RequiresPause: true,
					ChangesFormat: true,
				})
			}
			needsUpgradeFlow = true
		} else if inspectErr != nil {
			return inspectErr
		} else {
			switch verdict.Action {
			case assembly.ActionReject:
				return errors.New(verdict.Message)
			case assembly.ActionUpgradeRequired:
				if !*doUpgrade {
					return writeJSON(stdout, entryResult{
						Schema:                     "ownward.install/v1",
						Status:                     "needs_input",
						Phase:                      "upgrade",
						Message:                    verdict.Message + "；请附加 --upgrade 显式确认升级，当前安装和资料保持不变",
						Reasons:                    verdict.Reasons,
						RequiresPause:              verdict.RequiresPause,
						RebuildsVectors:            verdict.RebuildsVectors,
						ChangesFormat:              verdict.ChangesFormat,
						PostWriteRollbackSupported: verdict.PostWriteRollbackSupported,
					})
				}
				needsUpgradeFlow = true
			case assembly.ActionDirectOpen:
				// Compatible data: allow seamless installation and (if another unmanaged version is running) smooth service handover.
			}
		}
	}
	phase = "install"
	release, installed, err := desktop.Install(ctx, root, p.Root)
	if err != nil {
		return err
	}
	if err = writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "working", Phase: "installed", Message: "程序与运行资源已校验并安装"}); err != nil {
		return err
	}
	if !initialized && !needsUpgradeFlow {
		phase = "initialize"
		intent, _ := json.Marshal(initializationIntent{Schema: "ownward.initialize/v1", Data: selected.DataDir, Composition: verification.Composition})
		if err = desktop.AtomicWrite(p.State+".preparing", intent, 0600); err != nil {
			return err
		}
		if err = runInstalled(ctx, installed, []string{"setup", "--data-dir", selected.DataDir}, io.Discard, stderr); err != nil {
			return err
		}
		control, err = assembly.ReadLocalIdentity(ctx, selected.DataDir)
		if err != nil {
			return err
		}
	}
	phase = "entry"
	if control.InformationControl == nil && !needsUpgradeFlow {
		return errors.New("资料尚未完成首次启用")
	}
	systemID := ""
	if control.InformationControl != nil {
		systemID = control.InformationControl.SystemID
	}
	if selected.System != "" && systemID != "" && selected.System != systemID {
		return errors.New("资料身份与日常入口不一致")
	}
	next := desktop.State{Revision: previous.Revision + 1, Release: release.ID, Executable: installed, Binding: &desktop.Binding{System: systemID, Data: selected.DataDir}, Desktop: *desk || previous.Desktop}
	liveClient := newLocalLiveServiceClient(selected.DataDir, verification.Composition, stderr, &p)
	liveStatus, probeErr := liveClient.ProbeStatus(ctx)
	if probeErr != nil {
		return fmt.Errorf("检查运行中服务状态失败（已保留现有入口）: %w", probeErr)
	}
	needSmoothSwitch := !needsUpgradeFlow && (hasExistingHandoverJournal(selected.DataDir) || (liveStatus.Alive && (liveStatus.Probing || (liveStatus.CompositionIdentity != "" && liveStatus.CompositionIdentity != verification.Composition))))
	if needsUpgradeFlow || needSmoothSwitch {
		if liveStatus.Alive && liveStatus.Managed {
			return errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --upgrade 完成版本切换；当前桌面入口未更改")
		}
		phase = "upgrade"
		var oldStateJSON json.RawMessage
		if loadErr == nil {
			if b, mErr := json.Marshal(previous); mErr == nil {
				oldStateJSON = json.RawMessage(b)
			}
		}
		newStateBytes, mErr := json.Marshal(next)
		if mErr != nil {
			return mErr
		}
		preEntries, preBackups := snapshotPreexistingDesktopEntries(p)
		upReq := assembly.UpgradeRequest{
			DataDir:                    selected.DataDir,
			ProductSemantics:           assembly.Collaborative,
			VectorBundleDir:            filepath.Join(filepath.Dir(installed), "embedding"),
			KeepRollback:               *keepRollback,
			ExpectedSystemID:           expectedSystemID,
			RequireInitializedIdentity: exclusiveRecovery || (journalRecovery && readErr != nil),
			Activation: boundedstore.UpgradeActivation{
				Kind:                      "desktop_install",
				OldExecutable:             previous.Executable,
				NewExecutable:             installed,
				DesktopStatePath:          p.State,
				OldDesktopState:           oldStateJSON,
				NewDesktopState:           json.RawMessage(newStateBytes),
				PreexistingDesktopEntries: preEntries,
				PreexistingDesktopBackups: preBackups,
			},
			Live: liveClient,
			OnProgress: func(ev assembly.UpgradeProgressEvent) {
				_ = writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "working", Phase: ev.Phase, Message: ev.Message})
			},
		}
		upRes, err := assembly.ExecuteUpgrade(ctx, upReq)
		if err != nil {
			return err
		}
		if upRes.Status == "rolled_back" {
			return writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "rolled_back", Phase: "rolled_back", Message: upRes.Message})
		}
		resolvedSystemID := systemID
		if resolvedSystemID == "" {
			resolvedSystemID = upRes.SystemID
		}
		if resolvedSystemID == "" {
			if afterCtrl, rErr := assembly.ReadLocalIdentity(ctx, selected.DataDir); rErr == nil && afterCtrl.InformationControl != nil {
				resolvedSystemID = afterCtrl.InformationControl.SystemID
			}
		}
		if expectedSystemID != "" && resolvedSystemID != expectedSystemID {
			return errors.New("已选择的资料身份与日常入口绑定不一致；当前桌面入口未更改")
		}
		if resolvedSystemID == "" {
			return errors.New("资料尚未完成首次启用，未写入桌面入口")
		}
		next.Binding.System = resolvedSystemID
		curState, curStateErr := desktop.Load(p.State)
		needsEntrySync := upRes.Phase == "direct" || curStateErr != nil || curState.Executable != next.Executable || curState.Binding == nil || curState.Binding.System != resolvedSystemID
		if needsEntrySync {
			// Complete desktop shortcuts & state with full rollback compensation on error
			// whenever ExecuteUpgrade completed without writing desktop entries (for example,
			// direct open or resuming a CLI-originated journal).
			if err = desktop.CreateShortcuts(p, installed, next.Desktop); err != nil {
				_ = liveClient.RestoreEntrypoints(ctx, boundedstore.UpgradeJournal{
					EntryState: boundedstore.EntryStateUpdated,
					Activation: upReq.Activation,
				})
				return fmt.Errorf("程序已安装，系统入口未完成，可重试: %w", err)
			}
			if err = desktop.Save(p.State, next); err != nil {
				_ = liveClient.RestoreEntrypoints(ctx, boundedstore.UpgradeJournal{
					EntryState: boundedstore.EntryStateUpdated,
					Activation: upReq.Activation,
				})
				return err
			}
		}
		if err = os.Remove(p.State + ".preparing"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		preEntries, preBackups := snapshotPreexistingDesktopEntries(p)
		var oldStateJSON json.RawMessage
		if loadErr == nil {
			if b, mErr := json.Marshal(previous); mErr == nil {
				oldStateJSON = json.RawMessage(b)
			}
		}
		newStateBytes, _ := json.Marshal(next)
		if err = desktop.CreateShortcuts(p, installed, next.Desktop); err != nil {
			_ = liveClient.RestoreEntrypoints(ctx, boundedstore.UpgradeJournal{
				EntryState: boundedstore.EntryStateUpdated,
				Activation: boundedstore.UpgradeActivation{
					Kind:                      "desktop_install",
					DesktopStatePath:          p.State,
					OldDesktopState:           oldStateJSON,
					NewDesktopState:           json.RawMessage(newStateBytes),
					PreexistingDesktopEntries: preEntries,
					PreexistingDesktopBackups: preBackups,
				},
			})
			return fmt.Errorf("程序已安装，系统入口未完成，可重试: %w", err)
		}
		if err = desktop.Save(p.State, next); err != nil {
			_ = liveClient.RestoreEntrypoints(ctx, boundedstore.UpgradeJournal{
				EntryState: boundedstore.EntryStateUpdated,
				Activation: boundedstore.UpgradeActivation{
					Kind:                      "desktop_install",
					DesktopStatePath:          p.State,
					OldDesktopState:           oldStateJSON,
					NewDesktopState:           json.RawMessage(newStateBytes),
					PreexistingDesktopEntries: preEntries,
					PreexistingDesktopBackups: preBackups,
				},
			})
			return err
		}
		if err = os.Remove(p.State + ".preparing"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if *open {
		phase = "open"
		if err = runInstalled(ctx, installed, []string{"owner-window", "--data-dir", selected.DataDir}, io.Discard, stderr); err != nil {
			return err
		}
		return writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "ready", Phase: "opened", Message: "Ownward 已安装并打开，可从系统入口再次使用", Executable: installed})
	}
	return writeJSON(stdout, entryResult{Schema: "ownward.install/v1", Status: "ready", Phase: "entry_ready", Message: "Ownward 已安装，可从系统入口打开", Executable: installed})
}

type initializationIntent struct {
	Schema, Data, Composition string
}

// 仅接续本安装器已核对空目录并记录的首次启用，不凭迁移文件名放行未知资料。
func pendingInitialization(statePath, data, composition string) (bool, error) {
	f, err := os.Open(statePath + ".preparing")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	var intent initializationIntent
	d := json.NewDecoder(io.LimitReader(f, 4096))
	if err = d.Decode(&intent); err != nil {
		return false, err
	}
	if intent.Schema != "ownward.initialize/v1" || !sameDataDirectory(intent.Data, data) || intent.Composition != composition {
		return false, errors.New("上次首次启用尚未完成，请使用原版本和原资料位置继续")
	}
	return true, nil
}

func checkNewDataDirectory(dataDir, statePath string) error {
	entries, err := os.ReadDir(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if sameDataDirectory(dataDir, filepath.Dir(statePath)) && (entry.Name() == filepath.Base(statePath)+".lock" || entry.Name() == "connections" || entry.Name() == "program") {
			continue
		}
		return errors.New("所选位置已有内容但无法确认是可用的资料库；未执行初始化，请选择原资料或空文件夹")
	}
	return nil
}

var errRetryDesktop = errors.New("retry desktop entry")

// 已知业务条件直接告诉用户下一步；底层诊断仍留在“查看详情”。
type entryProblem struct {
	message string
	cause   error
}

func (e *entryProblem) Error() string {
	if e.cause != nil {
		return e.message + "\n" + e.cause.Error()
	}
	return e.message
}
func (e *entryProblem) Unwrap() error { return e.cause }

func hasExistingUpgradeJournal(dataDir string) bool {
	_, err := os.Stat(boundedstore.UpgradeJournalPath(dataDir))
	return err == nil
}

func hasExistingHandoverJournal(dataDir string) bool {
	_, err := os.Stat(boundedstore.HandoverJournalPath(dataDir))
	return err == nil
}

func sameDataDirectory(a, b string) bool {
	x, e := normalizeDataDirectory(a)
	if e != nil {
		return false
	}
	y, e := normalizeDataDirectory(b)
	return e == nil && x == y
}

func runDesktop(ctx context.Context, stderr io.Writer) error {
	return runDesktopLoop(ctx, func(ctx context.Context) error { return desktopAttempt(ctx, stderr) }, desktop.Choose, desktop.Alert)
}

func runDesktopLoop(ctx context.Context, attempt func(context.Context) error, choose func(string, string, string, string) (int, error), alert func(string) error) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := attempt(ctx)
		if errors.Is(err, errRetryDesktop) {
			continue
		}
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		message := "可以重新尝试，或查看具体原因。"
		var problem *entryProblem
		if errors.As(err, &problem) {
			message = problem.message
		}
		for {
			choice, e := choose("暂时无法打开 Ownward", message, "重试", "查看详情")
			if e != nil {
				return errors.Join(err, e)
			}
			if choice == 2 {
				if e = alert(err.Error()); e != nil {
					return errors.Join(err, e)
				}
				continue
			}
			if choice != 1 {
				return nil
			}
			break // 只有明确点击重试，才重新执行操作。
		}
	}
}

func desktopAttempt(ctx context.Context, stderr io.Writer) error {
	path, err := desktop.StatePath()
	if err != nil {
		return err
	}
	state, err := desktop.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		p, e := desktop.DefaultPaths()
		if e != nil {
			return e
		}
		args := []string{"--open", "--data-dir", p.Data}
		known, e := assembly.ReadLocalIdentity(ctx, p.Data)
		if e != nil || known.InformationControl == nil || known.InformationControl.SystemID == "" {
			choice, e := desktop.Choose("开始使用 Ownward", "开始一份新资料，或接续已经保存的内容。", "开始使用", "打开已有资料")
			if e != nil {
				return e
			}
			if choice == 0 {
				return nil
			}
			if choice == 1 {
				args = append(args, "--new")
			} else {
				folder, e := desktop.PickFolder()
				if e != nil {
					return e
				}
				if folder == "" {
					return nil
				}
				args = []string{"--open", "--data-dir", folder}
			}
		}
		return desktop.WithProgress(ctx, func(ctx context.Context, update func(string)) error {
			update("正在准备 Ownward…")
			w := &entryProgress{update: update}
			if err := runInstall(ctx, args, w, stderr); err != nil {
				return err
			}
			return w.decision
		})
	} else if err == nil {
		current, e := os.Executable()
		if e != nil {
			return e
		}
		currentInfo, e := os.Stat(current)
		if e != nil {
			return e
		}
		installedInfo, e := os.Stat(state.Executable)
		if e != nil {
			return e
		}
		if !os.SameFile(currentInfo, installedInfo) {
			return runInstalled(ctx, state.Executable, []string{"owner-window", "--interactive"}, io.Discard, stderr)
		}
		if state.Binding == nil {
			return errors.New("尚未选择资料，请重新执行安装并选择已有资料")
		}
		invalid := false
		// Daily opening has no wizard: prepare completely, then reveal the page.
		err = func(ctx context.Context, update func(string)) error {
			update("正在定位资料…")
			control, e := readDesktopIdentity(ctx, state.Binding.Data, assembly.ReadLocalIdentity)
			if e != nil {
				invalid = errors.Is(e, os.ErrNotExist)
				return &entryProblem{message: "暂时无法打开资料，请稍后再试。", cause: e}
			}
			if control.InformationControl == nil || control.InformationControl.SystemID != state.Binding.System {
				return &entryProblem{message: "这个位置的资料与原来的选择不一致。原资料不会被替换，请让智能体协助核对。"}
			}
			return openOwnerWindowProgress(ctx, state.Binding.Data, filepath.Join(filepath.Dir(state.Executable), "embedding"), io.Discard, stderr, update)
		}(ctx, func(string) {})
		if errors.Is(err, context.Canceled) {
			return err
		}
		if invalid {
			choice, e := desktop.Choose("暂时找不到原资料", "请检查资料所在磁盘是否已连接。原来的选择已保留。", "重试", "重新选择位置")
			if e != nil {
				return e
			}
			if choice == 0 {
				return nil
			}
			if choice == 1 {
				return errRetryDesktop
			}
			folder, e := desktop.PickFolder()
			if e != nil || folder == "" {
				return e
			}
			return desktop.WithProgress(ctx, func(ctx context.Context, update func(string)) error {
				update("正在核对资料位置…")
				target, e := assembly.ReadLocalIdentity(ctx, folder)
				if e != nil || target.InformationControl == nil || target.InformationControl.SystemID != state.Binding.System {
					return errors.New("所选文件夹不是原来的资料，日常入口未更改")
				}
				if e = openOwnerWindowProgress(ctx, folder, filepath.Join(filepath.Dir(state.Executable), "embedding"), io.Discard, stderr, update); e != nil {
					return e
				}
				return updateDesktopBinding(path, state.Revision, *state.Binding, desktop.Binding{System: state.Binding.System, Data: folder})
			})
		}
	}
	return err
}

// SQLite can briefly refuse a read while another process recovers its journal.
// Only retry those transient reads; missing files and identity mismatches must
// never fall through to a fresh library or an unrelated location.
func readDesktopIdentity(ctx context.Context, data string, read func(context.Context, string) (contract.ControlState, error)) (contract.ControlState, error) {
	for attempt := 0; ; attempt++ {
		state, err := read(ctx, data)
		var sqliteError interface{ Code() int }
		if err == nil || attempt == 3 || !errors.As(err, &sqliteError) {
			return state, err
		}
		code := sqliteError.Code()
		if code&255 != 5 && code&255 != 6 && code != 264 { // BUSY, LOCKED, READONLY_RECOVERY
			return state, err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return contract.ControlState{}, ctx.Err()
		case <-timer.C:
		}
	}
}

type entryProgress struct {
	update   func(string)
	decision error
}

func (w *entryProgress) Write(data []byte) (int, error) {
	var r entryResult
	if err := json.Unmarshal(data, &r); err != nil {
		return 0, err
	}
	if r.Status == "needs_input" {
		w.decision = &entryProblem{message: r.Message}
	}
	if r.Message != "" {
		w.update(r.Message)
	}
	return len(data), nil
}

// 只接受用户实际看见的绑定版本，不能借后续刷新绕过重新确认。
func updateDesktopBinding(path string, revision uint64, previous, next desktop.Binding) error {
	lock, err := acquireServiceStartupLock(path+".lock", 10*time.Second)
	if err != nil {
		return err
	}
	defer lock.release()
	state, err := desktop.Load(path)
	if err != nil {
		return err
	}
	if state.Revision != revision || state.Binding == nil || state.Binding.System != previous.System || !sameDataDirectory(state.Binding.Data, previous.Data) {
		return errors.New("日常资料已经变化，请重新核对")
	}
	next.Data, err = normalizeDataDirectory(next.Data)
	if err != nil {
		return err
	}
	state.Binding = &next
	state.Revision++
	return desktop.Save(path, state)
}

func runInstalled(ctx context.Context, executable string, args []string, stdout, stderr io.Writer) error {
	command := exec.CommandContext(ctx, executable, args...)
	command.Stdout, command.Stderr = stdout, stderr
	configureSharedServiceProcess(command)
	return command.Run()
}
