package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/config"
	"github.com/HJSunDev/ownward/internal/desktop"
)

type upgradeEnvelope struct {
	Schema string `json:"schema"`
	Action string `json:"action"`
	Result any    `json:"result"`
}

func runUpgrade(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	f.SetOutput(stderr)
	dataDir := f.String("data-dir", "", "Ownward 数据目录")
	planOnly := f.Bool("plan", false, "仅只读检查兼容性与升级影响，不修改任何文件")
	statusOnly := f.Bool("status", false, "查看当前升级进度、回退副本占用与服务状态")
	cancelOp := f.Bool("cancel", false, "取消尚未发布的升级操作并彻底清理副本")
	commitOp := f.Bool("commit", false, "确认提交观察期升级，删除旧回退副本并收口")
	rollbackOp := f.Bool("rollback", false, "回退至观察期保留的旧版本（仅在切换后无不可逆业务写入时允许）")
	keepRollback := f.Bool("keep-rollback", false, "切换后进入观察期保留旧副本，稍后显式 --commit 或 --rollback")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("upgrade 参数无效")
	}
	modes := 0
	for _, flagVal := range []bool{*planOnly, *statusOnly, *cancelOp, *commitOp, *rollbackOp} {
		if flagVal {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("--plan/--status/--cancel/--commit/--rollback 不能同时指定")
	}

	loaded, err := config.Load(*dataDir)
	if err != nil {
		return err
	}
	absData, err := normalizeDataDirectory(loaded.DataDir)
	if err != nil {
		return err
	}
	bundleDir, err := currentVectorBundleDirectory()
	if err != nil {
		return err
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		return err
	}
	exe, _ := os.Executable()
	var dPaths *desktop.Paths
	if dp, dpErr := desktop.DefaultPaths(); dpErr == nil {
		dPaths = &dp
	}
	live := newLocalLiveServiceClient(absData, verified.Composition, stderr, dPaths)
	req := assembly.UpgradeRequest{
		DataDir:          absData,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		KeepRollback:     *keepRollback,
		Activation: boundedstore.UpgradeActivation{
			Kind:          "cli",
			NewExecutable: exe,
		},
		Live: live,
		OnProgress: func(ev assembly.UpgradeProgressEvent) {
			if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "[upgrade:%s] %s\n", ev.Phase, ev.Message)
			}
		},
	}

	switch {
	case *planOnly:
		verdict, liveStatus, err := assembly.PlanUpgrade(ctx, req)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{
			Schema: "ownward.upgrade/v1",
			Action: "plan",
			Result: map[string]any{"verdict": verdict, "live_service": liveStatus},
		})
	case *statusOnly:
		report, err := assembly.StatusUpgrade(ctx, absData, live)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "status", Result: report})
	case *cancelOp:
		if svcRoot := detectManagedServiceRoot(ctx, absData, live); svcRoot != "" {
			existing, existingID, lErr := loadInstallation(svcRoot)
			if lErr != nil {
				return fmt.Errorf("读取托管服务配置失败（%s）: %w", svcRoot, lErr)
			}
			_, res, cErr := cancelManagedInstallation(ctx, existing, existingID, verified, bundleDir, defaultManagedOSHooksFunc(), stderr)
			if cErr != nil {
				return cErr
			}
			return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "cancel", Result: res})
		}
		res, err := assembly.CancelUpgrade(ctx, req)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "cancel", Result: res})
	case *commitOp:
		if svcRoot := detectManagedServiceRoot(ctx, absData, live); svcRoot != "" {
			existing, existingID, lErr := loadInstallation(svcRoot)
			if lErr != nil {
				return fmt.Errorf("读取托管服务配置失败（%s）: %w", svcRoot, lErr)
			}
			targetContract, cErr := assembly.CurrentDataContract(assembly.Collaborative)
			if cErr != nil {
				return cErr
			}
			res, cErr := commitManagedInstallation(ctx, existing, existingID, verified, targetContract, bundleDir, defaultManagedOSHooksFunc(), stderr)
			if cErr != nil {
				return cErr
			}
			return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "commit", Result: res})
		}
		res, err := assembly.CommitUpgrade(ctx, req)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "commit", Result: res})
	case *rollbackOp:
		if svcRoot := detectManagedServiceRoot(ctx, absData, live); svcRoot != "" {
			existing, existingID, lErr := loadInstallation(svcRoot)
			if lErr != nil {
				return fmt.Errorf("读取托管服务配置失败（%s）: %w", svcRoot, lErr)
			}
			targetContract, cErr := assembly.CurrentDataContract(assembly.Collaborative)
			if cErr != nil {
				return cErr
			}
			_, res, rErr := rollbackManagedInstallation(ctx, existing, existingID, verified, targetContract, bundleDir, defaultManagedOSHooksFunc(), stderr)
			if rErr != nil {
				return rErr
			}
			return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "rollback", Result: res})
		}
		res, err := assembly.RollbackUpgrade(ctx, req)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "rollback", Result: res})
	default:
		res, err := assembly.ExecuteUpgrade(ctx, req)
		if err != nil {
			return err
		}
		return writeJSON(stdout, upgradeEnvelope{Schema: "ownward.upgrade/v1", Action: "execute", Result: res})
	}
}

// inspectDataDirWithLive prefers the live new-protocol service's /__ownward/control/inspect
// when available, and otherwise falls back to strictly read-only SQLite inspection.
func inspectDataDirWithLive(ctx context.Context, dataDir string, target boundedstore.DataContract) (assembly.CompatibilityVerdict, boundedstore.DeploymentInspection, error) {
	if ins, ok := inspectViaLiveService(ctx, dataDir); ok {
		return assembly.AssessCompatibility(ins, target), ins, nil
	}
	ins, err := boundedstore.InspectDeployment(ctx, dataDir)
	if err != nil {
		return assembly.CompatibilityVerdict{}, boundedstore.DeploymentInspection{}, err
	}
	return assembly.AssessCompatibility(ins, target), ins, nil
}

func inspectViaLiveService(ctx context.Context, dataDir string) (boundedstore.DeploymentInspection, bool) {
	for _, name := range []string{"mcp-service.json", "mcp-service.probing.json"} {
		descPath := filepath.Join(dataDir, "runtime", name)
		d, err := readSharedMCPDescriptor(descPath)
		if err != nil {
			continue
		}
		st, err := probeSharedMCPStatus(ctx, d)
		if err != nil || st.ServiceIdentity != d.ServiceIdentity || st.UpgradeProtocol == "" {
			continue
		}
		var ins boundedstore.DeploymentInspection
		if err := localDescriptorJSONCall(ctx, d, http.MethodGet, controlPrefix+"inspect", nil, nil, &ins); err == nil {
			return ins, true
		}
	}
	return boundedstore.DeploymentInspection{}, false
}

// tryDelegateLiveRebuild delegates `ownward rebuild [--status|--cancel]` online
// to a running same-composition shared service, and rejects cleanly if a
// different-composition service is active.
func tryDelegateLiveRebuild(ctx context.Context, dataDir, vectorBundleDir string, statusOnly, cancelOnly bool, stdout io.Writer) (bool, error) {
	norm, err := normalizeDataDirectory(dataDir)
	if err != nil {
		return false, nil
	}
	d, err := readSharedMCPDescriptor(filepath.Join(norm, "runtime", "mcp-service.json"))
	if err != nil {
		return false, nil
	}
	st, err := probeSharedMCPStatus(ctx, d)
	if err != nil || st.ServiceIdentity != d.ServiceIdentity {
		return false, nil
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, vectorBundleDir)
	if err != nil {
		return true, err
	}
	if st.CompositionIdentity != verified.Composition {
		return true, fmt.Errorf("资料正由另一版本服务运行，请先执行 ownward upgrade --data-dir %s 完成版本切换后再重建", norm)
	}
	if st.UpgradeProtocol == "" {
		return true, errors.New("当前运行中的旧版服务不支持在线重建，请停止旧服务或升级至新版本后重试")
	}
	h := hostConnector{descriptor: d}
	var identity struct {
		System string `json:"system_id"`
	}
	if err := h.controlCall(ctx, "identity", "", nil, &identity); err != nil {
		return true, err
	}
	credential := ""
	if identity.System != "" {
		vault, err := localowner.ForData(norm)
		if err != nil {
			return true, err
		}
		if d.ManagedRoot != "" {
			if settings, _, lErr := loadInstallation(d.ManagedRoot); lErr == nil {
				vault = settings.vault()
			}
		}
		credential, err = vault.Load(identity.System, "owner")
		if err != nil {
			return true, errors.New("管理连接尚未建立或需要恢复")
		}
	}
	action := "run"
	if statusOnly {
		action = "status"
	} else if cancelOnly {
		action = "cancel"
	}
	var out any
	headers := map[string]string{}
	if credential != "" {
		headers[principalHeader] = credential
	}
	if err := localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"rebuild", headers, map[string]string{"action": action}, &out); err != nil {
		return true, err
	}
	return true, writeJSON(stdout, out)
}

type localLiveServiceClient struct {
	dataDir             string
	targetComposition   string
	stderr              io.Writer
	desktopPaths        *desktop.Paths
	managedStartProbing func(ctx context.Context, executable string) (string, int, error)
	managedStopProbing  func(ctx context.Context) error
	managedStopService  func(ctx context.Context) error
	managedUpdateEntry  func(ctx context.Context, journal *boundedstore.UpgradeJournal) error
	managedRestoreEntry func(ctx context.Context, journal boundedstore.UpgradeJournal) error
	managedRestartOld   func(ctx context.Context, oldExecutable string) error

	mu         sync.Mutex
	sessionID  string
	fenceToken string
}

func detectManagedServiceRoot(ctx context.Context, dataDir string, live *localLiveServiceClient) string {
	if j, err := boundedstore.ReadUpgradeJournal(dataDir); err == nil {
		if j.Activation.Kind == "managed_service" && strings.TrimSpace(j.Activation.ServiceRoot) != "" {
			return j.Activation.ServiceRoot
		}
	}
	if h, err := boundedstore.ReadHandoverJournal(dataDir); err == nil {
		if h.Activation.Kind == "managed_service" && strings.TrimSpace(h.Activation.ServiceRoot) != "" {
			return h.Activation.ServiceRoot
		}
	}
	if live != nil {
		if st, err := live.ProbeStatus(ctx); err == nil && st.Managed && strings.TrimSpace(st.ManagedRoot) != "" {
			return st.ManagedRoot
		}
		for _, descPath := range []string{live.mainDescriptorPath(), live.probingDescriptorPath()} {
			if d, err := readSharedMCPDescriptor(descPath); err == nil && strings.TrimSpace(d.ManagedRoot) != "" && checkProcessLiveness(d.PID) != processLivenessDead {
				return d.ManagedRoot
			}
		}
	}
	if _, _, err := loadInstallation(dataDir); err == nil {
		return dataDir
	}
	if parent := filepath.Dir(filepath.Clean(dataDir)); parent != filepath.Clean(dataDir) {
		if inst, _, err := loadInstallation(parent); err == nil && filepath.Clean(inst.DataDir) == filepath.Clean(dataDir) {
			return parent
		}
	}
	return ""
}

func newLocalLiveServiceClient(dataDir, targetComposition string, stderr io.Writer, desktopPaths *desktop.Paths) *localLiveServiceClient {
	return &localLiveServiceClient{
		dataDir:           dataDir,
		targetComposition: targetComposition,
		stderr:            stderr,
		desktopPaths:      desktopPaths,
	}
}

func (c *localLiveServiceClient) runtimeDir() string {
	return filepath.Join(c.dataDir, "runtime")
}

func (c *localLiveServiceClient) mainDescriptorPath() string {
	return filepath.Join(c.runtimeDir(), "mcp-service.json")
}

func (c *localLiveServiceClient) probingDescriptorPath() string {
	return filepath.Join(c.runtimeDir(), "mcp-service.probing.json")
}

func (c *localLiveServiceClient) liveMainDescriptor(ctx context.Context) (*sharedMCPDescriptor, sharedMCPServiceStatus, error) {
	d, err := readSharedMCPDescriptor(c.mainDescriptorPath())
	if err != nil {
		return nil, sharedMCPServiceStatus{}, err
	}
	st, err := probeSharedMCPStatus(ctx, d)
	if err != nil {
		return nil, sharedMCPServiceStatus{}, err
	}
	if st.ServiceIdentity != d.ServiceIdentity {
		return nil, sharedMCPServiceStatus{}, errors.New("运行服务身份已变化")
	}
	return d, st, nil
}

func (c *localLiveServiceClient) liveProbingDescriptor(ctx context.Context) (*sharedMCPDescriptor, sharedMCPServiceStatus, error) {
	d, err := readSharedMCPDescriptor(c.probingDescriptorPath())
	if err != nil {
		return nil, sharedMCPServiceStatus{}, err
	}
	st, err := probeSharedMCPStatus(ctx, d)
	if err != nil {
		return nil, sharedMCPServiceStatus{}, err
	}
	if st.ServiceIdentity != d.ServiceIdentity {
		return nil, sharedMCPServiceStatus{}, errors.New("探测服务身份已变化")
	}
	return d, st, nil
}

func verifyExistingExecutablePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	clean := filepath.Clean(p)
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() {
		return ""
	}
	return clean
}

// resolveLiveServiceExecutable discovers the authentic executable of a live
// service process without relying on optional desktop installation state:
//  1. Verified self-reported path from /__ownward/service (new v1 services).
//  2. Verified OS image path of the live PID (works for unmodified legacy
//     binaries and prevents stale/mismatched desktop.State from masking the
//     actually running CLI/MCP binary).
func resolveLiveServiceExecutable(pid int, reported string) string {
	if exe := verifyExistingExecutablePath(reported); exe != "" {
		return exe
	}
	if pid > 0 {
		if exe, err := processExecutablePath(pid); err == nil {
			if verified := verifyExistingExecutablePath(exe); verified != "" {
				return verified
			}
		}
	}
	return ""
}

func (c *localLiveServiceClient) ProbeStatus(ctx context.Context) (assembly.LiveServiceStatus, error) {
	if err := ctx.Err(); err != nil {
		return assembly.LiveServiceStatus{}, err
	}
	probeIns := inspectSharedMCPDescriptor(ctx, c.probingDescriptorPath())
	switch probeIns.State {
	case descriptorAlive:
		return assembly.LiveServiceStatus{
			Alive:               true,
			Managed:             probeIns.Descriptor.ManagedRoot != "",
			ManagedRoot:         probeIns.Descriptor.ManagedRoot,
			ServiceIdentity:     probeIns.Status.ServiceIdentity,
			CompositionIdentity: probeIns.Status.CompositionIdentity,
			UpgradeProtocol:     probeIns.Status.UpgradeProtocol,
			Admitting:           probeIns.Status.Admitting,
			Probing:             true,
			PID:                 probeIns.Descriptor.PID,
			Executable:          resolveLiveServiceExecutable(probeIns.Descriptor.PID, probeIns.Status.Executable),
		}, nil
	case descriptorUnknown:
		return assembly.LiveServiceStatus{}, probeIns.Err
	}
	mainIns := inspectSharedMCPDescriptor(ctx, c.mainDescriptorPath())
	switch mainIns.State {
	case descriptorAlive:
		return assembly.LiveServiceStatus{
			Alive:               true,
			Managed:             mainIns.Descriptor.ManagedRoot != "",
			ManagedRoot:         mainIns.Descriptor.ManagedRoot,
			ServiceIdentity:     mainIns.Status.ServiceIdentity,
			CompositionIdentity: mainIns.Status.CompositionIdentity,
			UpgradeProtocol:     mainIns.Status.UpgradeProtocol,
			Admitting:           mainIns.Status.Admitting,
			Probing:             false,
			PID:                 mainIns.Descriptor.PID,
			Executable:          resolveLiveServiceExecutable(mainIns.Descriptor.PID, mainIns.Status.Executable),
		}, nil
	case descriptorUnknown:
		return assembly.LiveServiceStatus{}, mainIns.Err
	}
	var desktopExe string
	if c.desktopPaths != nil {
		if st, err := desktop.Load(c.desktopPaths.State); err == nil && st.Binding != nil && sameDataDirectory(st.Binding.Data, c.dataDir) {
			desktopExe = verifyExistingExecutablePath(st.Executable)
		}
	}
	return assembly.LiveServiceStatus{Alive: false, Executable: desktopExe}, nil
}

func (c *localLiveServiceClient) InspectLive(ctx context.Context) (boundedstore.DeploymentInspection, bool, error) {
	if err := ctx.Err(); err != nil {
		return boundedstore.DeploymentInspection{}, false, err
	}
	if ins, ok := inspectViaLiveService(ctx, c.dataDir); ok {
		return ins, true, nil
	}
	return boundedstore.DeploymentInspection{}, false, nil
}

type serviceLockCloser struct {
	lock *serviceStartupLock
}

func (s serviceLockCloser) Close() error {
	if s.lock != nil {
		s.lock.release()
	}
	return nil
}

func (c *localLiveServiceClient) AcquireServiceLock(ctx context.Context) (io.Closer, error) {
	if err := os.MkdirAll(c.runtimeDir(), 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireServiceStartupLockContext(ctx, filepath.Join(c.runtimeDir(), "mcp-service.lock"), 60*time.Second)
	if err != nil {
		return nil, err
	}
	return serviceLockCloser{lock: lock}, nil
}

func (c *localLiveServiceClient) StopUnmanaged(ctx context.Context) error {
	if c.managedStopService != nil {
		return c.managedStopService(ctx)
	}
	return stopSharedMCPDescriptor(ctx, c.mainDescriptorPath(), 30*time.Second, true)
}

func (c *localLiveServiceClient) StartSession(ctx context.Context, req boundedstore.UpgradeJournal) (boundedstore.UpgradeSessionInfo, error) {
	d, _, err := c.liveMainDescriptor(ctx)
	if err != nil {
		return boundedstore.UpgradeSessionInfo{}, fmt.Errorf("连接运行中的源服务失败: %w", err)
	}
	var info boundedstore.UpgradeSessionInfo
	if err := localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/session", nil, req, &info); err != nil {
		return boundedstore.UpgradeSessionInfo{}, err
	}
	c.mu.Lock()
	c.sessionID = info.SessionID
	c.fenceToken = info.FenceToken
	c.mu.Unlock()
	return info, nil
}

func (c *localLiveServiceClient) WatchSession(ctx context.Context, sessionID string) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		d, _, err := c.liveMainDescriptor(ctx)
		if err != nil {
			return false, err
		}
		var out struct {
			Revoked bool `json:"revoked"`
			Timeout bool `json:"timeout"`
		}
		path := controlPrefix + "upgrade/session/watch?id=" + url.QueryEscape(sessionID) + "&timeout_ms=15000"
		if err := localDescriptorJSONCall(ctx, d, http.MethodGet, path, nil, nil, &out); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		if out.Revoked {
			return true, nil
		}
	}
}

func (c *localLiveServiceClient) ResumeSession(sessionID, fenceToken string) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(fenceToken) == "" {
		return
	}
	c.mu.Lock()
	c.sessionID = sessionID
	c.fenceToken = fenceToken
	c.mu.Unlock()
}

func (c *localLiveServiceClient) AdvanceProgress(ctx context.Context, sessionID, fenceToken, nextPhase, copyState string) error {
	c.ResumeSession(sessionID, fenceToken)
	d, _, err := c.liveMainDescriptor(ctx)
	if err != nil {
		return err
	}
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/progress", nil, map[string]string{
		"session_id":  sessionID,
		"fence_token": fenceToken,
		"next_phase":  nextPhase,
		"copy_state":  copyState,
	}, nil)
	var ce *controlError
	if errors.As(err, &ce) && ce.Status == http.StatusConflict {
		return boundedstore.ErrSessionRevoked
	}
	return err
}

func (c *localLiveServiceClient) sessionHeaders() map[string]string {
	c.mu.Lock()
	sid := c.sessionID
	fence := c.fenceToken
	c.mu.Unlock()
	if (sid == "" || fence == "") && c.dataDir != "" {
		// R10-3: Hydrate durable session fence headers cleanly across process restarts.
		if j, err := boundedstore.ReadUpgradeJournal(c.dataDir); err == nil && j.SessionID != "" && j.FenceToken != "" {
			sid = j.SessionID
			fence = j.FenceToken
			c.ResumeSession(sid, fence)
		}
	}
	if sid == "" || fence == "" {
		return nil
	}
	return map[string]string{
		upgradeSessionHeader: sid,
		upgradeFenceHeader:   fence,
	}
}

func (c *localLiveServiceClient) ManifestPage(ctx context.Context, cursor string, limit int) ([]boundedstore.ManifestDiffItem, string, uint64, error) {
	d, _, err := c.liveMainDescriptor(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	var out struct {
		Items    []boundedstore.ManifestDiffItem `json:"items"`
		Next     string                          `json:"next"`
		WriteSeq uint64                          `json:"write_seq"`
	}
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/manifest-page", c.sessionHeaders(), map[string]any{
		"cursor": cursor,
		"limit":  limit,
	}, &out)
	var ce *controlError
	if errors.As(err, &ce) && ce.Status == http.StatusConflict {
		return nil, "", 0, boundedstore.ErrSessionRevoked
	}
	return out.Items, out.Next, out.WriteSeq, err
}

func (c *localLiveServiceClient) ReadEmbeddingInput(ctx context.Context, assetID string, revision uint64) (boundedstore.EmbeddingInput, error) {
	d, _, err := c.liveMainDescriptor(ctx)
	if err != nil {
		return boundedstore.EmbeddingInput{}, err
	}
	var out boundedstore.EmbeddingInput
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/embedding-input", c.sessionHeaders(), map[string]any{
		"id":       assetID,
		"revision": revision,
	}, &out)
	var ce *controlError
	if errors.As(err, &ce) {
		if ce.Status == http.StatusConflict {
			return boundedstore.EmbeddingInput{}, boundedstore.ErrSessionRevoked
		}
		if ce.Status == http.StatusNotFound {
			return boundedstore.EmbeddingInput{}, boundedstore.ErrNotFound
		}
	}
	return out, err
}

func probeExecutableVersion(ctx context.Context, executable string) string {
	cur, err := os.Executable()
	if err == nil {
		if a, e1 := os.Stat(cur); e1 == nil {
			if b, e2 := os.Stat(executable); e2 == nil && os.SameFile(a, b) {
				return version
			}
		}
	}
	out, err := exec.CommandContext(ctx, executable, "version").Output()
	if err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	return version
}

func cleanupSpawnedChildService(proc *os.Process, startup <-chan error, descPath, identity string) {
	if proc == nil {
		return
	}
	if cur, err := readSharedMCPDescriptor(descPath); err == nil && cur.PID == proc.Pid && (identity == "" || cur.ServiceIdentity == identity) {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = shutdownSharedMCP(cleanCtx, cur)
		cancel()
		select {
		case <-startup:
			removeDescriptorIfOwnedByPID(descPath, proc.Pid, identity)
			return
		case <-time.After(5 * time.Second):
		}
	}
	_ = proc.Kill()
	select {
	case <-startup:
	case <-time.After(3 * time.Second):
	}
	removeDescriptorIfOwnedByPID(descPath, proc.Pid, identity)
}

func (c *localLiveServiceClient) StartProbingService(ctx context.Context, executable string) (string, int, error) {
	if c.managedStartProbing != nil {
		return c.managedStartProbing(ctx, executable)
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if strings.TrimSpace(executable) == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return "", 0, err
		}
	}
	if err := os.MkdirAll(c.runtimeDir(), 0o700); err != nil {
		return "", 0, err
	}
	ver := probeExecutableVersion(ctx, executable)
	identity, dataIdentity, err := sharedMCPIdentityForExecutable(executable, c.dataDir, ver, c.targetComposition)
	if err != nil {
		return "", 0, err
	}
	// Inspect existing probing descriptor FIRST: idempotently reuse a healthy
	// matching live probe, fail closed on unknown state, stop only a mismatched
	// live probe via confirmed shutdown, and remove ONLY confirmed-dead files.
	probePath := c.probingDescriptorPath()
	existing := inspectSharedMCPDescriptor(ctx, probePath)
	switch existing.State {
	case descriptorAlive:
		if existing.Descriptor.ServiceIdentity == identity &&
			existing.Descriptor.DataIdentity == dataIdentity &&
			!existing.Status.Admitting &&
			(c.targetComposition == "" || existing.Status.CompositionIdentity == c.targetComposition) {
			var idResp map[string]string
			if iErr := localDescriptorJSONCall(ctx, existing.Descriptor, http.MethodGet, controlPrefix+"identity", nil, nil, &idResp); iErr == nil {
				return identity, existing.Descriptor.PID, nil
			}
		}
		if existing.Status.Admitting {
			return "", 0, errors.New("目标服务已开放业务，不能重复启动探测实例")
		}
		if stopErr := c.StopProbingService(ctx); stopErr != nil {
			return "", 0, fmt.Errorf("停止既有不匹配探测服务失败（已保留发现文件）: %w", stopErr)
		}
	case descriptorUnknown:
		return "", 0, existing.Err
	case descriptorDead:
		removeDescriptorIfMatches(probePath, existing.Descriptor)
	}
	proc, startup, err := startSharedMCPServiceForExecutable(executable, c.dataDir, probePath, c.mainDescriptorPath(), identity, c.targetComposition, true, c.stderr)
	if err != nil {
		return "", 0, err
	}
	deadline := time.Now().Add(120 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			cleanupSpawnedChildService(proc, startup, probePath, identity)
			return "", 0, ctx.Err()
		case err := <-startup:
			removeDescriptorIfOwnedByPID(probePath, proc.Pid, identity)
			return "", 0, fmt.Errorf("新版本探测服务在就绪前退出: %v", err)
		default:
		}
		d, rErr := readSharedMCPDescriptor(probePath)
		if rErr == nil && d.PID == proc.Pid && d.ServiceIdentity == identity && d.DataIdentity == dataIdentity {
			st, pErr := probeSharedMCPStatus(ctx, d)
			if pErr == nil && st.ServiceIdentity == identity {
				// Also confirm identity control endpoint responds cleanly while probing.
				var idResp map[string]string
				if iErr := localDescriptorJSONCall(ctx, d, http.MethodGet, controlPrefix+"identity", nil, nil, &idResp); iErr == nil {
					return identity, d.PID, nil
				} else {
					lastErr = iErr
				}
			} else {
				lastErr = pErr
			}
		} else if rErr != nil {
			lastErr = rErr
		}
		time.Sleep(100 * time.Millisecond)
	}
	cleanupSpawnedChildService(proc, startup, probePath, identity)
	return "", 0, fmt.Errorf("新版本探测服务未在 120 秒内就绪: %w", lastErr)
}

func (c *localLiveServiceClient) StopProbingService(ctx context.Context) error {
	if c.managedStopProbing != nil {
		return c.managedStopProbing(ctx)
	}
	return stopSharedMCPDescriptor(ctx, c.probingDescriptorPath(), 15*time.Second, false)
}

func (c *localLiveServiceClient) activeAdminDescriptor(ctx context.Context) (*sharedMCPDescriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if probeIns := inspectSharedMCPDescriptor(ctx, c.probingDescriptorPath()); probeIns.State == descriptorAlive {
		return probeIns.Descriptor, nil
	} else if probeIns.State == descriptorUnknown {
		return nil, probeIns.Err
	}
	if mainIns := inspectSharedMCPDescriptor(ctx, c.mainDescriptorPath()); mainIns.State == descriptorAlive {
		return mainIns.Descriptor, nil
	} else if mainIns.State == descriptorUnknown {
		return nil, mainIns.Err
	}
	return nil, errors.New("未找到运行中的本地服务实例")
}

func (c *localLiveServiceClient) AdmitLive(ctx context.Context, opID, targetStoreID, serviceIdentity string) (boundedstore.AdmitResult, error) {
	d, err := c.activeAdminDescriptor(ctx)
	if err != nil {
		return boundedstore.AdmitResult{}, err
	}
	var res boundedstore.AdmitResult
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"admit", nil, map[string]string{
		"op_id":            opID,
		"target_store_id":  targetStoreID,
		"service_identity": serviceIdentity,
	}, &res)
	return res, err
}

func (c *localLiveServiceClient) CommitLive(ctx context.Context) (boundedstore.AdmitResult, error) {
	d, err := c.activeAdminDescriptor(ctx)
	if err != nil {
		return boundedstore.AdmitResult{}, err
	}
	var res boundedstore.AdmitResult
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/commit", nil, struct{}{}, &res)
	return res, err
}

func (c *localLiveServiceClient) MarkEntryUpdatedLive(ctx context.Context, opID string) (boundedstore.AdmitResult, error) {
	d, err := c.activeAdminDescriptor(ctx)
	if err != nil {
		return boundedstore.AdmitResult{}, err
	}
	var res boundedstore.AdmitResult
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/mark-entry-updated", nil, map[string]string{"op_id": opID}, &res)
	return res, err
}

func (c *localLiveServiceClient) SyncActivationLive(ctx context.Context, opID string, act boundedstore.UpgradeActivation, entryState string) (boundedstore.AdmitResult, error) {
	d, err := c.activeAdminDescriptor(ctx)
	if err != nil {
		return boundedstore.AdmitResult{}, err
	}
	var res boundedstore.AdmitResult
	err = localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"upgrade/sync-activation", nil, struct {
		OpID       string                         `json:"op_id"`
		Activation boundedstore.UpgradeActivation `json:"activation"`
		EntryState string                         `json:"entry_state"`
	}{OpID: opID, Activation: act, EntryState: entryState}, &res)
	return res, err
}

func (c *localLiveServiceClient) UpdateEntrypoints(ctx context.Context, journal *boundedstore.UpgradeJournal) error {
	if c.managedUpdateEntry != nil {
		return c.managedUpdateEntry(ctx, journal)
	}
	if journal == nil || journal.Activation.Kind != "desktop_install" || c.desktopPaths == nil {
		return nil
	}
	if len(journal.Activation.NewDesktopState) == 0 {
		return nil
	}
	var next desktop.State
	if err := json.Unmarshal(journal.Activation.NewDesktopState, &next); err != nil {
		return fmt.Errorf("解析目标桌面状态快照: %w", err)
	}
	if err := desktop.CreateShortcuts(*c.desktopPaths, next.Executable, next.Desktop); err != nil {
		return fmt.Errorf("更新系统入口失败: %w", err)
	}
	if err := desktop.Save(c.desktopPaths.State, next); err != nil {
		return err
	}
	return nil
}

func desktopLauncherPath(dir string, isDesktop bool) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(dir, "Ownward.lnk")
	case "darwin":
		return filepath.Join(dir, "Ownward.app")
	default:
		if isDesktop {
			return filepath.Join(dir, "Ownward.desktop")
		}
		return filepath.Join(dir, "ownward.desktop")
	}
}

func snapshotPreexistingDesktopEntries(p desktop.Paths) ([]string, map[string][]byte) {
	var existing []string
	var backups map[string][]byte
	for _, candidate := range []string{desktopLauncherPath(p.Programs, false), desktopLauncherPath(p.Desktop, true), p.State} {
		if candidate == "" {
			continue
		}
		info, err := os.Lstat(candidate)
		if err != nil {
			continue
		}
		clean := filepath.Clean(candidate)
		existing = append(existing, clean)
		if info.Mode().IsRegular() && info.Size() <= 64*1024 {
			if data, rErr := os.ReadFile(clean); rErr == nil {
				if backups == nil {
					backups = map[string][]byte{}
				}
				backups[clean] = data
			}
		}
	}
	return existing, backups
}

func lookupPreexistingDesktopBackup(backups map[string][]byte, candidate string) ([]byte, bool) {
	if candidate == "" || len(backups) == 0 {
		return nil, false
	}
	norm := filepath.Clean(candidate)
	if data, ok := backups[norm]; ok {
		return data, true
	}
	for k, v := range backups {
		if strings.EqualFold(filepath.Clean(k), norm) {
			return v, true
		}
	}
	return nil, false
}

func isPreexistingDesktopEntry(preexisting []string, candidate string) bool {
	if candidate == "" {
		return false
	}
	norm := filepath.Clean(candidate)
	for _, p := range preexisting {
		if strings.EqualFold(filepath.Clean(p), norm) {
			return true
		}
	}
	return false
}

func removeDesktopLauncher(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	var err error
	if runtime.GOOS == "darwin" && strings.HasSuffix(strings.ToLower(path), ".app") {
		err = os.RemoveAll(path)
	} else {
		err = os.Remove(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (c *localLiveServiceClient) RestoreEntrypoints(ctx context.Context, journal boundedstore.UpgradeJournal) error {
	if c.managedRestoreEntry != nil {
		return c.managedRestoreEntry(ctx, journal)
	}
	if journal.Activation.Kind != "desktop_install" || c.desktopPaths == nil {
		return nil
	}
	if len(journal.Activation.OldDesktopState) == 0 {
		// R10-6: First-time desktop entrypoint creation over an existing CLI/MCP library —
		// undo ONLY the launchers and state file created by this attempt without removing
		// any pre-existing user entries recorded in PreexistingDesktopEntries.
		if len(journal.Activation.NewDesktopState) == 0 {
			return nil
		}
		var next desktop.State
		if err := json.Unmarshal(journal.Activation.NewDesktopState, &next); err != nil {
			return fmt.Errorf("解析目标桌面状态快照: %w", err)
		}
		var toRemove []string
		if p := desktopLauncherPath(c.desktopPaths.Programs, false); p != "" {
			toRemove = append(toRemove, p)
		}
		if next.Desktop {
			if p := desktopLauncherPath(c.desktopPaths.Desktop, true); p != "" {
				toRemove = append(toRemove, p)
			}
		}
		statePath := c.desktopPaths.State
		if statePath == "" {
			statePath = journal.Activation.DesktopStatePath
		}
		if statePath != "" {
			toRemove = append(toRemove, statePath)
		}
		var errs []error
		for _, target := range toRemove {
			if data, ok := lookupPreexistingDesktopBackup(journal.Activation.PreexistingDesktopBackups, target); ok {
				if err := desktop.AtomicWrite(target, data, 0o600); err != nil {
					errs = append(errs, fmt.Errorf("恢复既有桌面入口 %s 失败: %w", target, err))
				}
				continue
			}
			if isPreexistingDesktopEntry(journal.Activation.PreexistingDesktopEntries, target) {
				continue
			}
			if err := removeDesktopLauncher(target); err != nil {
				errs = append(errs, fmt.Errorf("撤销新建桌面入口 %s 失败: %w", target, err))
			}
		}
		return errors.Join(errs...)
	}
	var old desktop.State
	if err := json.Unmarshal(journal.Activation.OldDesktopState, &old); err != nil {
		return fmt.Errorf("解析原桌面状态快照: %w", err)
	}
	if old.Executable != "" {
		if err := desktop.CreateShortcuts(*c.desktopPaths, old.Executable, old.Desktop); err != nil {
			return fmt.Errorf("恢复原系统入口失败: %w", err)
		}
	}
	if !old.Desktop && len(journal.Activation.NewDesktopState) > 0 && c.desktopPaths.Desktop != "" {
		var next desktop.State
		if json.Unmarshal(journal.Activation.NewDesktopState, &next) == nil && next.Desktop {
			extra := desktopLauncherPath(c.desktopPaths.Desktop, true)
			if data, ok := lookupPreexistingDesktopBackup(journal.Activation.PreexistingDesktopBackups, extra); ok {
				if err := desktop.AtomicWrite(extra, data, 0o600); err != nil {
					return fmt.Errorf("恢复既有桌面快捷方式失败: %w", err)
				}
			} else if !isPreexistingDesktopEntry(journal.Activation.PreexistingDesktopEntries, extra) {
				if err := removeDesktopLauncher(extra); err != nil {
					return fmt.Errorf("清理新增桌面快捷方式失败: %w", err)
				}
			}
		}
	}
	statePath := journal.Activation.DesktopStatePath
	if statePath == "" {
		statePath = c.desktopPaths.State
	}
	return desktop.Save(statePath, old)
}

func (c *localLiveServiceClient) RestartOldService(ctx context.Context, oldExecutable string) error {
	if c.managedRestartOld != nil {
		return c.managedRestartOld(ctx, oldExecutable)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(oldExecutable) == "" {
		return errors.New("缺少原版本可执行文件路径，无法自动重启旧版本服务")
	}
	if _, err := os.Stat(oldExecutable); err != nil {
		return fmt.Errorf("原版本可执行文件不可用: %w", err)
	}
	ver := probeExecutableVersion(ctx, oldExecutable)
	ins, err := boundedstore.InspectDeployment(ctx, c.dataDir)
	if err != nil {
		return fmt.Errorf("恢复旧服务前核查原库失败: %w", err)
	}
	if !ins.HasControl || ins.ControlState.ActiveComposition == "" {
		return errors.New("恢复旧服务前无法读取原库组合身份")
	}
	oldComp := ins.ControlState.ActiveComposition
	identity, dataIdentity, err := sharedMCPIdentityForExecutable(oldExecutable, c.dataDir, ver, oldComp)
	if err != nil {
		return err
	}
	mainPath := c.mainDescriptorPath()
	existing := inspectSharedMCPDescriptor(ctx, mainPath)
	switch existing.State {
	case descriptorAlive:
		if existing.Descriptor.ServiceIdentity == identity && existing.Descriptor.DataIdentity == dataIdentity && existing.Status.Admitting {
			return nil
		}
		return errors.New("已有另一运行中的本地服务实例，拒绝覆盖重启旧服务（已保留发现文件）")
	case descriptorUnknown:
		return existing.Err
	case descriptorDead:
		removeDescriptorIfMatches(mainPath, existing.Descriptor)
	}
	proc, startup, err := startSharedMCPServiceForExecutable(oldExecutable, c.dataDir, mainPath, "", identity, oldComp, false, c.stderr)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			cleanupSpawnedChildService(proc, startup, mainPath, identity)
			return ctx.Err()
		case err := <-startup:
			removeDescriptorIfOwnedByPID(mainPath, proc.Pid, identity)
			if err != nil {
				return err
			}
			return errors.New("旧版本服务在就绪前提前退出")
		default:
		}
		if d, rErr := readSharedMCPDescriptor(mainPath); rErr == nil && d.PID == proc.Pid && d.ServiceIdentity == identity && d.DataIdentity == dataIdentity {
			if alive, pErr := probeSharedMCP(ctx, d); pErr == nil && alive == identity {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	cleanupSpawnedChildService(proc, startup, mainPath, identity)
	return errors.New("恢复旧版本服务超时")
}

func localDescriptorJSONCall(ctx context.Context, d *sharedMCPDescriptor, method, path string, headers map[string]string, input, output any) error {
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.Endpoint+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.BearerToken)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	timeout := 30 * time.Second
	if strings.HasSuffix(path, "/rebuild") || strings.Contains(path, "/upgrade/") || strings.HasSuffix(path, "/admit") {
		timeout = 0 // Respect caller ctx deadline for long-running rebuild/session/watch/admit ops.
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &controlError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	if output == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(output)
}
