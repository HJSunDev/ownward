package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/adapter/remote"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
)

type installation struct {
	Root     string             `json:"root"`
	DataDir  string             `json:"data_dir"`
	Listen   string             `json:"listen"`
	Name     string             `json:"name"`
	Location contract.Location  `json:"location"`
	Source   *contract.Location `json:"source,omitempty"`
}

func (s installation) vault() localowner.Vault {
	return localowner.Vault{Root: filepath.Join(s.Root, "protected"), Machine: true}
}
func (s installation) save() error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return s.vault().Save("installation", "settings", string(data))
}
func loadInstallation(root string) (installation, remote.Identity, error) {
	var s installation
	root, err := filepath.Abs(root)
	if err != nil {
		return s, remote.Identity{}, err
	}
	v := localowner.Vault{Root: filepath.Join(root, "protected"), Machine: true}
	data, err := v.Load("installation", "settings")
	if err != nil {
		return s, remote.Identity{}, err
	}
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return s, remote.Identity{}, err
	}
	var identity remote.Identity
	data, err = v.Load("installation", "identity")
	if err != nil {
		return s, identity, err
	}
	err = json.Unmarshal([]byte(data), &identity)
	return s, identity, err
}

func readMaterial(path string) (connectionMaterial, error) {
	var m connectionMaterial
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.Location.ServiceID == "" {
		err = json.Unmarshal(data, &m.Location)
	}
	if err != nil {
		return m, err
	}
	return m, m.Location.Validate()
}

var (
	defaultManagedOSHooksFunc      = defaultManagedOSHooks
	serviceInstallVectorBundleFunc = currentVectorBundleDirectory
)

func runAccessCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("data-dir", "", "服务位置")
	connection := flags.String("connection", "", "可信公开连接材料")
	location := flags.String("location", "", "迁移后从可信管理入口取得的新公开位置；保留原连接身份")
	endpoint := flags.String("endpoint", "", "用户选择的可达 HTTPS 地址")
	listen := flags.String("listen", "", "此主机监听地址")
	source := flags.String("receive-from", "", "接收迁移：在目标主机认可的源公开连接材料")
	name := flags.String("name", "Ownward", "系统服务名称")
	output := flags.String("output", "", "公开连接材料保存位置")
	operation := flags.String("id", "", "待接入操作")
	marker := flags.String("marker", "", "目标宿主显示的核对标记")
	decision := flags.String("decision", "", "本次核对预览中的 enrollment.decision")
	accept := flags.Bool("approve", false, "批准核对过的接入申请")
	doUpgrade := flags.Bool("upgrade", false, "显式确认将已有托管服务升级至当前版本并保留服务身份与授权")
	doCancel := flags.Bool("cancel", false, "取消尚未切换的托管服务升级操作并清理候选副本")
	doCommit := flags.Bool("commit", false, "确认提交托管服务升级观察期并回收旧副本")
	doRollback := flags.Bool("rollback", false, "回退托管服务升级观察期至原版本并保留服务身份与授权")
	keepRollback := flags.Bool("keep-rollback", false, "服务升级切换后保留旧副本进入观察期")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	modeCount := 0
	for _, flagVal := range []bool{*doUpgrade, *doCancel, *doCommit, *doRollback} {
		if flagVal {
			modeCount++
		}
	}
	if modeCount > 1 {
		return errors.New("--upgrade/--cancel/--commit/--rollback 不能同时指定")
	}
	if args[0] == "connect" {
		m, err := readMaterial(*connection)
		if err != nil {
			return err
		}
		if *location != "" {
			next, err := readMaterial(*location)
			if err != nil {
				return err
			}
			if next.Location.SystemID != m.Location.SystemID {
				return errors.New("新位置不属于原信息体系")
			}
			m.Location = next.Location
		}
		return runRemoteConnector(ctx, m)
	}
	if *root == "" {
		return errors.New("请选择服务存放位置")
	}
	absolute, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	if args[0] == "service-install" {
		bundle, err := serviceInstallVectorBundleFunc()
		if err != nil {
			return err
		}
		verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
		if err != nil {
			return err
		}
		targetContract, err := assembly.CurrentDataContract(assembly.Collaborative)
		if err != nil {
			return err
		}
		if *doCancel || *doCommit || *doRollback {
			existing, existingID, err := loadInstallation(absolute)
			if err != nil {
				return err
			}
			if *doCancel {
				restored, res, err := cancelManagedInstallation(ctx, existing, existingID, verified, bundle, defaultManagedOSHooksFunc(), stderr)
				if err != nil {
					return err
				}
				if *output != "" {
					if err := writePublic(*output, restored.Location); err != nil {
						return err
					}
				}
				return writeJSON(stdout, map[string]any{
					"status":   "cancelled",
					"location": restored.Location,
					"upgrade":  res,
					"message":  "托管服务未切换的升级操作已取消，候选副本已清理",
				})
			}
			if *doCommit {
				res, err := commitManagedInstallation(ctx, existing, existingID, verified, targetContract, bundle, defaultManagedOSHooksFunc(), stderr)
				if err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{
					"status":   "committed",
					"location": existing.Location,
					"upgrade":  res,
					"message":  "托管服务升级观察期已确认提交，旧源副本已回收",
				})
			}
			restored, res, err := rollbackManagedInstallation(ctx, existing, existingID, verified, targetContract, bundle, defaultManagedOSHooksFunc(), stderr)
			if err != nil {
				return err
			}
			if *output != "" {
				if err := writePublic(*output, restored.Location); err != nil {
					return err
				}
			}
			return writeJSON(stdout, map[string]any{
				"status":   "rolled_back",
				"location": restored.Location,
				"upgrade":  res,
				"message":  "托管服务已安全回退至升级前版本并保留原有 ServiceID/SystemID/TLS 证书与授权",
			})
		}
		if *listen == "" {
			u, err := url.Parse(*endpoint)
			if err != nil {
				return err
			}
			port := u.Port()
			if port == "" {
				port = "443"
			}
			*listen = net.JoinHostPort("", port)
		}
		if existing, existingID, err := loadInstallation(absolute); err == nil {
			if existing.Location.Endpoint != *endpoint || existing.Listen != *listen || existing.Name != *name {
				return errors.New("该位置已有不同安装，请接续原安装参数")
			}
			if (existing.Source == nil) != (*source == "") {
				return errors.New("请接续原安装的部署模式")
			}
			if *source != "" {
				m, err := readMaterial(*source)
				if err != nil {
					return err
				}
				if m.Location != *existing.Source {
					return errors.New("请接续已绑定的迁移来源")
				}
			}
			needsCompUpgrade := managedInstallationNeedsUpgrade(existing, verified, targetContract)
			if needsCompUpgrade {
				if !*doUpgrade {
					if j, jErr := boundedstore.ReadUpgradeJournal(existing.DataDir); jErr == nil && j.Phase == boundedstore.UpgradePhaseActivated {
						return fmt.Errorf("该托管服务处于升级观察期（操作 %s）；当前服务保持运行，请使用 --commit 确认回收或 --rollback 回退", j.ID)
					}
					if hasExistingManagedServiceUpgradeJournal(existing.Root) {
						return errors.New("该托管服务存在未完成的版本切换，请附加 --upgrade 续接，或使用 --rollback / --cancel 回退")
					}
					return errors.New("该位置已有不同版本安装，请附加 --upgrade 显式确认升级；当前服务与资料保持不变")
				}
				exe, err := os.Executable()
				if err != nil {
					return err
				}
				updated, upRes, err := upgradeManagedInstallation(ctx, existing, existingID, verified, targetContract, bundle, exe, *keepRollback, defaultManagedOSHooksFunc(), stderr)
				if err != nil {
					return err
				}
				if *output != "" {
					if err := writePublic(*output, updated.Location); err != nil {
						return err
					}
				}
				if upRes.Status == "rolled_back" {
					return writeJSON(stdout, map[string]any{
						"status":   "rolled_back",
						"location": updated.Location,
						"upgrade":  upRes,
						"message":  "已续完托管服务回退并恢复原版本服务与原有 ServiceID/SystemID/TLS 证书与授权",
					})
				}
				return writeJSON(stdout, map[string]any{
					"status":              "upgraded",
					"location":            updated.Location,
					"upgrade":             upRes,
					"legacy_client_guide": "若仍有旧版远程客户端，请使用新公开位置执行: ownward connect --connection <原连接材料> --location <新公开位置.json>（保留原主体凭据与授权，无需重新登记）",
					"message":             "系统托管服务已完成升级并保留原有 ServiceID/SystemID/TLS 证书与授权",
				})
			}
			if existing.Location.Compatibility == "" {
				existing.Location.Compatibility = targetContract.CompatibilityDigest()
				existingID.Location = existing.Location
				if data, mErr := json.Marshal(existingID); mErr == nil {
					_ = existing.vault().Save("installation", "identity", string(data))
				}
				_ = existing.save()
			}
			if err := installOSService(existing); err != nil {
				return err
			}
			if *output != "" {
				if err := writePublic(*output, existing.Location); err != nil {
					return err
				}
			}
			return writeJSON(stdout, map[string]any{"status": "installed", "location": existing.Location, "message": "已有安装已接续；异地可达性取决于主机网络条件"})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(absolute, 0700); err != nil {
			return err
		}
		if err := localowner.ProtectServiceDirectory(absolute); err != nil {
			return err
		}
		identity, err := remote.NewIdentity(*endpoint, verified.Composition)
		if err != nil {
			return err
		}
		identity.Location.Compatibility = targetContract.CompatibilityDigest()
		s := installation{Root: absolute, DataDir: filepath.Join(absolute, "data"), Listen: *listen, Name: *name, Location: identity.Location}
		if _, err := os.Stat(filepath.Join(absolute, "authority", "control.json")); err == nil {
			s.DataDir = absolute
		}
		if *source != "" {
			if _, err := os.Stat(s.DataDir); !errors.Is(err, os.ErrNotExist) {
				return errors.New("接收迁移需要独立空位置，不能覆盖已有体系")
			}
			m, err := readMaterial(*source)
			if err != nil {
				return err
			}
			if m.Location.SystemID == "" || (m.Location.Composition != s.Location.Composition && m.Location.Compatibility == "") {
				return errors.New("源体系与目的地发布组合不兼容")
			}
			s.Source = &m.Location
			s.Location.SystemID = m.Location.SystemID
		} else {
			runtime, err := assembly.Open(assembly.Request{DataDir: s.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
			if err != nil {
				return err
			}
			var token string
			if runtime.UserControl().SystemID() == "" {
				token, err = runtime.UserControl().InitializeOwner("所有者")
			} else {
				token, err = runtime.UserControl().RecoverOwner()
			}
			if err == nil {
				s.Location.SystemID = runtime.UserControl().SystemID()
				err = s.vault().Save(s.Location.SystemID, "owner", token)
			}
			closeErr := runtime.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
		identity.Location = s.Location
		if err := s.vault().Save(ownerRecoveryScope(s.DataDir), "owner-recovery", connectionID()); err != nil {
			return err
		}
		data, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		if err := s.vault().Save("installation", "identity", string(data)); err != nil {
			return err
		}
		if err := s.save(); err != nil {
			return err
		}
		// Probe local binding; actual remote reachability remains an explicit host/network condition.
		probe, err := net.Listen("tcp", s.Listen)
		if err != nil {
			return fmt.Errorf("主机尚不能监听所选入口: %w", err)
		}
		probe.Close()
		if err := installOSService(s); err != nil {
			return err
		}
		if *output != "" {
			if err := writePublic(*output, s.Location); err != nil {
				return err
			}
		}
		return writeJSON(stdout, map[string]any{"status": "installed", "location": s.Location, "message": "服务已安装；外部设备仍须能到达所选主机地址"})
	}
	s, identity, err := loadInstallation(absolute)
	if err != nil {
		return err
	}
	if args[0] == "service-run" {
		return runManagedService(ctx, s, identity)
	}
	if args[0] == "service-recover" {
		d, err := readSharedMCPDescriptor(filepath.Join(s.DataDir, "runtime", "mcp-service.json"))
		if err != nil {
			return err
		}
		proof, err := s.vault().Load(ownerRecoveryScope(s.DataDir), "owner-recovery")
		if err != nil {
			return err
		}
		h := hostConnector{descriptor: d}
		var result any
		if err := h.controlCall(ctx, "recover", proof, struct{}{}, &result); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]string{"status": "ready", "message": "本机管理连接已恢复"})
	}
	client, err := remote.Client(s.Location, nil)
	if err != nil {
		return err
	}
	credential, err := s.vault().Load(s.Location.SystemID, "owner")
	if err != nil {
		return errors.New("部署主机管理入口尚未准备或需要恢复")
	}
	path := "/remote/enrollment/"
	var result any
	switch args[0] {
	case "service-invite":
		id := connectionID()
		var e contract.Enrollment
		if err := remoteCall(ctx, client, s.Location, path+"invite", credential, map[string]string{"id": id}, &e); err != nil {
			return err
		}
		m := connectionMaterial{Location: s.Location, EnrollmentID: id, Permissions: []contract.Permission{contract.ReadPermission, contract.MaintainPermission, contract.ManagePermission}}
		if *output != "" {
			if err := writePublic(*output, m); err != nil {
				return err
			}
		}
		result = m
	case "service-approve":
		if *operation == "" {
			var entries []contract.Enrollment
			if err := remoteCall(ctx, client, s.Location, path+"list", credential, struct{}{}, &entries); err != nil {
				return err
			}
			for _, e := range entries {
				if e.Status == "pending" {
					var p any
					if err := remoteCall(ctx, client, s.Location, path+"preview", credential, map[string]string{"id": e.ID}, &p); err != nil {
						return err
					}
					if err := writeJSON(stdout, p); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if strings.TrimSpace(*marker) == "" {
			return errors.New("请核对目标宿主的接入标记")
		}
		if strings.TrimSpace(*decision) == "" {
			return errors.New("请先运行 service-approve 核对预览，再用 --decision 提交该预览中的 enrollment.decision")
		}
		if err := remoteCall(ctx, client, s.Location, path+"decide", credential, map[string]any{"id": *operation, "marker": *marker, "decision": *decision, "accept": *accept}, &result); err != nil {
			return err
		}
	default:
		return errors.New("未知服务命令")
	}
	return writeJSON(stdout, result)
}

func writePublic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

type managedServiceState string

const (
	managedServiceStateUnknown      managedServiceState = ""
	managedServiceStateStopped      managedServiceState = "stopped"
	managedServiceStateStartPending managedServiceState = "start_pending"
	managedServiceStateStopPending  managedServiceState = "stop_pending"
	managedServiceStateRunning      managedServiceState = "running"
	managedServiceStateOther        managedServiceState = "other"
)

type managedServiceSnapshot struct {
	Exists         bool
	WasRunning     bool                // Active/running intent (Running or StartPending); NEVER alone proves readiness.
	State          managedServiceState // Exact SCM lifecycle state (populated by real inspectOSService).
	PID            int                 // Live OS process ID when available from SCM.
	LiveExecutable string              // Verified live OS process image path when observable.
	Executable     string              // Configured SCM BinaryPathName executable.
}

func (s managedServiceSnapshot) isPending() bool {
	return s.State == managedServiceStateStartPending ||
		s.State == managedServiceStateStopPending ||
		s.State == managedServiceStateOther
}

func (s managedServiceSnapshot) isStopped() bool {
	if !s.Exists {
		return true
	}
	if s.State != managedServiceStateUnknown {
		return s.State == managedServiceStateStopped
	}
	return !s.WasRunning
}

func (s managedServiceSnapshot) needsStop() bool {
	return s.Exists && !s.isStopped()
}

func (s managedServiceSnapshot) preservesRunningIntent() bool {
	if !s.Exists {
		return false
	}
	if s.State != managedServiceStateUnknown {
		return s.State == managedServiceStateRunning || s.State == managedServiceStateStartPending
	}
	return s.WasRunning
}

func (s managedServiceSnapshot) isConfirmedRunning() bool {
	if !s.Exists {
		return false
	}
	if s.State != managedServiceStateUnknown {
		return s.State == managedServiceStateRunning
	}
	return s.WasRunning
}

func (s managedServiceSnapshot) isConfirmedRunningWithExecutable(expectedExe string) bool {
	if !s.isConfirmedRunning() {
		return false
	}
	if strings.TrimSpace(expectedExe) != "" && !sameExecutablePath(s.Executable, expectedExe) {
		return false
	}
	if strings.TrimSpace(s.LiveExecutable) != "" && strings.TrimSpace(expectedExe) != "" && !sameExecutablePath(s.LiveExecutable, expectedExe) {
		return false
	}
	return true
}

// parseServiceExecutable extracts argv[0] from a Windows SCM BinaryPathName
// command line (supporting both quoted paths containing spaces and unquoted paths).
func parseServiceExecutable(cmdLine string) string {
	s := strings.TrimSpace(cmdLine)
	if s == "" {
		return ""
	}
	if s[0] == '"' {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '"' {
				return strings.TrimSpace(b.String())
			}
			if s[i] == '\\' && i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			b.WriteByte(s[i])
		}
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i]
		}
	}
	return s
}

type managedOSHooks struct {
	inspect   func(installation) (managedServiceSnapshot, error)
	stop      func(installation) error
	upgrade   func(installation, string) error
	configure func(installation, string) error
	install   func(installation) error
}

func defaultManagedOSHooks() managedOSHooks {
	return managedOSHooks{
		inspect:   inspectOSService,
		stop:      stopOSService,
		upgrade:   upgradeOSService,
		configure: configureOSServiceBinary,
		install:   installOSService,
	}
}

func saveManagedInstallationConfig(cfg installation, existingID remote.Identity) error {
	idCopy := existingID
	idCopy.Location = cfg.Location
	idData, err := json.Marshal(idCopy)
	if err != nil {
		return err
	}
	if err := cfg.vault().Save("installation", "identity", string(idData)); err != nil {
		return err
	}
	return cfg.save()
}

func newManagedUpgradeLiveClient(originCfg, targetCfg installation, existingID remote.Identity, targetComposition, oldExe string, serviceExists, initialRunning bool, hooks managedOSHooks, stderr io.Writer) *localLiveServiceClient {
	flagPath := filepath.Join(targetCfg.DataDir, "runtime", serviceProbingFlagFile)
	live := newLocalLiveServiceClient(targetCfg.DataDir, targetComposition, stderr, nil)
	knownRunning := initialRunning
	targetProbeRunning := false

	cleanupProbingFlagIfStopped := func(checkCtx context.Context) error {
		probeAfter := inspectSharedMCPDescriptor(checkCtx, live.probingDescriptorPath())
		switch probeAfter.State {
		case descriptorAlive:
			return errors.New("托管探测服务仍在运行（已保留发现文件）")
		case descriptorUnknown:
			return probeAfter.Err
		case descriptorDead:
			removeDescriptorIfMatches(live.probingDescriptorPath(), probeAfter.Descriptor)
		}
		if err := os.Remove(flagPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("清理托管服务探测门禁标志失败: %w", err)
		}
		return nil
	}

	live.managedStartProbing = func(ctx context.Context, executable string) (string, int, error) {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		existing := inspectSharedMCPDescriptor(ctx, live.probingDescriptorPath())
		switch existing.State {
		case descriptorAlive:
			if !existing.Status.Admitting && (targetComposition == "" || existing.Status.CompositionIdentity == targetComposition) {
				var idResp map[string]string
				if iErr := localDescriptorJSONCall(ctx, existing.Descriptor, http.MethodGet, controlPrefix+"identity", nil, nil, &idResp); iErr == nil {
					knownRunning = true
					targetProbeRunning = true
					return existing.Descriptor.ServiceIdentity, existing.Descriptor.PID, nil
				}
			}
			if existing.Status.Admitting {
				return "", 0, errors.New("托管目标服务已开放业务，不能重复启动探测实例")
			}
			if stopErr := live.managedStopProbing(ctx); stopErr != nil {
				return "", 0, fmt.Errorf("停止既有不匹配托管探测服务失败（已保留发现文件）: %w", stopErr)
			}
		case descriptorUnknown:
			return "", 0, existing.Err
		case descriptorDead:
			removeDescriptorIfMatches(live.probingDescriptorPath(), existing.Descriptor)
		}
		if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
			return "", 0, err
		}
		if err := os.WriteFile(flagPath, []byte("probing\n"), 0o600); err != nil {
			return "", 0, err
		}
		if err := saveManagedInstallationConfig(targetCfg, existingID); err != nil {
			_ = os.Remove(flagPath)
			return "", 0, err
		}
		if err := hooks.upgrade(targetCfg, executable); err != nil {
			// R19-1: hooks.upgrade may have already launched the target process before
			// startup confirmation failed; explicitly stop it before removing the probe flag.
			knownRunning = true
			targetProbeRunning = true
			if hooks.stop != nil {
				if stopErr := hooks.stop(targetCfg); stopErr == nil {
					knownRunning = false
					targetProbeRunning = false
					checkCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					_ = cleanupProbingFlagIfStopped(checkCtx)
					cancel()
				}
			}
			return "", 0, err
		}
		knownRunning = true
		targetProbeRunning = true
		deadline := time.Now().Add(60 * time.Second)
		var lastErr error
		for time.Now().Before(deadline) {
			if err := ctx.Err(); err != nil {
				if stopErr := hooks.stop(targetCfg); stopErr == nil {
					knownRunning = false
					targetProbeRunning = false
					checkCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					_ = cleanupProbingFlagIfStopped(checkCtx)
					cancel()
				}
				return "", 0, err
			}
			d, st, pErr := live.liveProbingDescriptor(ctx)
			if pErr == nil && !st.Admitting {
				var idResp map[string]string
				if iErr := localDescriptorJSONCall(ctx, d, "GET", controlPrefix+"identity", nil, nil, &idResp); iErr == nil {
					return d.ServiceIdentity, d.PID, nil
				} else {
					lastErr = iErr
				}
			} else if pErr != nil {
				lastErr = pErr
			}
			time.Sleep(100 * time.Millisecond)
		}
		if stopErr := hooks.stop(targetCfg); stopErr == nil {
			knownRunning = false
			targetProbeRunning = false
			checkCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = cleanupProbingFlagIfStopped(checkCtx)
			cancel()
		}
		return "", 0, fmt.Errorf("等待托管服务进入探测就绪状态超时: %w", lastErr)
	}
	live.managedStopProbing = func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		probeIns := inspectSharedMCPDescriptor(ctx, live.probingDescriptorPath())
		if probeIns.State == descriptorUnknown {
			return probeIns.Err
		}
		_, flagErr := os.Stat(flagPath)
		needStop := flagErr == nil || probeIns.State == descriptorAlive || targetProbeRunning
		if !needStop && hooks.inspect != nil {
			if snap, iErr := hooks.inspect(targetCfg); iErr == nil && snap.isPending() {
				needStop = true
			}
		}
		if needStop {
			if stopErr := hooks.stop(targetCfg); stopErr != nil {
				return stopErr
			}
			knownRunning = false
			targetProbeRunning = false
		}
		return cleanupProbingFlagIfStopped(ctx)
	}
	live.managedStopService = func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		probeIns := inspectSharedMCPDescriptor(ctx, live.probingDescriptorPath())
		if probeIns.State == descriptorUnknown {
			return probeIns.Err
		}
		mainIns := inspectSharedMCPDescriptor(ctx, live.mainDescriptorPath())
		if mainIns.State == descriptorUnknown {
			return mainIns.Err
		}
		if probeIns.State != descriptorAlive && mainIns.State != descriptorAlive && !knownRunning && !targetProbeRunning {
			scmPending := false
			if hooks.inspect != nil {
				if snap, iErr := hooks.inspect(targetCfg); iErr == nil && snap.isPending() {
					scmPending = true
				}
			}
			if !scmPending {
				if probeIns.State == descriptorDead {
					removeDescriptorIfMatches(live.probingDescriptorPath(), probeIns.Descriptor)
				}
				if mainIns.State == descriptorDead {
					removeDescriptorIfMatches(live.mainDescriptorPath(), mainIns.Descriptor)
				}
				if remErr := os.Remove(flagPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
					return fmt.Errorf("清理托管服务探测门禁标志失败: %w", remErr)
				}
				return nil
			}
		}
		if stopErr := hooks.stop(targetCfg); stopErr != nil {
			return stopErr
		}
		knownRunning = false
		targetProbeRunning = false
		if err := cleanupProbingFlagIfStopped(ctx); err != nil {
			return err
		}
		mainAfter := inspectSharedMCPDescriptor(ctx, live.mainDescriptorPath())
		switch mainAfter.State {
		case descriptorAlive:
			return errors.New("托管服务仍在运行（已保留发现文件）")
		case descriptorUnknown:
			return mainAfter.Err
		case descriptorDead:
			removeDescriptorIfMatches(live.mainDescriptorPath(), mainAfter.Descriptor)
		}
		return nil
	}
	live.managedUpdateEntry = func(ctx context.Context, j *boundedstore.UpgradeJournal) error {
		return saveManagedInstallationConfig(targetCfg, existingID)
	}
	live.managedRestoreEntry = func(ctx context.Context, j boundedstore.UpgradeJournal) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cleanupProbingFlagIfStopped(ctx); err != nil {
			return err
		}
		cfgToRestore := originCfg
		if len(j.Activation.OldServiceConfig) > 0 {
			var parsed installation
			if err := json.Unmarshal(j.Activation.OldServiceConfig, &parsed); err != nil {
				return fmt.Errorf("解析原托管服务配置快照失败: %w", err)
			}
			cfgToRestore = parsed
		}
		if err := saveManagedInstallationConfig(cfgToRestore, existingID); err != nil {
			return err
		}
		restoreExe := strings.TrimSpace(j.Activation.OldExecutable)
		if restoreExe == "" {
			restoreExe = oldExe
		}
		if restoreExe == "" {
			if serviceExists {
				return errors.New("缺少原系统托管服务可执行路径，拒绝使用新程序替代回退")
			}
			return nil
		}
		if hooks.configure != nil {
			return hooks.configure(cfgToRestore, restoreExe)
		}
		return nil
	}
	live.managedRestartOld = func(ctx context.Context, oldExecutable string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cleanupProbingFlagIfStopped(ctx); err != nil {
			return err
		}
		mainIns := inspectSharedMCPDescriptor(ctx, live.mainDescriptorPath())
		if mainIns.State == descriptorUnknown {
			return mainIns.Err
		}
		restoreExe := strings.TrimSpace(oldExecutable)
		if restoreExe == "" {
			restoreExe = oldExe
		}
		mismatchedLiveMain := false
		if mainIns.State == descriptorAlive && mainIns.Status.Admitting {
			liveExe := resolveLiveServiceExecutable(mainIns.Descriptor.PID, mainIns.Status.Executable)
			if restoreExe == "" || liveExe == "" || sameExecutablePath(liveExe, restoreExe) {
				knownRunning = true
				return nil
			}
			mismatchedLiveMain = true
		}
		if mainIns.State == descriptorDead {
			removeDescriptorIfMatches(live.mainDescriptorPath(), mainIns.Descriptor)
		}
		if restoreExe == "" {
			return errors.New("缺少原系统托管服务可执行路径，拒绝使用新程序替代重启")
		}
		if (targetProbeRunning || mismatchedLiveMain) && hooks.stop != nil {
			if err := hooks.stop(originCfg); err != nil {
				return fmt.Errorf("重启原托管服务前停止既有目标进程失败: %w", err)
			}
			knownRunning = false
			targetProbeRunning = false
		}
		if err := saveManagedInstallationConfig(originCfg, existingID); err != nil {
			return err
		}
		if err := hooks.upgrade(originCfg, restoreExe); err != nil {
			return err
		}
		knownRunning = true
		return nil
	}
	return live
}

const (
	managedServiceUpgradeJournalSchema    = "ownward.managed-service-upgrade/v1"
	managedServiceUpgradeJournalFile      = "service-upgrade.json"
	managedServiceUpgradePhaseSwitching   = "switching"
	managedServiceUpgradePhaseConfigSaved = "config_saved"
	managedServiceUpgradePhaseSwitched    = "switched"
	managedServiceUpgradePhaseRollingBack = "rolling_back"
	managedServiceUpgradePhaseRolledBack  = "rolled_back"
)

type managedServiceUpgradeJournal struct {
	Schema            string          `json:"schema"`
	Phase             string          `json:"phase"` // "switching" | "config_saved" | "switched" | "rolling_back" | "rolled_back"
	TargetComposition string          `json:"target_composition"`
	OldExecutable     string          `json:"old_executable,omitempty"`
	NewExecutable     string          `json:"new_executable"`
	ServiceExists     bool            `json:"service_exists"`
	WasRunning        bool            `json:"was_running"`
	OldServiceConfig  json.RawMessage `json:"old_service_config"`
	CreatedAt         string          `json:"created_at"`
}

func managedServiceUpgradeJournalPath(root string) string {
	return filepath.Join(filepath.Clean(root), "protected", managedServiceUpgradeJournalFile)
}

func readManagedServiceUpgradeJournal(root string) (managedServiceUpgradeJournal, error) {
	data, err := os.ReadFile(managedServiceUpgradeJournalPath(root))
	if err != nil {
		return managedServiceUpgradeJournal{}, err
	}
	var j managedServiceUpgradeJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return managedServiceUpgradeJournal{}, err
	}
	if j.Schema != managedServiceUpgradeJournalSchema {
		return managedServiceUpgradeJournal{}, errors.New("托管服务升级日志格式无效")
	}
	return j, nil
}

func writeManagedServiceUpgradeJournal(root string, j managedServiceUpgradeJournal) error {
	path := managedServiceUpgradeJournalPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".service-upgrade-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return boundedstore.ReplaceFileDurable(tmpPath, path)
}

func removeManagedServiceUpgradeJournal(root string) error {
	err := os.Remove(managedServiceUpgradeJournalPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func hasExistingManagedServiceUpgradeJournal(root string) bool {
	_, err := os.Stat(managedServiceUpgradeJournalPath(root))
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func sameExecutablePath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func managedServiceSwitchAlreadyApplied(existing installation, j managedServiceUpgradeJournal, snap managedServiceSnapshot) bool {
	if j.Phase == managedServiceUpgradePhaseRollingBack || j.Phase == managedServiceUpgradePhaseRolledBack {
		return false
	}
	if j.TargetComposition == "" || existing.Location.Composition != j.TargetComposition {
		return false
	}
	// R17-7 / R19-2: Never claim an OS service switch already applied when the OS
	// service is missing or in a pending/transitional SCM state (e.g. StartPending / StopPending).
	if !snap.Exists || snap.isPending() {
		return false
	}
	if !sameExecutablePath(snap.Executable, j.NewExecutable) {
		return false
	}
	if strings.TrimSpace(snap.LiveExecutable) != "" && !sameExecutablePath(snap.LiveExecutable, j.NewExecutable) {
		return false
	}
	// R18-1 / R19-2 / R21-2: In-progress forward phases ("switching" / "config_saved")
	// require confirmed Running readiness for originally-running or previously-missing
	// services. Once the switch was already confirmed and durably marked "switched",
	// a later normal user stop does NOT invalidate the already-completed switch.
	if j.Phase == managedServiceUpgradePhaseSwitched {
		return snap.isStopped() || snap.isConfirmedRunningWithExecutable(j.NewExecutable)
	}
	if j.WasRunning || !j.ServiceExists {
		return snap.isConfirmedRunningWithExecutable(j.NewExecutable)
	}
	return snap.isStopped() || snap.isConfirmedRunningWithExecutable(j.NewExecutable)
}

// managedServiceRollbackAlreadyApplied reconciles a durable reverse-direction
// journal ("rolling_back" / "rolled_back") against persisted installation config
// and live SCM state (R20-1 / R21-2). It NEVER matches forward phases ("switching" /
// "config_saved" / "switched"), so an unfinished forward obligation can never be
// discarded merely because the service still happens to point to the old binary.
func managedServiceRollbackAlreadyApplied(existing installation, j managedServiceUpgradeJournal, snap managedServiceSnapshot) bool {
	if j.Phase != managedServiceUpgradePhaseRollingBack && j.Phase != managedServiceUpgradePhaseRolledBack {
		return false
	}
	if len(j.OldServiceConfig) == 0 {
		return false
	}
	var originCfg installation
	if err := json.Unmarshal(j.OldServiceConfig, &originCfg); err != nil {
		return false
	}
	if originCfg.Location.Composition == "" || existing.Location.Composition != originCfg.Location.Composition {
		return false
	}
	if originCfg.Location.Compatibility != "" && existing.Location.Compatibility != originCfg.Location.Compatibility {
		return false
	}
	if !j.ServiceExists {
		// R18-1: Never erase a missing-service install obligation while a partial
		// OS service registration still exists.
		return !snap.Exists
	}
	if !snap.Exists || snap.isPending() {
		return false
	}
	oldExe := strings.TrimSpace(j.OldExecutable)
	if oldExe == "" || !sameExecutablePath(snap.Executable, oldExe) {
		return false
	}
	if strings.TrimSpace(snap.LiveExecutable) != "" && !sameExecutablePath(snap.LiveExecutable, oldExe) {
		return false
	}
	// R21-2: Once restoration was already confirmed and durably marked "rolled_back",
	// a subsequent normal user stop must NOT invalidate closure of the completed rollback.
	if j.Phase == managedServiceUpgradePhaseRolledBack {
		return snap.isStopped() || snap.isConfirmedRunningWithExecutable(oldExe)
	}
	if j.WasRunning {
		return snap.isConfirmedRunningWithExecutable(oldExe)
	}
	return snap.isStopped() || snap.isConfirmedRunningWithExecutable(oldExe)
}

// managedServiceUntouchedPreSwitch reconciles a pre-mutation "switching" journal
// that never altered persisted config or OS service state (e.g. crash before
// hooks.stop, or hooks.stop failed while journal cleanup was blocked, R21-1).
// It strictly requires EVERY pre-upgrade baseline fact (config, existence, binary,
// live image, and running/stopped state) to remain 100% untouched, and NEVER
// matches "config_saved", stopped-mid-upgrade running services, pending SCM
// states, or partial missing-service registrations.
func managedServiceUntouchedPreSwitch(existing installation, j managedServiceUpgradeJournal, snap managedServiceSnapshot) bool {
	if j.Phase != managedServiceUpgradePhaseSwitching {
		return false
	}
	if len(j.OldServiceConfig) == 0 {
		return false
	}
	var originCfg installation
	if err := json.Unmarshal(j.OldServiceConfig, &originCfg); err != nil {
		return false
	}
	if originCfg.Location.Composition == "" || existing.Location.Composition != originCfg.Location.Composition {
		return false
	}
	if originCfg.Location.Compatibility != "" && existing.Location.Compatibility != originCfg.Location.Compatibility {
		return false
	}
	if !j.ServiceExists {
		return !snap.Exists
	}
	if !snap.Exists || snap.isPending() {
		return false
	}
	oldExe := strings.TrimSpace(j.OldExecutable)
	if oldExe == "" || !sameExecutablePath(snap.Executable, oldExe) {
		return false
	}
	if strings.TrimSpace(snap.LiveExecutable) != "" && !sameExecutablePath(snap.LiveExecutable, oldExe) {
		return false
	}
	if j.WasRunning {
		return snap.isConfirmedRunningWithExecutable(oldExe)
	}
	return snap.isStopped()
}

func managedInstallationNeedsUpgrade(existing installation, verified composition.Verification, targetContract boundedstore.DataContract) bool {
	return existing.Location.Composition != verified.Composition ||
		(existing.Location.Compatibility != "" && existing.Location.Compatibility != targetContract.CompatibilityDigest()) ||
		hasExistingUpgradeJournal(existing.DataDir) ||
		hasExistingHandoverJournal(existing.DataDir) ||
		hasExistingManagedServiceUpgradeJournal(existing.Root) ||
		hasExistingServiceProbingFlag(existing.DataDir)
}

func loadReceiverTransferState(cfg installation) (receiverState, bool, error) {
	raw, err := cfg.vault().Load("installation", "receiver")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return receiverState{}, false, nil
		}
		return receiverState{}, false, fmt.Errorf("检查接收端交接状态失败: %w", err)
	}
	var rec receiverState
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return receiverState{}, false, fmt.Errorf("解析接收端交接状态失败: %w", err)
	}
	return rec, true, nil
}

func checkPendingReceiverTransfer(cfg installation) error {
	rec, ok, err := loadReceiverTransferState(cfg)
	if err != nil || !ok {
		return err
	}
	if rec.ID != "" && rec.Status != "" && rec.Status != "cancelled" {
		return fmt.Errorf("当前接收端存在未完成交接（%s，状态 %s），变更目标组合将使已签发接管许可失效；请先完成接管或取消交接后再升级", rec.ID, rec.Status)
	}
	return nil
}

// inspectTargetAcceptedWork checks whether the target managed service has already
// accepted irreversible work (an active DataDir store or a non-cancelled receiver
// transfer in prepared/ready/active state, R22-1). Once true, failure compensation
// MUST NEVER revert the committed target identity/config back to originCfg.
func inspectTargetAcceptedWork(cfg installation) (bool, string, error) {
	emptyDest, emptyErr := isAbsentOrEmptyRuntimeShell(cfg.DataDir)
	if emptyErr != nil {
		return false, "", fmt.Errorf("核实目标数据目录状态失败: %w", emptyErr)
	}
	if !emptyDest {
		return true, "活动资料库", nil
	}
	rec, ok, recErr := loadReceiverTransferState(cfg)
	if recErr != nil {
		return false, "", recErr
	}
	if ok && rec.ID != "" && rec.Status != "" && rec.Status != "cancelled" {
		return true, fmt.Sprintf("迁移交接（%s，状态 %s）", rec.ID, rec.Status), nil
	}
	return false, "", nil
}

// checkUnconsumedReceiverTransferForActiveStore allows upgrading an already-active
// receiver (whose consumed permit stays idempotently confirmable across compatible
// upgrades, R16-3), while refusing upgrades if an unconsumed prepared/ready transfer
// is still awaiting takeover.
func checkUnconsumedReceiverTransferForActiveStore(ctx context.Context, cfg installation) error {
	rec, ok, err := loadReceiverTransferState(cfg)
	if err != nil || !ok {
		return err
	}
	if rec.ID == "" || rec.Status == "" || rec.Status == "cancelled" || rec.Status == "active" {
		return nil
	}
	if state, sErr := assembly.ReadLocalIdentity(ctx, cfg.DataDir); sErr == nil &&
		state.Access != nil && state.Access.Handoff != nil &&
		state.Access.Handoff.Phase == "active" && state.Access.Handoff.ID == rec.ID {
		return nil
	}
	return fmt.Errorf("当前接收端存在尚未完成接管的交接（%s，状态 %s），变更目标组合将使已签发接管许可失效；请先完成接管或取消交接后再升级", rec.ID, rec.Status)
}

func rollbackDataLessManagedInstallation(ctx context.Context, existing installation, existingID remote.Identity, hooks managedOSHooks) (installation, assembly.UpgradeResult, error) {
	if err := ctx.Err(); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	lockDir := filepath.Join(existing.Root, "protected")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	lock, err := acquireServiceStartupLockContext(ctx, filepath.Join(lockDir, "service-upgrade.lock"), 60*time.Second)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	defer lock.release()
	return rollbackDataLessManagedInstallationLocked(ctx, existing, existingID, hooks)
}

func rollbackDataLessManagedInstallationLocked(ctx context.Context, existing installation, existingID remote.Identity, hooks managedOSHooks) (installation, assembly.UpgradeResult, error) {
	if err := ctx.Err(); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	if persisted, persistedID, loadErr := loadInstallation(existing.Root); loadErr == nil {
		existing = persisted
		existingID = persistedID
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, loadErr
	}
	j, err := readManagedServiceUpgradeJournal(existing.Root)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	snap, sErr := hooks.inspect(existing)
	if sErr != nil {
		return installation{}, assembly.UpgradeResult{}, sErr
	}
	// R20-1 / R21-1 / R21-2: If durable rollback/compensation already restored origin
	// config and confirmed original service state, OR if a pre-mutation "switching"
	// journal never altered config or service state (e.g. first stop failed while
	// journal cleanup was blocked), cleanly finalize and remove the stale journal
	// with 0 OS actions and without touching any active store or transfer!
	if managedServiceRollbackAlreadyApplied(existing, j, snap) || managedServiceUntouchedPreSwitch(existing, j, snap) {
		if j.Phase != managedServiceUpgradePhaseRolledBack {
			j.Phase = managedServiceUpgradePhaseRolledBack
			if wErr := writeManagedServiceUpgradeJournal(existing.Root, j); wErr != nil {
				return installation{}, assembly.UpgradeResult{}, wErr
			}
		}
		if err := removeManagedServiceUpgradeJournal(existing.Root); err != nil {
			return installation{}, assembly.UpgradeResult{}, err
		}
		return existing, assembly.UpgradeResult{
			Status:    "rolled_back",
			Phase:     "rolled_back",
			Finalized: true,
			Message:   "已核实托管服务处于升级前配置与原版本程序并清理残留切换日志",
		}, nil
	}
	// R16-4: Reconcile current DataDir & receiver transfer facts BEFORE stopping
	// or reverting config/SCM! Once the switched service has accepted a pending
	// transfer or activated a live store, data-less rollback MUST fail closed.
	if emptyDest, emptyErr := isAbsentOrEmptyRuntimeShell(existing.DataDir); emptyErr != nil {
		return installation{}, assembly.UpgradeResult{}, emptyErr
	} else if !emptyDest {
		return installation{}, assembly.UpgradeResult{}, errors.New("该托管服务在版本切换后已存在活动资料库，禁止按无库切换日志直接回退原配置与程序；请运行 --upgrade 核实并清理残留切换日志")
	}
	if err := checkPendingReceiverTransfer(existing); err != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("禁止无库回退以免破坏已绑定交接目标: %w", err)
	}

	originCfg := existing
	if len(j.OldServiceConfig) > 0 {
		if err := json.Unmarshal(j.OldServiceConfig, &originCfg); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("解析原托管服务配置快照失败: %w", err)
		}
	}
	stoppedRunning := false
	if snap.needsStop() {
		if err := hooks.stop(existing); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("停止托管服务以执行回退失败: %w", err)
		}
		if snapAfterStop, aErr := hooks.inspect(existing); aErr != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实托管服务已停止以执行回退失败（恢复日志已保留）: %w", aErr)
		} else if !snapAfterStop.isStopped() {
			return installation{}, assembly.UpgradeResult{}, errors.New("回退前托管服务未确认完全退出（恢复日志已保留），拒绝在目标进程存活时覆盖配置")
		}
		stoppedRunning = true
	}
	// Re-verify quiescent state after stopping to close any TOCTOU window where
	// a transfer or activation arrived right before stop completed.
	restartCurrent := func(cause error) error {
		restartExe := strings.TrimSpace(snap.Executable)
		if restartExe == "" {
			restartExe = strings.TrimSpace(j.NewExecutable)
		}
		if stoppedRunning && restartExe != "" {
			if rErr := hooks.upgrade(existing, restartExe); rErr != nil {
				return errors.Join(cause, fmt.Errorf("恢复当前版本托管服务失败: %w", rErr))
			}
		}
		return cause
	}
	if emptyDest, emptyErr := isAbsentOrEmptyRuntimeShell(existing.DataDir); emptyErr != nil {
		return installation{}, assembly.UpgradeResult{}, restartCurrent(emptyErr)
	} else if !emptyDest {
		return installation{}, assembly.UpgradeResult{}, restartCurrent(errors.New("停止服务期间接收端已接管活动资料库，已取消无库回退"))
	}
	if err := checkPendingReceiverTransfer(existing); err != nil {
		return installation{}, assembly.UpgradeResult{}, restartCurrent(fmt.Errorf("停止服务期间出现未完成交接，已取消无库回退: %w", err))
	}

	// R20-1: Durably record reverse rollback direction BEFORE mutating config/SCM.
	if j.Phase != managedServiceUpgradePhaseRollingBack {
		j.Phase = managedServiceUpgradePhaseRollingBack
		if err := writeManagedServiceUpgradeJournal(existing.Root, j); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("记录托管服务回退状态失败: %w", err)
		}
	}
	if err := saveManagedInstallationConfig(originCfg, existingID); err != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("恢复原托管配置失败: %w", err)
	}
	if !j.ServiceExists {
		// R18-1: If a partial install registered a new OS service before failing,
		// do NOT erase service-upgrade.json while that registration still exists
		// (otherwise a later retry would misclassify it as a preexisting stopped service).
		if snapAfter, sErr := hooks.inspect(originCfg); sErr != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实补装服务状态失败（恢复日志已保留）: %w", sErr)
		} else if snapAfter.Exists {
			return installation{}, assembly.UpgradeResult{}, errors.New("部分补装已注册系统服务，无法自动撤销该系统服务注册（恢复日志已保留）；请排除启动障碍后重试 --upgrade 完成启动，或先手动移除残留系统服务后再回退")
		}
	}
	if j.OldExecutable != "" {
		if j.WasRunning || hooks.configure == nil {
			if err := hooks.upgrade(originCfg, j.OldExecutable); err != nil {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("恢复重启原托管服务失败（恢复日志已保留供重试）: %w", err)
			}
			if snapAfter, sErr := hooks.inspect(originCfg); sErr != nil {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实原托管服务恢复运行状态失败（恢复日志已保留）: %w", sErr)
			} else if snapAfter.isPending() ||
				(strings.TrimSpace(snapAfter.LiveExecutable) != "" && !sameExecutablePath(snapAfter.LiveExecutable, j.OldExecutable)) ||
				(snapAfter.State != managedServiceStateUnknown && !snapAfter.isConfirmedRunningWithExecutable(j.OldExecutable)) {
				return installation{}, assembly.UpgradeResult{}, errors.New("未能确认原版本托管服务已恢复至运行就绪状态（恢复日志已保留供重试）")
			}
		} else if j.ServiceExists {
			if err := hooks.configure(originCfg, j.OldExecutable); err != nil {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("恢复原托管服务程序路径失败（恢复日志已保留供重试）: %w", err)
			}
			if snapAfter, sErr := hooks.inspect(originCfg); sErr != nil {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实原托管服务配置状态失败（恢复日志已保留）: %w", sErr)
			} else if snapAfter.isPending() ||
				(snapAfter.State != managedServiceStateUnknown && (!snapAfter.Exists || !snapAfter.isStopped() || !sameExecutablePath(snapAfter.Executable, j.OldExecutable))) {
				return installation{}, assembly.UpgradeResult{}, errors.New("未能确认已停止托管服务已恢复为原程序路径（恢复日志已保留供重试）")
			}
		}
	}
	// R20-1: Durably persist confirmed rolled_back phase BEFORE removing journal so
	// an interruption or delete failure preserves closure eligibility even after takeover.
	j.Phase = managedServiceUpgradePhaseRolledBack
	if err := writeManagedServiceUpgradeJournal(existing.Root, j); err != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("记录托管服务已完成回退状态失败: %w", err)
	}
	if err := removeManagedServiceUpgradeJournal(existing.Root); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	return originCfg, assembly.UpgradeResult{
		Status:    "rolled_back",
		Phase:     "rolled_back",
		Finalized: true,
		Message:   "已恢复未接管托管服务的升级前配置与原版本程序",
	}, nil
}

// upgradeDataLessManagedInstallationLocked MUST be invoked while holding
// Root/protected/service-upgrade.lock with fresh locked-baseline facts (R17-6).
func upgradeDataLessManagedInstallationLocked(ctx context.Context, originCfg, updated installation, existingID remote.Identity, oldCfgBytes []byte, oldExe, newExe string, serviceExists, wasRunning bool, currentSnap managedServiceSnapshot, existingJournal *managedServiceUpgradeJournal, hooks managedOSHooks) (installation, assembly.UpgradeResult, error) {
	if err := ctx.Err(); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	// R15-3 / R17-6: Check receiver transfer state STRICTLY INSIDE the lock
	// BEFORE stopping or mutating config!
	if err := checkPendingReceiverTransfer(originCfg); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}

	targetExe := strings.TrimSpace(newExe)
	if targetExe == "" && existingJournal != nil {
		targetExe = strings.TrimSpace(existingJournal.NewExecutable)
	}

	// R15-1: Persist durable recovery journal inside Root/protected/ (NEVER DataDir!)
	// STRICTLY BEFORE stopping the OS service or mutating installation config!
	j := managedServiceUpgradeJournal{
		Schema:            managedServiceUpgradeJournalSchema,
		Phase:             managedServiceUpgradePhaseSwitching,
		TargetComposition: updated.Location.Composition,
		OldExecutable:     oldExe,
		NewExecutable:     targetExe,
		ServiceExists:     serviceExists,
		WasRunning:        wasRunning,
		OldServiceConfig:  append(json.RawMessage(nil), oldCfgBytes...),
		CreatedAt:         time.Now().UTC().Format(time.RFC3339Nano),
	}
	if existingJournal != nil {
		j = *existingJournal
		journalChanged := false
		if targetExe != "" && !sameExecutablePath(j.NewExecutable, targetExe) {
			// R23-1 (same-class): Durably persist any newly adopted target executable
			// BEFORE stopping or mutating SCM/config so recovery journal never lags behind.
			j.NewExecutable = targetExe
			journalChanged = true
		}
		if j.Phase == managedServiceUpgradePhaseRollingBack || j.Phase == managedServiceUpgradePhaseRolledBack {
			// Resuming a forward retry after an incomplete rollback (e.g. R18-1 partial install):
			// durably flip direction back to forward switching before touching SCM/config.
			j.Phase = managedServiceUpgradePhaseSwitching
			journalChanged = true
		}
		if journalChanged {
			if err := writeManagedServiceUpgradeJournal(originCfg.Root, j); err != nil {
				return installation{}, assembly.UpgradeResult{}, err
			}
		}
	} else {
		if err := writeManagedServiceUpgradeJournal(originCfg.Root, j); err != nil {
			return installation{}, assembly.UpgradeResult{}, err
		}
	}

	if currentSnap.needsStop() {
		if err := hooks.stop(originCfg); err != nil {
			var errs []error
			errs = append(errs, fmt.Errorf("停止未接管托管服务失败: %w", err))
			// R21-1: On a fresh pre-mutation attempt where the original service is
			// confirmed still running untouched, record durable terminal rolled_back
			// before removing the journal and NEVER silently ignore removal errors!
			if existingJournal == nil && j.Phase == managedServiceUpgradePhaseSwitching {
				if snapAfter, sErr := hooks.inspect(originCfg); sErr == nil && snapAfter.isConfirmedRunningWithExecutable(oldExe) {
					j.Phase = managedServiceUpgradePhaseRolledBack
					if wErr := writeManagedServiceUpgradeJournal(originCfg.Root, j); wErr != nil {
						errs = append(errs, fmt.Errorf("记录未切换停服失败收尾状态失败（切换日志已保留，可安全取消或续接）: %w", wErr))
					} else if remErr := removeManagedServiceUpgradeJournal(originCfg.Root); remErr != nil {
						errs = append(errs, fmt.Errorf("清理未切换托管服务日志失败（原服务未受影响，可安全取消或续接）: %w", remErr))
					}
				}
			}
			return installation{}, assembly.UpgradeResult{}, errors.Join(errs...)
		}
	}
	preserveAcceptedTarget := func(errs []error, workDesc string, alreadyStopped bool) error {
		// R22-1: Once the target service has accepted prepared/ready/active work
		// (or activated DataDir), NEVER revert updated -> originCfg or erase the
		// recovery journal! Keep target running (restarting if stopped) and leave
		// service-upgrade.json in config_saved so cross-process --upgrade can finalize.
		snapT, tErr := hooks.inspect(updated)
		if tErr != nil {
			errs = append(errs, fmt.Errorf("保全已受理工作时核实目标服务状态失败: %w", tErr))
		} else if alreadyStopped || snapT.isStopped() {
			useInstall := !serviceExists && hooks.install != nil && (!snapT.Exists || targetExe == "" || sameExecutablePath(snapT.Executable, targetExe))
			if useInstall {
				if rErr := hooks.install(updated); rErr != nil {
					errs = append(errs, fmt.Errorf("保全已受理工作并重启目标托管服务失败（目标配置与恢复日志已保留，请重试 --upgrade）: %w", rErr))
				}
			} else if hooks.upgrade != nil {
				if rErr := hooks.upgrade(updated, targetExe); rErr != nil {
					errs = append(errs, fmt.Errorf("保全已受理工作并重启目标托管服务失败（目标配置与恢复日志已保留，请重试 --upgrade）: %w", rErr))
				}
			}
		}
		errs = append(errs, fmt.Errorf("目标托管服务已受理%s，禁止回退原版本身份；已保留目标配置与恢复日志，请直接完成接管或重试 --upgrade 确认收口", workDesc))
		return errors.Join(errs...)
	}
	restoreOrigin := func(cause error, targetTouchedSCM bool) error {
		var errs []error
		errs = append(errs, cause)
		restoredOK := true
		targetConfirmedStopped := true
		if targetTouchedSCM {
			// R22-1 (Check 1, pre-stop): Before stopping or reverting target, check
			// whether the launched target already accepted transfer/data work.
			if accepted, workDesc, checkErr := inspectTargetAcceptedWork(updated); checkErr != nil {
				errs = append(errs, fmt.Errorf("补偿前核实目标已受理工作失败（目标配置与恢复日志已保留）: %w", checkErr))
				return errors.Join(errs...)
			} else if accepted {
				return preserveAcceptedTarget(errs, workDesc, false)
			}
			// R19-1: Target SCM action failed (or post-action state was unconfirmed);
			// the target process may already be running or StartPending. We MUST
			// explicitly stop and confirm target exit BEFORE rewriting config or
			// invoking hooks.upgrade(originCfg, oldExe), because ChangeServiceConfigW
			// + StartServiceW(ERROR_SERVICE_ALREADY_RUNNING) never replaces a live process!
			stoppedTarget := false
			snapNow, sErr := hooks.inspect(originCfg)
			if sErr != nil {
				targetConfirmedStopped = false
				restoredOK = false
				errs = append(errs, fmt.Errorf("补偿前核实目标托管服务状态失败（恢复日志已保留）: %w", sErr))
				if stopErr := hooks.stop(originCfg); stopErr != nil {
					errs = append(errs, fmt.Errorf("补偿前尝试停止目标托管服务失败: %w", stopErr))
				}
			} else if snapNow.needsStop() {
				if stopErr := hooks.stop(originCfg); stopErr != nil {
					targetConfirmedStopped = false
					restoredOK = false
					errs = append(errs, fmt.Errorf("补偿前停止目标托管服务失败（恢复日志已保留）: %w", stopErr))
				} else if snapAfterStop, aErr := hooks.inspect(originCfg); aErr != nil {
					targetConfirmedStopped = false
					restoredOK = false
					errs = append(errs, fmt.Errorf("补偿前核实目标托管服务已退出失败（恢复日志已保留）: %w", aErr))
				} else if !snapAfterStop.isStopped() {
					targetConfirmedStopped = false
					restoredOK = false
					errs = append(errs, errors.New("补偿前目标托管服务未确认完全退出（恢复日志已保留），拒绝在目标进程存活时恢复旧配置"))
				} else {
					stoppedTarget = true
				}
			}
			if !targetConfirmedStopped {
				return errors.Join(errs...)
			}
			// R22-1 (Check 2, post-stop TOCTOU): Re-verify after target is quiescent
			// that no transfer or activation arrived right before stop completed!
			if acceptedAfter, workDescAfter, checkErrAfter := inspectTargetAcceptedWork(updated); checkErrAfter != nil {
				errs = append(errs, fmt.Errorf("停服后核实目标已受理工作失败（目标配置与恢复日志已保留）: %w", checkErrAfter))
				if stoppedTarget && hooks.upgrade != nil {
					_ = hooks.upgrade(updated, targetExe)
				}
				return errors.Join(errs...)
			} else if acceptedAfter {
				return preserveAcceptedTarget(errs, workDescAfter, stoppedTarget)
			}
		}
		// R20-1: Durably persist reverse compensation direction BEFORE writing
		// origin config or restarting oldExe, so any interruption after oldExe
		// starts (even if oldExe subsequently accepts a transfer/live store) can
		// be safely reconciled and closed without deadlocking recovery entrypoints.
		j.Phase = managedServiceUpgradePhaseRollingBack
		if wErr := writeManagedServiceUpgradeJournal(originCfg.Root, j); wErr != nil {
			restoredOK = false
			errs = append(errs, fmt.Errorf("记录托管服务补偿回退状态失败（恢复日志已保留）: %w", wErr))
			return errors.Join(errs...)
		}
		if rErr := saveManagedInstallationConfig(originCfg, existingID); rErr != nil {
			restoredOK = false
			errs = append(errs, fmt.Errorf("恢复原托管配置失败: %w", rErr))
		}
		if restoredOK && oldExe != "" {
			if wasRunning {
				if rErr := hooks.upgrade(originCfg, oldExe); rErr != nil {
					restoredOK = false
					errs = append(errs, fmt.Errorf("恢复重启原托管服务失败: %w", rErr))
				} else if snapRestored, rInspectErr := hooks.inspect(originCfg); rInspectErr != nil {
					restoredOK = false
					errs = append(errs, fmt.Errorf("核实原托管服务恢复运行失败（恢复日志已保留）: %w", rInspectErr))
				} else if !snapRestored.isConfirmedRunningWithExecutable(oldExe) {
					restoredOK = false
					errs = append(errs, errors.New("未能确认原版本托管服务已实际恢复运行就绪（恢复日志已保留）"))
				}
			} else if serviceExists {
				if hooks.configure != nil {
					if rErr := hooks.configure(originCfg, oldExe); rErr != nil {
						restoredOK = false
						errs = append(errs, fmt.Errorf("恢复原托管服务程序路径失败: %w", rErr))
					} else if snapRestored, rInspectErr := hooks.inspect(originCfg); rInspectErr != nil {
						restoredOK = false
						errs = append(errs, fmt.Errorf("核实原托管服务配置恢复失败（恢复日志已保留）: %w", rInspectErr))
					} else if !snapRestored.Exists || !snapRestored.isStopped() || !sameExecutablePath(snapRestored.Executable, oldExe) {
						restoredOK = false
						errs = append(errs, errors.New("未能确认已停止托管服务已恢复为原程序路径（恢复日志已保留）"))
					}
				} else if targetTouchedSCM {
					restoredOK = false
					errs = append(errs, errors.New("缺少原程序路径恢复钩子，无法确认已停止托管服务已恢复原路径（恢复日志已保留）"))
				}
			}
		} else if !serviceExists {
			// R18-1: When installing a previously-missing OS service fails partway
			// (e.g. CreateService succeeded before startup failed), NEVER delete
			// service-upgrade.json unless hooks.inspect confirms the service is still
			// absent! Retaining ServiceExists=false preserves the install-and-start
			// obligation across identical retries without altering preexisting stopped services.
			if snapAfter, sErr := hooks.inspect(originCfg); sErr != nil || snapAfter.Exists {
				restoredOK = false
			}
		}
		if restoredOK {
			// R20-1: Durably persist confirmed rolled_back before removing journal,
			// and NEVER silently ignore journal deletion errors.
			j.Phase = managedServiceUpgradePhaseRolledBack
			if wErr := writeManagedServiceUpgradeJournal(originCfg.Root, j); wErr != nil {
				errs = append(errs, fmt.Errorf("记录托管服务已完成补偿恢复状态失败: %w", wErr))
			} else if remErr := removeManagedServiceUpgradeJournal(originCfg.Root); remErr != nil {
				errs = append(errs, fmt.Errorf("清理已完成恢复的托管服务切换日志失败（原服务已确认恢复，可安全重试收口）: %w", remErr))
			}
		}
		return errors.Join(errs...)
	}
	// Re-verify quiescent receiver state AFTER hooks.stop (closes TOCTOU window if
	// a handoff transfer arrived or activated right before the old service stopped!).
	if err := checkPendingReceiverTransfer(originCfg); err != nil {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(err, false)
	}
	if emptyDest, emptyErr := isAbsentOrEmptyRuntimeShell(originCfg.DataDir); emptyErr != nil {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(emptyErr, false)
	} else if !emptyDest {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(errors.New("停止服务期间接收端已接管数据目录，已恢复原版本服务；请重新执行 --upgrade 以走完整数据升级流程"), false)
	}
	if err := saveManagedInstallationConfig(updated, existingID); err != nil {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("保存升级后托管配置失败: %w", err), false)
	}
	j.Phase = managedServiceUpgradePhaseConfigSaved
	if err := writeManagedServiceUpgradeJournal(originCfg.Root, j); err != nil {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(err, false)
	}
	// R17-7 / R23-1: When the OS service is missing (e.g. prior install saved config before
	// SCM creation failed, or service was removed), actually install/start it rather
	// than skipping both branches with 0 OS actions and falsely reporting ready.
	// If a partial install previously registered the service at a different path,
	// use hooks.upgrade(targetExe) so allowBinaryUpdate=true safely updates SCM.
	expectRunning := !serviceExists || wasRunning || hooks.configure == nil
	useInstall := !serviceExists && hooks.install != nil && (!currentSnap.Exists || targetExe == "" || sameExecutablePath(currentSnap.Executable, targetExe))
	if useInstall {
		if err := hooks.install(updated); err != nil {
			return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("补装托管系统服务失败: %w", err), true)
		}
	} else if expectRunning {
		if hooks.upgrade == nil {
			return installation{}, assembly.UpgradeResult{}, restoreOrigin(errors.New("未检测到已注册的系统托管服务且缺少安装钩子，无法完成服务切换"), false)
		}
		if err := hooks.upgrade(updated, targetExe); err != nil {
			return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("切换并启动新版本托管服务失败: %w", err), true)
		}
	} else {
		if err := hooks.configure(updated, targetExe); err != nil {
			return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("更新已停止托管服务程序路径失败: %w", err), true)
		}
	}
	// R19-1 / R19-2: Verify post-action SCM readiness before clearing recovery journal.
	// Never finalize when SCM is still pending (StartPending/StopPending), when the
	// observable live process mismatches targetExe, or when a state-aware inspect fails
	// to confirm the required post-switch state.
	snapAfter, sErr := hooks.inspect(updated)
	if sErr != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实目标托管服务切换后状态失败（恢复日志已保留）: %w", sErr)
	}
	if snapAfter.isPending() {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("目标托管服务仍处于未就绪状态（%s），未完成切换", snapAfter.State), true)
	}
	if strings.TrimSpace(snapAfter.LiveExecutable) != "" && targetExe != "" && !sameExecutablePath(snapAfter.LiveExecutable, targetExe) {
		return installation{}, assembly.UpgradeResult{}, restoreOrigin(fmt.Errorf("目标托管服务实际运行程序（%s）与目标程序（%s）不一致", snapAfter.LiveExecutable, targetExe), true)
	}
	if snapAfter.State != managedServiceStateUnknown {
		if expectRunning {
			if !snapAfter.isConfirmedRunningWithExecutable(targetExe) {
				return installation{}, assembly.UpgradeResult{}, restoreOrigin(errors.New("目标托管服务未确认处于目标程序的运行就绪状态"), true)
			}
		} else if !snapAfter.Exists || !snapAfter.isStopped() || (targetExe != "" && !sameExecutablePath(snapAfter.Executable, targetExe)) {
			return installation{}, assembly.UpgradeResult{}, restoreOrigin(errors.New("已停止托管服务未确认更新为目标程序路径"), true)
		}
	}
	// R21-2 (symmetric forward closure): Durably persist confirmed "switched"
	// before deleting the journal so a delete failure or subsequent normal user
	// stop never invalidates an already-confirmed switch.
	j.Phase = managedServiceUpgradePhaseSwitched
	if err := writeManagedServiceUpgradeJournal(originCfg.Root, j); err != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("记录托管服务已完成切换状态失败: %w", err)
	}
	if err := removeManagedServiceUpgradeJournal(originCfg.Root); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	return updated, assembly.UpgradeResult{
		Status:    "ready",
		Phase:     "service_switched",
		Finalized: true,
		Message:   "已完成未接管托管服务的程序版本切换并保留原有 ServiceID/SystemID/TLS 证书与未接管状态",
	}, nil
}

// resumeCommittedTargetWithAcceptedWorkLocked completes forward activation of an
// already-committed target config (Phase=config_saved, existing.Location == TargetComposition)
// that has already accepted transfer/data work but is not yet confirmed running (R22-1).
// It NEVER reverts to originCfg and NEVER blocks on the target's own accepted work.
func resumeCommittedTargetWithAcceptedWorkLocked(ctx context.Context, existing installation, j managedServiceUpgradeJournal, snap managedServiceSnapshot, newExe string, hooks managedOSHooks) (installation, assembly.UpgradeResult, error) {
	if err := ctx.Err(); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	targetExe := strings.TrimSpace(newExe)
	if targetExe == "" {
		targetExe = strings.TrimSpace(j.NewExecutable)
	}
	currentSnap := snap
	if currentSnap.needsStop() {
		if err := hooks.stop(existing); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("续接已受理业务的目标托管服务前停止既有进程失败（目标配置与恢复日志已保留）: %w", err)
		}
		snapStopped, aErr := hooks.inspect(existing)
		if aErr != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实目标托管服务退出状态失败（目标配置与恢复日志已保留）: %w", aErr)
		}
		if !snapStopped.isStopped() {
			return installation{}, assembly.UpgradeResult{}, errors.New("目标托管服务未确认完全退出（目标配置与恢复日志已保留），请重试 --upgrade")
		}
		currentSnap = snapStopped
	}
	// R23-1: Durably persist the adopted target executable BEFORE invoking any
	// external OS action (install/upgrade/configure), so service-upgrade.json
	// strictly matches the binary actually installed/started/configured in SCM
	// even if journal deletion fails or the process is interrupted mid-flight.
	if targetExe != "" && !sameExecutablePath(j.NewExecutable, targetExe) {
		j.NewExecutable = targetExe
		if err := writeManagedServiceUpgradeJournal(existing.Root, j); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("记录续接目标程序路径失败（目标配置与恢复日志已保留）: %w", err)
		}
	}
	expectRunning := !j.ServiceExists || j.WasRunning || hooks.configure == nil
	useInstall := !j.ServiceExists && hooks.install != nil && (!currentSnap.Exists || targetExe == "" || sameExecutablePath(currentSnap.Executable, targetExe))
	if useInstall {
		if err := hooks.install(existing); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("续接补装并启动已受理业务的目标托管服务失败（目标配置与恢复日志已保留，请重试 --upgrade）: %w", err)
		}
	} else if expectRunning {
		if err := hooks.upgrade(existing, targetExe); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("续接启动已受理业务的目标托管服务失败（目标配置与恢复日志已保留，请重试 --upgrade）: %w", err)
		}
	} else {
		if err := hooks.configure(existing, targetExe); err != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("续接配置已受理业务的目标托管服务失败（目标配置与恢复日志已保留，请重试 --upgrade）: %w", err)
		}
	}
	snapAfter, sErr := hooks.inspect(existing)
	if sErr != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("核实已受理业务的目标托管服务就绪状态失败（目标配置与恢复日志已保留）: %w", sErr)
	}
	if snapAfter.isPending() ||
		(strings.TrimSpace(snapAfter.LiveExecutable) != "" && targetExe != "" && !sameExecutablePath(snapAfter.LiveExecutable, targetExe)) {
		return installation{}, assembly.UpgradeResult{}, errors.New("已受理业务的目标托管服务尚未进入目标程序运行就绪状态（目标配置与恢复日志已保留，请重试 --upgrade）")
	}
	if snapAfter.State != managedServiceStateUnknown {
		if expectRunning {
			if !snapAfter.isConfirmedRunningWithExecutable(targetExe) {
				return installation{}, assembly.UpgradeResult{}, errors.New("未能确认已受理业务的目标托管服务已运行就绪（目标配置与恢复日志已保留，请重试 --upgrade）")
			}
		} else if !snapAfter.Exists || !snapAfter.isStopped() || (targetExe != "" && !sameExecutablePath(snapAfter.Executable, targetExe)) {
			return installation{}, assembly.UpgradeResult{}, errors.New("未能确认已停止的目标托管服务程序路径已更新（目标配置与恢复日志已保留，请重试 --upgrade）")
		}
	}
	j.Phase = managedServiceUpgradePhaseSwitched
	if err := writeManagedServiceUpgradeJournal(existing.Root, j); err != nil {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("记录目标托管服务已完成切换状态失败: %w", err)
	}
	if err := removeManagedServiceUpgradeJournal(existing.Root); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	return existing, assembly.UpgradeResult{
		Status:    "ready",
		Phase:     "service_switched",
		Finalized: true,
		Message:   "已续接完成已受理业务的目标托管服务切换并保留既有交接与资料",
	}, nil
}

func upgradeManagedInstallation(ctx context.Context, existing installation, existingID remote.Identity, verified composition.Verification, targetContract boundedstore.DataContract, bundleDir, newExe string, keepRollback bool, hooks managedOSHooks, stderr io.Writer) (installation, assembly.UpgradeResult, error) {
	if hooks.inspect == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务检查钩子，拒绝停服升级")
	}
	if hooks.stop == nil || hooks.upgrade == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务控制钩子，无法完成托管升级")
	}

	// R17-6: Acquire the per-installation service-upgrade.lock BEFORE reading ANY
	// mutable config, journal, SCM snapshot, or receiver transfer state, and always
	// re-read ground truth inside the lock so concurrent waiters NEVER act on or
	// roll back to a stale pre-upgrade baseline!
	lockDir := filepath.Join(existing.Root, "protected")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	svcLock, err := acquireServiceStartupLockContext(ctx, filepath.Join(lockDir, "service-upgrade.lock"), 60*time.Second)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	defer svcLock.release()

	if persisted, persistedID, loadErr := loadInstallation(existing.Root); loadErr == nil {
		existing = persisted
		existingID = persistedID
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, loadErr
	}

	// Step 1: Load any durable origin snapshot from an interrupted upgrade/handover FIRST
	// AND enforce pre-stop phase admission BEFORE stopping any healthy service (R10-4)!
	var savedOldExe string
	var savedWasRunning bool
	var savedOldCfgBytes json.RawMessage
	hasUpgradeJournal := false
	hasHandoverJournal := false
	var managedSvcJournal *managedServiceUpgradeJournal
	if mj, mjErr := readManagedServiceUpgradeJournal(existing.Root); mjErr == nil {
		mjCopy := mj
		managedSvcJournal = &mjCopy
		savedOldExe = strings.TrimSpace(mj.OldExecutable)
		savedWasRunning = mj.WasRunning
		savedOldCfgBytes = mj.OldServiceConfig
	} else if !errors.Is(mjErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("未接管托管服务升级日志损坏: %w", mjErr)
	}
	if managedSvcJournal == nil {
		if j, jErr := boundedstore.ReadUpgradeJournal(existing.DataDir); jErr == nil {
			hasUpgradeJournal = true
			if j.Phase == boundedstore.UpgradePhaseActivated {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("存在未收口的上一次托管升级观察期（操作 %s）；当前服务保持运行，请先执行 ownward service-install --data-dir %s --commit 确认回收，或 --rollback 回退", j.ID, existing.Root)
			}
			if j.Phase != boundedstore.UpgradePhaseRollingBack &&
				j.Phase != boundedstore.UpgradePhaseRestoringService &&
				j.Phase != boundedstore.UpgradePhaseCommitting &&
				j.TargetComposition != verified.Composition {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("存在面向另一版本组合的未完成托管升级（%s，阶段 %s）；当前服务保持运行，请使用原目标版本续接", j.ID, j.Phase)
			}
			savedOldExe = strings.TrimSpace(j.Activation.OldExecutable)
			savedWasRunning = j.Activation.WasServiceRunning
			savedOldCfgBytes = j.Activation.OldServiceConfig
		} else if !errors.Is(jErr, os.ErrNotExist) {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("升级日志损坏: %w", jErr)
		}
		if !hasUpgradeJournal {
			if h, hErr := boundedstore.ReadHandoverJournal(existing.DataDir); hErr == nil {
				hasHandoverJournal = true
				savedOldExe = strings.TrimSpace(h.Activation.OldExecutable)
				savedWasRunning = h.Activation.WasServiceRunning
				savedOldCfgBytes = h.Activation.OldServiceConfig
			} else if !errors.Is(hErr, os.ErrNotExist) {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
			}
		}
	}

	// Step 2: Inspect live SCM state STRICTLY INSIDE the lock BEFORE stopping ANY service (R8-8 / R17-6)!
	snap, err := hooks.inspect(existing)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}

	// R17-6 / R19-2: If a concurrent peer already completed this exact target upgrade while
	// we waited on service-upgrade.lock (no unfinished journal/flag, SCM is NOT pending,
	// and configured + observable live binary match target), return idempotently with 0 stops!
	if managedSvcJournal == nil && !hasUpgradeJournal && !hasHandoverJournal && !hasExistingServiceProbingFlag(existing.DataDir) &&
		existing.Location.Composition == verified.Composition &&
		(existing.Location.Compatibility == "" || existing.Location.Compatibility == targetContract.CompatibilityDigest()) &&
		snap.Exists && !snap.isPending() &&
		(sameExecutablePath(snap.Executable, newExe) || strings.TrimSpace(newExe) == "") &&
		(strings.TrimSpace(snap.LiveExecutable) == "" || strings.TrimSpace(newExe) == "" || sameExecutablePath(snap.LiveExecutable, newExe)) {
		return existing, assembly.UpgradeResult{
			Status:    "ready",
			Phase:     "already_current",
			Finalized: true,
			Message:   "托管服务已是目标版本，无需重复切换",
		}, nil
	}

	originCfg := existing
	var oldCfgBytes []byte
	var oldExe string
	var wasRunning bool
	if len(savedOldCfgBytes) > 0 {
		if uErr := json.Unmarshal(savedOldCfgBytes, &originCfg); uErr != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("解析原托管服务配置快照失败: %w", uErr)
		}
		oldCfgBytes = append([]byte(nil), savedOldCfgBytes...)
		oldExe = savedOldExe
		wasRunning = savedWasRunning
	} else {
		if snap.Exists && strings.TrimSpace(snap.Executable) == "" {
			return installation{}, assembly.UpgradeResult{}, errors.New("无法解析原系统托管服务可执行路径，拒绝停服升级")
		}
		oldExe = strings.TrimSpace(snap.Executable)
		wasRunning = snap.preservesRunningIntent()
		oldCfgBytes, err = json.Marshal(originCfg)
		if err != nil {
			return installation{}, assembly.UpgradeResult{}, err
		}
	}

	if managedSvcJournal != nil {
		// R16-4: Reconcile live SCM & persisted config first. If the coordinator
		// exited right before deleting service-upgrade.json AFTER the switch had
		// already completed (even if the switched service later accepted a transfer
		// or activated a live store!), cleanly finalize and remove the stale journal
		// without stopping or disrupting the running service.
		if managedServiceSwitchAlreadyApplied(existing, *managedSvcJournal, snap) {
			if remErr := removeManagedServiceUpgradeJournal(existing.Root); remErr != nil {
				return installation{}, assembly.UpgradeResult{}, remErr
			}
			if existing.Location.Composition == verified.Composition &&
				(existing.Location.Compatibility == "" || existing.Location.Compatibility == targetContract.CompatibilityDigest()) {
				return existing, assembly.UpgradeResult{
					Status:    "ready",
					Phase:     "service_switched",
					Finalized: true,
					Message:   "已核实托管服务版本切换已完成并清理残留切换日志",
				}, nil
			}
			// Stale journal cleared; recompute baseline from the now-current installation for a newer target.
			managedSvcJournal = nil
			originCfg = existing
			oldExe = strings.TrimSpace(snap.Executable)
			wasRunning = snap.preservesRunningIntent()
			oldCfgBytes, err = json.Marshal(originCfg)
			if err != nil {
				return installation{}, assembly.UpgradeResult{}, err
			}
		} else if managedServiceRollbackAlreadyApplied(existing, *managedSvcJournal, snap) || managedServiceUntouchedPreSwitch(existing, *managedSvcJournal, snap) {
			// R20-1 / R21-1 / R21-2: Durable rollback/compensation already restored
			// origin config & original service state, OR a pre-mutation "switching"
			// journal never altered config or service state (e.g. first stop failed
			// while journal cleanup was blocked). Safely close the stale journal and
			// fall through to Step 3 with a fresh baseline so active-store or fresh
			// upgrades proceed cleanly while preserving current running/stopped state.
			if remErr := removeManagedServiceUpgradeJournal(existing.Root); remErr != nil {
				return installation{}, assembly.UpgradeResult{}, remErr
			}
			managedSvcJournal = nil
			originCfg = existing
			oldExe = strings.TrimSpace(snap.Executable)
			wasRunning = snap.preservesRunningIntent()
			oldCfgBytes, err = json.Marshal(originCfg)
			if err != nil {
				return installation{}, assembly.UpgradeResult{}, err
			}
		} else {
			if managedSvcJournal.TargetComposition != "" && managedSvcJournal.TargetComposition != verified.Composition {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("存在面向另一版本组合的未完成未接管服务升级（阶段 %s）；当前状态已保留，请使用原目标版本续接或 --rollback 回退", managedSvcJournal.Phase)
			}
			// R22-1: If target config is already committed (config_saved) and target
			// has already accepted transfer/data work while not yet confirmed running,
			// resume target startup/confirmation forward without reverting or deadlocking
			// behind the target's own accepted work!
			if managedSvcJournal.Phase == managedServiceUpgradePhaseConfigSaved &&
				managedSvcJournal.TargetComposition == verified.Composition &&
				existing.Location.Composition == verified.Composition {
				if acceptedWork, _, workErr := inspectTargetAcceptedWork(existing); workErr != nil {
					return installation{}, assembly.UpgradeResult{}, workErr
				} else if acceptedWork {
					return resumeCommittedTargetWithAcceptedWorkLocked(ctx, existing, *managedSvcJournal, snap, newExe, hooks)
				}
			}
			emptyDest, emptyErr := isAbsentOrEmptyRuntimeShell(existing.DataDir)
			if emptyErr != nil {
				return installation{}, assembly.UpgradeResult{}, emptyErr
			}
			if !emptyDest {
				return installation{}, assembly.UpgradeResult{}, errors.New("存在未完成的无库切换日志，但目标目录已包含活动资料库且当前服务尚未处于可核实收口状态；若原未切换服务已被停止，请先启动原服务后执行 --cancel 或 --upgrade")
			}
			updated := originCfg
			updated.Location.Composition = verified.Composition
			updated.Location.Compatibility = targetContract.CompatibilityDigest()
			return upgradeDataLessManagedInstallationLocked(ctx, originCfg, updated, existingID, oldCfgBytes, oldExe, newExe, managedSvcJournal.ServiceExists, wasRunning, snap, managedSvcJournal, hooks)
		}
	}

	// Step 3: On a fresh upgrade (no existing journal), fail closed on incompatible stores
	// BEFORE stopping the running OS service, and handle unactivated/data-less managed
	// services (such as an empty --receive-from receiver) WITHOUT calling ExecuteUpgrade
	// on DataDir so we NEVER pollute the absent destination directory (R14-4 / R15-1 / R15-3)!
	if !hasUpgradeJournal && !hasHandoverJournal {
		verdict, _, inspectErr := inspectDataDirWithLive(ctx, existing.DataDir, targetContract)
		if inspectErr != nil && !errors.Is(inspectErr, boundedstore.ErrNeedsExclusiveRecovery) {
			return installation{}, assembly.UpgradeResult{}, inspectErr
		}
		if inspectErr == nil && verdict.Action == assembly.ActionReject {
			return installation{}, assembly.UpgradeResult{}, &assembly.CompatibilityError{Err: assembly.ErrIncompatibleStore, Verdict: verdict}
		}
		if inspectErr == nil && verdict.Action == assembly.ActionFresh {
			// Preserve ServiceID, SystemID, TLS keypair/cert, vault and all grants; update ONLY Composition + Compatibility!
			updated := originCfg
			updated.Location.Composition = verified.Composition
			updated.Location.Compatibility = targetContract.CompatibilityDigest()
			return upgradeDataLessManagedInstallationLocked(ctx, originCfg, updated, existingID, oldCfgBytes, oldExe, newExe, snap.Exists, wasRunning, snap, nil, hooks)
		}
		if err := checkUnconsumedReceiverTransferForActiveStore(ctx, originCfg); err != nil {
			return installation{}, assembly.UpgradeResult{}, err
		}
	}

	// Preserve ServiceID, SystemID, TLS keypair/cert, vault and all grants; update ONLY Composition + Compatibility!
	updated := originCfg
	updated.Location.Composition = verified.Composition
	updated.Location.Compatibility = targetContract.CompatibilityDigest()

	// Step 4 (R12-2): NEVER stop the managed service before assembly.ExecuteUpgrade
	// durably writes upgrade.json / handover.json under L1->L2! Stopping is owned
	// solely by ExecuteUpgrade via live.StopUnmanaged (live.managedStopService) AFTER
	// OldExecutable/WasServiceRunning/OldServiceConfig/ServiceRoot are persisted.
	live := newManagedUpgradeLiveClient(originCfg, updated, existingID, verified.Composition, oldExe, snap.Exists, snap.needsStop(), hooks, stderr)

	res, err := assembly.ExecuteUpgrade(ctx, assembly.UpgradeRequest{
		DataDir:          existing.DataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		KeepRollback:     keepRollback,
		Activation: boundedstore.UpgradeActivation{
			Kind:              "managed_service",
			WasServiceRunning: wasRunning,
			OldExecutable:     oldExe,
			NewExecutable:     newExe,
			ServiceRoot:       existing.Root,
			OldServiceConfig:  json.RawMessage(oldCfgBytes),
		},
		Live: live,
	})
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	if res.Status == "rolled_back" {
		return originCfg, res, nil
	}
	return updated, res, nil
}

func cancelManagedInstallation(ctx context.Context, existing installation, existingID remote.Identity, verified composition.Verification, bundleDir string, hooks managedOSHooks, stderr io.Writer) (installation, assembly.UpgradeResult, error) {
	if hooks.inspect == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务检查钩子，拒绝托管取消")
	}
	if hooks.stop == nil || hooks.upgrade == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务控制钩子，无法完成托管取消")
	}
	lockDir := filepath.Join(existing.Root, "protected")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	svcLock, err := acquireServiceStartupLockContext(ctx, filepath.Join(lockDir, "service-upgrade.lock"), 60*time.Second)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	defer svcLock.release()
	if persisted, persistedID, loadErr := loadInstallation(existing.Root); loadErr == nil {
		existing = persisted
		existingID = persistedID
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, loadErr
	}
	if hasExistingManagedServiceUpgradeJournal(existing.Root) {
		restored, res, err := rollbackDataLessManagedInstallationLocked(ctx, existing, existingID, hooks)
		if err != nil {
			return installation{}, assembly.UpgradeResult{}, err
		}
		res.Status = "cancelled"
		res.Phase = "cancelled"
		res.Message = "已取消未接管托管服务升级并恢复原版本程序与配置"
		return restored, res, nil
	}
	originCfg := existing
	var oldCfgBytes json.RawMessage
	var oldExe string
	var wasRunning bool
	if j, jErr := boundedstore.ReadUpgradeJournal(existing.DataDir); jErr == nil {
		oldCfgBytes = j.Activation.OldServiceConfig
		oldExe = strings.TrimSpace(j.Activation.OldExecutable)
		wasRunning = j.Activation.WasServiceRunning
		if len(oldCfgBytes) > 0 {
			if uErr := json.Unmarshal(oldCfgBytes, &originCfg); uErr != nil {
				return installation{}, assembly.UpgradeResult{}, fmt.Errorf("解析原托管服务配置快照失败: %w", uErr)
			}
		}
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("升级日志损坏: %w", jErr)
	}
	snap, err := hooks.inspect(existing)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	live := newManagedUpgradeLiveClient(originCfg, existing, existingID, verified.Composition, oldExe, snap.Exists, snap.needsStop(), hooks, stderr)
	res, err := assembly.CancelUpgrade(ctx, assembly.UpgradeRequest{
		DataDir:          existing.DataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		Activation: boundedstore.UpgradeActivation{
			Kind:              "managed_service",
			ServiceRoot:       existing.Root,
			OldExecutable:     oldExe,
			WasServiceRunning: wasRunning,
			OldServiceConfig:  oldCfgBytes,
		},
		Live: live,
	})
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	return originCfg, res, nil
}

func commitManagedInstallation(ctx context.Context, existing installation, existingID remote.Identity, verified composition.Verification, targetContract boundedstore.DataContract, bundleDir string, hooks managedOSHooks, stderr io.Writer) (assembly.UpgradeResult, error) {
	if hasExistingManagedServiceUpgradeJournal(existing.Root) {
		return assembly.UpgradeResult{}, errors.New("存在未完成的未接管托管服务版本切换，请先执行 --upgrade 续接或 --rollback / --cancel 回退")
	}
	live := newLocalLiveServiceClient(existing.DataDir, verified.Composition, stderr, nil)
	return assembly.CommitUpgrade(ctx, assembly.UpgradeRequest{
		DataDir:          existing.DataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		Activation: boundedstore.UpgradeActivation{
			Kind:        "managed_service",
			ServiceRoot: existing.Root,
		},
		Live: live,
	})
}

func rollbackManagedInstallation(ctx context.Context, existing installation, existingID remote.Identity, verified composition.Verification, targetContract boundedstore.DataContract, bundleDir string, hooks managedOSHooks, stderr io.Writer) (installation, assembly.UpgradeResult, error) {
	if hooks.inspect == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务检查钩子，拒绝托管回退")
	}
	if hooks.stop == nil || hooks.upgrade == nil {
		return installation{}, assembly.UpgradeResult{}, errors.New("缺少系统服务控制钩子，无法完成托管回退")
	}
	lockDir := filepath.Join(existing.Root, "protected")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	svcLock, err := acquireServiceStartupLockContext(ctx, filepath.Join(lockDir, "service-upgrade.lock"), 60*time.Second)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	defer svcLock.release()
	if persisted, persistedID, loadErr := loadInstallation(existing.Root); loadErr == nil {
		existing = persisted
		existingID = persistedID
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, loadErr
	}
	if hasExistingManagedServiceUpgradeJournal(existing.Root) {
		return rollbackDataLessManagedInstallationLocked(ctx, existing, existingID, hooks)
	}

	// Strictly read-only inspection of journal & SCM BEFORE stopping any service!
	originCfg := existing
	var oldCfgBytes json.RawMessage
	var oldExe string
	var targetExe string
	var wasRunning bool
	if j, jErr := boundedstore.ReadUpgradeJournal(existing.DataDir); jErr == nil {
		oldCfgBytes = j.Activation.OldServiceConfig
		oldExe = strings.TrimSpace(j.Activation.OldExecutable)
		targetExe = strings.TrimSpace(j.Activation.NewExecutable)
		wasRunning = j.Activation.WasServiceRunning
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("升级日志损坏: %w", jErr)
	} else if h, hErr := boundedstore.ReadHandoverJournal(existing.DataDir); hErr == nil {
		oldCfgBytes = h.Activation.OldServiceConfig
		oldExe = strings.TrimSpace(h.Activation.OldExecutable)
		targetExe = strings.TrimSpace(h.Activation.NewExecutable)
		wasRunning = h.Activation.WasServiceRunning
	} else if !errors.Is(hErr, os.ErrNotExist) {
		return installation{}, assembly.UpgradeResult{}, fmt.Errorf("兼容切换恢复日志损坏: %w", hErr)
	}

	if len(oldCfgBytes) > 0 {
		if uErr := json.Unmarshal(oldCfgBytes, &originCfg); uErr != nil {
			return installation{}, assembly.UpgradeResult{}, fmt.Errorf("解析原托管服务配置快照失败: %w", uErr)
		}
	}

	snap, err := hooks.inspect(existing)
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	if targetExe == "" {
		targetExe = strings.TrimSpace(snap.Executable)
	}
	if targetExe == "" {
		if curExe, eErr := os.Executable(); eErr == nil {
			targetExe = curExe
		}
	}

	live := newManagedUpgradeLiveClient(originCfg, existing, existingID, verified.Composition, oldExe, snap.Exists, snap.needsStop(), hooks, stderr)
	res, err := assembly.RollbackUpgrade(ctx, assembly.UpgradeRequest{
		DataDir:          existing.DataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		Activation: boundedstore.UpgradeActivation{
			Kind:              "managed_service",
			ServiceRoot:       existing.Root,
			OldExecutable:     oldExe,
			NewExecutable:     targetExe,
			WasServiceRunning: wasRunning,
			OldServiceConfig:  oldCfgBytes,
		},
		Live: live,
	})
	if err != nil {
		return installation{}, assembly.UpgradeResult{}, err
	}
	return originCfg, res, nil
}
