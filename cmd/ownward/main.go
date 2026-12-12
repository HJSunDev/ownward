package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/config"
)

var version = "0.1.0-dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ownward:", err)
		os.Exit(1)
	}
}

func isAllowedCLICommand(command string) bool {
	switch command {
	case "mcp", "mcp-http", "stop", "backup", "restore", "maintain", "rebuild", "version":
		return true
	default:
		return false
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("请指定子命令（例：ownward mcp、ownward stop、ownward backup）")
	}
	command := args[0]
	if !isAllowedCLICommand(command) {
		printUsage(stderr)
		return fmt.Errorf("未知命令 %q", command)
	}
	if command == "version" {
		fmt.Fprintln(stdout, version)
		return nil
	}

	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	dataDir := flags.String("data-dir", "", "Ownward 数据目录")
	var output *string
	var backup *string
	var listen *string
	var token, role *string
	var rebuildStatus *bool
	var rebuildCancel *bool
	switch command {
	case "mcp":
		role = flags.String("role", "", "语义工作进程使用 semantic-worker")
	case "mcp-http":
		listen = flags.String("listen", "127.0.0.1:0", "Streamable HTTP MCP 监听地址，仅允许本机回环地址")
		token = flags.String("token", "", "Streamable HTTP MCP 可选的 Bearer Token")
	case "backup":
		output = flags.String("output", "", "输出备份文件路径")
	case "restore":
		backup = flags.String("backup", "", "待恢复的备份文件")
	case "rebuild":
		rebuildStatus = flags.Bool("status", false, "查看当前可续接重建状态")
		rebuildCancel = flags.Bool("cancel", false, "取消已中断的重建候选世代并清理")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("多余的位置参数: %s", strings.Join(flags.Args(), " "))
	}

	loaded, err := config.Load(*dataDir)
	if err != nil {
		return err
	}

	if command == "stop" {
		return runStopCLI(ctx, loaded.DataDir, stdout)
	}

	vectorBundleDir, err := currentVectorBundleDirectory()
	if err != nil {
		return err
	}
	if command == "mcp" {
		if *role != "" && *role != "semantic-worker" {
			return errors.New("未知 MCP 角色")
		}
		verification, err := assembly.PreflightSharedConnector(assembly.Collaborative, vectorBundleDir)
		if err != nil {
			return err
		}
		return runSharedMCPConnector(ctx, loaded.DataDir, version, verification.Composition, *role, stdout, stderr)
	}

	if command == "restore" {
		if backup == nil || strings.TrimSpace(*backup) == "" {
			return errors.New("restore 必须提供 --backup")
		}
		if err := rejectIfLiveServiceRunning(ctx, loaded.DataDir); err != nil {
			return err
		}
		restoreBackup, absErr := filepath.Abs(*backup)
		if absErr != nil {
			return fmt.Errorf("解析备份路径: %w", absErr)
		}
		runtime, openErr := assembly.Open(assembly.Request{
			DataDir:          loaded.DataDir,
			RestoreBackup:    restoreBackup,
			ProductSemantics: assembly.Collaborative,
			VectorBundleDir:  vectorBundleDir,
		})
		if openErr != nil {
			return openErr
		}
		defer runtime.Close()
		_ = protectDataDirectory(loaded.DataDir)
		return writeJSON(stdout, map[string]any{
			"restored":  *backup,
			"system_id": runtime.UserControl().SystemID(),
		})
	}

	if command == "backup" || command == "maintain" || command == "rebuild" {
		if command == "backup" && (output == nil || strings.TrimSpace(*output) == "") {
			return errors.New("backup 必须提供 --output")
		}
		verification, pErr := assembly.PreflightSharedConnector(assembly.Collaborative, vectorBundleDir)
		if pErr != nil {
			return pErr
		}
		expectedSvcID, _, idErr := sharedMCPIdentity(loaded.DataDir, version, verification.Composition)
		if idErr != nil {
			return idErr
		}
		desc, dErr := discoverMatchingLiveServiceForOps(ctx, loaded.DataDir, expectedSvcID, verification.Composition)
		if dErr != nil {
			return dErr
		}
		if desc != nil {
			ctrl, cErr := readMatchingControlDescriptor(loaded.DataDir, desc)
			if cErr != nil {
				return cErr
			}
			switch command {
			case "backup":
				absOut, absErr := filepath.Abs(*output)
				if absErr != nil {
					return absErr
				}
				var out map[string]string
				if err := callLiveDaemonJSON(ctx, desc.Endpoint, "", ctrl.ControlToken, "backup", map[string]string{"output": absOut}, &out); err != nil {
					return err
				}
				return writeJSON(stdout, map[string]string{"backup": *output})
			case "maintain":
				var out any
				if err := callLiveDaemonJSON(ctx, desc.Endpoint, "", ctrl.ControlToken, "maintain", map[string]string{}, &out); err != nil {
					return err
				}
				return writeJSON(stdout, out)
			case "rebuild":
				action := "run"
				if rebuildCancel != nil && *rebuildCancel {
					action = "cancel"
				} else if rebuildStatus != nil && *rebuildStatus {
					action = "status"
				}
				var out any
				if err := callLiveDaemonJSON(ctx, desc.Endpoint, "", ctrl.ControlToken, "rebuild", map[string]string{"action": action}, &out); err != nil {
					return err
				}
				return writeJSON(stdout, out)
			}
		}
	}

	if command == "backup" || command == "rebuild" {
		mode := "run"
		if command == "rebuild" {
			if rebuildStatus != nil && *rebuildStatus {
				mode = "status"
			}
			if rebuildCancel != nil && *rebuildCancel {
				mode = "cancel"
			}
		}
		dest := ""
		if command == "backup" {
			var err error
			dest, err = filepath.Abs(*output)
			if err != nil {
				return err
			}
		}
		handled, result, err := assembly.OfflineMaintenance(ctx, loaded.DataDir, vectorBundleDir, command, mode, dest)
		if err != nil {
			return err
		}
		if handled {
			return writeJSON(stdout, result)
		}
	}
	runtime, err := assembly.Open(assembly.Request{
		DataDir:             loaded.DataDir,
		AllowDerivedRebuild: command == "rebuild" || command == "backup",
		ProductSemantics:    assembly.Collaborative,
		VectorBundleDir:     vectorBundleDir,
		WarmVector:          command == "mcp-http",
	})
	if err != nil {
		return err
	}
	defer runtime.Close()
	_ = protectDataDirectory(loaded.DataDir)

	kernel := runtime.Kernel()

	switch command {
	case "mcp-http":
		debug.FreeOSMemory()
		if st := runtime.Streaming(); st != nil {
			st.StartShortVectorWorker()
			stopWorker, e := startOrganizationWorker(ctx, st)
			if e != nil {
				fmt.Fprintln(stderr, "可选组织执行器未启动：", e)
			} else {
				defer stopWorker()
			}
		}
		resolvedBearer := ""
		if token != nil {
			resolvedBearer = strings.TrimSpace(*token)
		}
		if resolvedBearer == "" {
			resolvedBearer = strings.TrimSpace(os.Getenv(sharedMCPTokenEnvironment))
		}
		if resolvedBearer == "" {
			resolvedBearer, err = randomHexToken32()
			if err != nil {
				return err
			}
		}
		resolvedControl := strings.TrimSpace(os.Getenv(sharedMCPControlTokenEnvironment))
		if resolvedControl == "" {
			resolvedControl, err = randomHexToken32()
			if err != nil {
				return err
			}
		}
		serviceDescPath := strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment))
		if serviceDescPath == "" {
			serviceDescPath = filepath.Join(loaded.DataDir, "runtime", "mcp-service.json")
		}
		controlDescPath := strings.TrimSpace(os.Getenv(sharedMCPControlDescriptorEnvironment))
		if controlDescPath == "" {
			controlDescPath = filepath.Join(loaded.DataDir, "runtime", "mcp-control.json")
		}
		compID := strings.TrimSpace(os.Getenv(sharedMCPCompositionEnvironment))
		if compID == "" {
			compID = runtime.Composition().Composition
		}
		svcIdentity := strings.TrimSpace(os.Getenv(sharedMCPIdentityEnvironment))
		if svcIdentity == "" {
			if computed, _, idErr := sharedMCPIdentity(loaded.DataDir, version, compID); idErr == nil {
				svcIdentity = computed
			} else {
				svcIdentity = "sha256:" + strings.Repeat("0", 64)
			}
		}
		var idleTimeout time.Duration
		if rawIdle := strings.TrimSpace(os.Getenv(sharedMCPIdleTimeoutEnvironment)); rawIdle != "" {
			if parsed, pErr := time.ParseDuration(rawIdle); pErr == nil && parsed > 0 {
				idleTimeout = parsed
			}
		} else if strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment)) != "" {
			idleTimeout = 15 * time.Minute
		}
		server := productServer(runtime)
		defer server.Close()
		secured := &controlHTTPServer{
			server:          server,
			control:         runtime.UserControl(),
			product:         runtime.Management(),
			kernel:          runtime.UnderlyingKernel(),
			runtime:         runtime,
			generation:      runtime.OperationGeneration,
			dataDir:         loaded.DataDir,
			serviceIdentity: svcIdentity,
			controlToken:    resolvedControl,
		}
		listenAddr := "127.0.0.1:0"
		if listen != nil {
			listenAddr = *listen
		}
		return runHTTPMCPWithOptions(ctx, secured, listenAddr, resolvedBearer, stdout, httpMCPOptions{
			serviceDescriptorPath: serviceDescPath,
			controlDescriptorPath: controlDescPath,
			controlToken:          resolvedControl,
			serviceIdentity:       svcIdentity,
			compositionIdentity:   compID,
			idleTimeout:           idleTimeout,
		})

	case "backup":
		absOut, err := filepath.Abs(*output)
		if err != nil {
			return err
		}
		if err := runtime.Backup(absOut); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]string{"backup": *output})

	case "maintain", "rebuild":
		if command == "rebuild" && rebuildStatus != nil && rebuildCancel != nil && (*rebuildStatus || *rebuildCancel) {
			st := runtime.Streaming()
			if st == nil {
				return errors.New("当前存储不支持分代重建状态查询")
			}
			if *rebuildCancel {
				cancelled, err := st.CancelRebuild(ctx)
				if err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{"cancelled": cancelled})
			}
			state, err := st.RebuildStatus(ctx)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"active": state != nil, "state": state})
		}
		result, err := kernel.Maintain(ctx, command == "rebuild")
		if err != nil {
			return err
		}
		return writeJSON(stdout, result)

	default:
		printUsage(stderr)
		return fmt.Errorf("未知命令 %q", command)
	}
}

func runStopCLI(ctx context.Context, dataDir string, stdout io.Writer) error {
	expectedDataID, err := computeDataIdentity(dataDir)
	if err != nil {
		return err
	}
	runtimeDir := filepath.Join(dataDir, "runtime")
	ctrlPath := filepath.Join(runtimeDir, "mcp-control.json")
	svcPath := filepath.Join(runtimeDir, "mcp-service.json")

	ctrl, ctrlErr := readSharedMCPControlDescriptor(ctrlPath)
	if ctrlErr != nil {
		if errors.Is(ctrlErr, os.ErrNotExist) {
			ins := inspectSharedMCPDescriptor(ctx, svcPath)
			switch ins.State {
			case descriptorAlive:
				return fmt.Errorf("检测到活动守护进程（PID %d）但缺少本机控制令牌 mcp-control.json，无法安全停止", ins.Descriptor.PID)
			case descriptorUnknown:
				if ins.Err != nil {
					return ins.Err
				}
				return errors.New("无法确认是否存在活动守护进程")
			case descriptorDead:
				removeDescriptorIfMatches(svcPath, ins.Descriptor)
			}
			return writeJSON(stdout, map[string]any{"stopped": false, "already_stopped": true})
		}
		return fmt.Errorf("读取本机控制令牌失败: %w", ctrlErr)
	}
	if ctrl.DataIdentity != expectedDataID {
		return errors.New("本机控制令牌的数据目录身份不匹配，拒绝停止非本目录服务")
	}
	if checkProcessLiveness(ctrl.PID) == processLivenessDead {
		_ = os.Remove(ctrlPath)
		if svcDesc, sErr := readSharedMCPDescriptor(svcPath); sErr == nil && svcDesc.PID == ctrl.PID {
			_ = os.Remove(svcPath)
		}
		return writeJSON(stdout, map[string]any{"stopped": false, "already_stopped": true})
	}

	if err := shutdownSharedMCPWithControl(ctx, ctrl.Endpoint, ctrl.ControlToken); err != nil {
		var conflict *shutdownConflictError
		if errors.As(err, &conflict) {
			return fmt.Errorf("物理擦除清理仍在进行中，请等待物理清零完成后再运行 ownward stop（%s）", conflict.Error())
		}
		if isLoopbackConnectionRefused(err) && checkProcessLiveness(ctrl.PID) == processLivenessDead {
			_ = os.Remove(ctrlPath)
			if svcDesc, sErr := readSharedMCPDescriptor(svcPath); sErr == nil && svcDesc.PID == ctrl.PID {
				_ = os.Remove(svcPath)
			}
			return writeJSON(stdout, map[string]any{"stopped": false, "already_stopped": true})
		}
		return err
	}
	waitDaemonProcessDeadWithTimeout(ctx, ctrl.PID, 10*time.Second)
	if checkProcessLiveness(ctrl.PID) != processLivenessDead {
		return errors.New("停服请求已受理，但尚未确认服务进程退出")
	}
	if cur, rErr := readSharedMCPControlDescriptor(ctrlPath); rErr == nil && cur.PID == ctrl.PID {
		_ = os.Remove(ctrlPath)
	}
	if svcDesc, sErr := readSharedMCPDescriptor(svcPath); sErr == nil && svcDesc.PID == ctrl.PID {
		_ = os.Remove(svcPath)
	}
	return writeJSON(stdout, map[string]any{"stopped": true, "pid": ctrl.PID})
}

func computeDataIdentity(dataDir string) (string, error) {
	norm, err := normalizeDataDirectory(dataDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(norm))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// discoverMatchingLiveServiceForOps enforces strict DataIdentity + ServiceIdentity + CompositionIdentity
// verification before delegating backup/maintain/rebuild to a live daemon (§4.1.2 #2).
func discoverMatchingLiveServiceForOps(ctx context.Context, dataDir, expectedServiceIdentity, expectedCompositionIdentity string) (*sharedMCPDescriptor, error) {
	expectedDataID, err := computeDataIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	ctrlPath := filepath.Join(dataDir, "runtime", "mcp-control.json")
	ins := inspectSharedMCPDescriptor(ctx, descPath)
	switch ins.State {
	case descriptorAbsent:
		return nil, nil
	case descriptorDead:
		removeDescriptorIfMatches(descPath, ins.Descriptor)
		removeControlDescriptorIfDead(ctrlPath, ins.Descriptor)
		return nil, nil
	case descriptorUnknown:
		if ins.Err != nil {
			return nil, ins.Err
		}
		return nil, errors.New("无法确认资料目录是否存在活动守护进程，已拒绝执行")
	case descriptorAlive:
		if ins.Descriptor == nil || ins.Descriptor.DataIdentity != expectedDataID {
			return nil, errors.New("发现文件的目录身份与当前数据目录不一致，拒绝委托")
		}
		if ins.Descriptor.ServiceIdentity != expectedServiceIdentity ||
			ins.Status.ServiceIdentity != expectedServiceIdentity ||
			ins.Status.CompositionIdentity != expectedCompositionIdentity {
			return nil, fmt.Errorf("检测到另一版本的活动守护进程正在运行（PID %d），拒绝静默跨版本委托；请先运行 ownward stop 停止旧服务后再试", ins.Descriptor.PID)
		}
		return ins.Descriptor, nil
	default:
		return nil, nil
	}
}

func readMatchingControlDescriptor(dataDir string, serviceDesc *sharedMCPDescriptor) (*sharedMCPControlDescriptor, error) {
	ctrlPath := filepath.Join(dataDir, "runtime", "mcp-control.json")
	ctrl, err := readSharedMCPControlDescriptor(ctrlPath)
	if err != nil {
		return nil, fmt.Errorf("读取本机控制令牌失败: %w", err)
	}
	if serviceDesc != nil && (ctrl.PID != serviceDesc.PID || ctrl.ServiceIdentity != serviceDesc.ServiceIdentity || ctrl.Endpoint != serviceDesc.Endpoint || ctrl.DataIdentity != serviceDesc.DataIdentity) {
		return nil, errors.New("本机控制令牌与活动服务实例不匹配")
	}
	return ctrl, nil
}

func rejectIfLiveServiceRunning(ctx context.Context, dataDir string) error {
	descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	ins := inspectSharedMCPDescriptor(ctx, descPath)
	switch ins.State {
	case descriptorAlive:
		return fmt.Errorf("资料目录仍有活动守护进程正在运行（PID %d），请先运行 ownward stop 停止服务后再执行此操作", ins.Descriptor.PID)
	case descriptorUnknown:
		if ins.Err != nil {
			return ins.Err
		}
		return errors.New("无法确认资料目录是否存在活动守护进程，已拒绝独占变更")
	default:
		return nil
	}
}

func callLiveDaemonJSON(ctx context.Context, endpoint, bearerToken, controlToken, subPath string, reqBody any, out any) error {
	var bodyReader io.Reader
	method := http.MethodGet
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpointPath(endpoint, controlPrefix+subPath), bodyReader)
	if err != nil {
		return err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	if controlToken != "" {
		req.Header.Set(controlTokenHeader, controlToken)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return errors.New(msg)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func waitDaemonProcessDeadWithTimeout(ctx context.Context, pid int, timeout time.Duration) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	waitDeadline := time.Now().Add(timeout)
	for time.Now().Before(waitDeadline) && ctx.Err() == nil {
		if checkProcessLiveness(pid) == processLivenessDead {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func currentVectorBundleDirectory() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("定位本地向量能力包: %w", err)
	}
	return filepath.Join(filepath.Dir(executable), "embedding"), nil
}

type httpMCPServer interface {
	HTTPHandler() http.Handler
}

type httpMCPOptions struct {
	serviceDescriptorPath string
	controlDescriptorPath string
	controlToken          string
	serviceIdentity       string
	compositionIdentity   string
	idleTimeout           time.Duration
}

func runHTTPMCP(ctx context.Context, server httpMCPServer, address, token string, stdout io.Writer) error {
	var idle time.Duration
	if raw := strings.TrimSpace(os.Getenv(sharedMCPIdleTimeoutEnvironment)); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			idle = parsed
		}
	}
	return runHTTPMCPWithOptions(ctx, server, address, token, stdout, httpMCPOptions{
		serviceDescriptorPath: strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment)),
		controlDescriptorPath: strings.TrimSpace(os.Getenv(sharedMCPControlDescriptorEnvironment)),
		controlToken:          strings.TrimSpace(os.Getenv(sharedMCPControlTokenEnvironment)),
		serviceIdentity:       strings.TrimSpace(os.Getenv(sharedMCPIdentityEnvironment)),
		compositionIdentity:   strings.TrimSpace(os.Getenv(sharedMCPCompositionEnvironment)),
		idleTimeout:           idle,
	})
}

func publishDescriptorsWithOptions(endpoint, bearerToken string, opts httpMCPOptions) (func(), error) {
	servicePath := strings.TrimSpace(opts.serviceDescriptorPath)
	controlPath := strings.TrimSpace(opts.controlDescriptorPath)
	if servicePath == "" && controlPath == "" {
		return func() {}, nil
	}
	identity := strings.TrimSpace(opts.serviceIdentity)
	if identity == "" {
		identity = "sha256:" + strings.Repeat("0", 64)
	}
	basePath := servicePath
	if basePath == "" {
		basePath = controlPath
	}
	dataDir, err := normalizeDataDirectory(filepath.Dir(filepath.Dir(basePath)))
	if err != nil {
		return nil, err
	}
	dataHash := sha256.Sum256([]byte(dataDir))
	dataIdentity := "sha256:" + hex.EncodeToString(dataHash[:])
	startedAt := time.Now().UTC().Format(time.RFC3339Nano)
	pid := os.Getpid()

	if servicePath != "" && bearerToken == "" {
		return nil, errors.New("共享 Ownward 服务缺少启动令牌")
	}
	if controlPath != "" && opts.controlToken != "" {
		ctrlDesc := &sharedMCPControlDescriptor{
			Schema:          "ownward.mcp-control/v1",
			PID:             pid,
			Endpoint:        endpoint + rpcstream.ProductPath,
			ControlToken:    opts.controlToken,
			ServiceIdentity: identity,
			DataIdentity:    dataIdentity,
			StartedAt:       startedAt,
		}
		if err := atomicWriteSharedControlDescriptor(controlPath, ctrlDesc); err != nil {
			return nil, err
		}
	}
	if servicePath != "" {
		desc := &sharedMCPDescriptor{
			Schema:           "ownward.shared-mcp/v1",
			PID:              pid,
			Endpoint:         endpoint + rpcstream.ProductPath,
			SemanticEndpoint: endpoint + rpcstream.SemanticPath,
			BearerToken:      bearerToken,
			ServiceIdentity:  identity,
			DataIdentity:     dataIdentity,
			StartedAt:        startedAt,
		}
		if err := atomicWriteSharedMCPDescriptor(servicePath, desc); err != nil {
			if controlPath != "" && opts.controlToken != "" {
				_ = os.Remove(controlPath)
			}
			return nil, err
		}
	}
	return func() {
		if servicePath != "" {
			if cur, rErr := readSharedMCPDescriptor(servicePath); rErr == nil && cur.PID == pid && cur.ServiceIdentity == identity {
				_ = os.Remove(servicePath)
			}
		}
		if controlPath != "" {
			if cur, rErr := readSharedMCPControlDescriptor(controlPath); rErr == nil && cur.PID == pid && cur.ServiceIdentity == identity {
				_ = os.Remove(controlPath)
			}
		}
	}, nil
}

func isPrivilegedControlPath(path string) bool {
	switch path {
	case sharedMCPShutdownPath,
		controlPrefix + "backup",
		controlPrefix + "maintain",
		controlPrefix + "rebuild":
		return true
	default:
		return false
	}
}

func runHTTPMCPWithOptions(ctx context.Context, server httpMCPServer, address, token string, stdout io.Writer, opts httpMCPOptions) error {
	ctx, stopRequests := context.WithCancel(ctx)
	defer stopRequests()
	listener, err := net.Listen("tcp", strings.TrimSpace(address))
	if err != nil {
		return fmt.Errorf("启动 Streamable HTTP MCP: %w", err)
	}
	tcpAddress, ok := listener.Addr().(*net.TCPAddr)
	if !ok || tcpAddress.IP == nil || !tcpAddress.IP.IsLoopback() {
		_ = listener.Close()
		return errors.New("Streamable HTTP MCP 只允许监听本机回环地址")
	}
	shutdownRequested := make(chan struct{}, 1)
	endpoint := "http://" + net.JoinHostPort(tcpAddress.IP.String(), strconv.Itoa(tcpAddress.Port))

	resolvedCtrlToken := strings.TrimSpace(opts.controlToken)
	if resolvedCtrlToken == "" {
		if generated, gErr := randomHexToken32(); gErr == nil {
			resolvedCtrlToken = generated
			opts.controlToken = generated
		}
	}

	cleanupDescriptor, err := publishDescriptorsWithOptions(endpoint, strings.TrimSpace(token), opts)
	if err != nil {
		_ = listener.Close()
		return err
	}
	defer cleanupDescriptor()

	storeID := func() string {
		if st, ok := server.(interface{ StoreID() string }); ok {
			return st.StoreID()
		}
		return ""
	}
	var admissionMu sync.Mutex
	var activeRequests int64
	var daemonStopping bool
	var lastActivityUnixNano atomic.Int64
	lastActivityUnixNano.Store(time.Now().UnixNano())

	isAdmitting := func() bool {
		admissionMu.Lock()
		stopping := daemonStopping
		admissionMu.Unlock()
		return !stopping
	}

	tryBeginDaemonShutdown := func(reqCtx context.Context, requireIdle bool) bool {
		if gate, ok := server.(interface {
			TryBeginShutdown(context.Context) (bool, error)
		}); ok {
			admissionMu.Lock()
			defer admissionMu.Unlock()
			if daemonStopping {
				return true
			}
			if requireIdle {
				if activeRequests > 0 || time.Since(time.Unix(0, lastActivityUnixNano.Load())) < opts.idleTimeout {
					return false
				}
			}
			allowed, sErr := gate.TryBeginShutdown(reqCtx)
			if sErr != nil || !allowed {
				if requireIdle {
					lastActivityUnixNano.Store(time.Now().UnixNano())
				}
				return false
			}
			daemonStopping = true
			return true
		}

		pg, hasPG := server.(interface{ HasPendingPurge(context.Context) bool })
		if hasPG && !requireIdle {
			if pg.HasPendingPurge(reqCtx) {
				return false
			}
		}
		admissionMu.Lock()
		defer admissionMu.Unlock()
		if daemonStopping {
			return true
		}
		if requireIdle {
			if activeRequests > 0 || time.Since(time.Unix(0, lastActivityUnixNano.Load())) < opts.idleTimeout {
				return false
			}
		}
		if hasPG && pg.HasPendingPurge(reqCtx) {
			if requireIdle {
				lastActivityUnixNano.Store(time.Now().UnixNano())
			}
			return false
		}
		daemonStopping = true
		return true
	}

	baseHandler := server.HTTPHandler()
	svcIdentity := opts.serviceIdentity
	if svcIdentity == "" {
		svcIdentity = os.Getenv(sharedMCPIdentityEnvironment)
	}
	compIdentity := opts.compositionIdentity
	if compIdentity == "" {
		compIdentity = os.Getenv(sharedMCPCompositionEnvironment)
	}

	muxHandler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case sharedMCPStatusPath:
			if request.Method != http.MethodGet {
				http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			payload := map[string]string{
				"service_identity":     svcIdentity,
				"composition_identity": compIdentity,
				"admitting":            strconv.FormatBool(isAdmitting()),
			}
			if sid := storeID(); sid != "" {
				payload["store_id"] = sid
			}
			if exePath, exeErr := os.Executable(); exeErr == nil && filepath.IsAbs(exePath) {
				payload["executable"] = filepath.Clean(exePath)
			}
			_ = json.NewEncoder(writer).Encode(payload)
		case sharedMCPShutdownPath:
			if request.Method != http.MethodPost {
				http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !tryBeginDaemonShutdown(request.Context(), false) {
				http.Error(writer, "物理擦除清理仍在进行中，请等待清理完成后再停止服务", http.StatusConflict)
				return
			}
			writer.WriteHeader(http.StatusAccepted)
			select {
			case shutdownRequested <- struct{}{}:
			default:
			}
		default:
			baseHandler.ServeHTTP(writer, request)
		}
	})

	if strings.TrimSpace(token) == "" {
		return errors.New("共享服务缺少常规访问凭据")
	}
	serviceAuthed := bearerTokenHandler(muxHandler, strings.TrimSpace(token))

	expectedControl := []byte(resolvedCtrlToken)
	trackedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) > 0 {
			http.Error(w, "origin not supported", http.StatusForbidden)
			return
		}
		isStatusOrShutdown := r.URL.Path == sharedMCPStatusPath || r.URL.Path == sharedMCPShutdownPath
		if !isStatusOrShutdown {
			admissionMu.Lock()
			if daemonStopping {
				admissionMu.Unlock()
				http.Error(w, "服务正在停止", http.StatusServiceUnavailable)
				return
			}
			activeRequests++
			lastActivityUnixNano.Store(time.Now().UnixNano())
			admissionMu.Unlock()
			defer func() {
				admissionMu.Lock()
				activeRequests--
				lastActivityUnixNano.Store(time.Now().UnixNano())
				admissionMu.Unlock()
			}()
		}
		if isPrivilegedControlPath(r.URL.Path) {
			provided := []byte(r.Header.Get(controlTokenHeader))
			if len(expectedControl) == 0 || len(provided) != len(expectedControl) || subtle.ConstantTimeCompare(provided, expectedControl) != 1 {
				http.Error(w, "control token required", http.StatusForbidden)
				return
			}
			muxHandler.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case rpcstream.ProductPath, rpcstream.ProductRelayPath, rpcstream.SemanticPath, rpcstream.SemanticRelayPath, sharedMCPStatusPath, controlPrefix + "identity", controlPrefix + "generation", controlPrefix + "verify-delivery":
			serviceAuthed.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	if opts.idleTimeout > 0 {
		tickInterval := min(opts.idleTimeout/4, time.Second)
		if tickInterval < 50*time.Millisecond {
			tickInterval = 50 * time.Millisecond
		}
		go func() {
			ticker := time.NewTicker(tickInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if tryBeginDaemonShutdown(ctx, true) {
						select {
						case shutdownRequested <- struct{}{}:
						default:
						}
						return
					}
				}
			}
		}()
	}

	httpServer := &http.Server{
		Handler:           trackedHandler,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	if err := writeJSON(stdout, map[string]string{"endpoint": endpoint + rpcstream.ProductPath, "semantic_endpoint": endpoint + rpcstream.SemanticPath}); err != nil {
		_ = listener.Close()
		return err
	}
	result := make(chan error, 1)
	go func() { result <- httpServer.Serve(listener) }()
	if ready, ok := server.(interface{ DeliveryEndpointReady() }); ok {
		ready.DeliveryEndpointReady()
	}
	select {
	case <-ctx.Done():
	case <-shutdownRequested:
	case serveErr := <-result:
		if errors.Is(serveErr, http.ErrServerClosed) {
			return nil
		}
		return serveErr
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := httpServer.Shutdown(shutdownCtx)
	stopRequests()
	if shutdownErr != nil {
		return shutdownErr
	}
	serveErr := <-result
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func bearerTokenHandler(next http.Handler, token string) http.Handler {
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		provided := []byte(request.Header.Get("Authorization"))
		if len(provided) != len(expected) || subtle.ConstantTimeCompare(provided, expected) != 1 {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func printUsage(writer io.Writer) {
	fmt.Fprintln(writer, "用法: ownward <mcp|mcp-http|stop|backup|restore|maintain|rebuild|version> [选项]")
}
