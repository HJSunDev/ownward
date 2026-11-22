package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/codexplugin"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"strconv"
)

const (
	sharedMCPDescriptorEnvironment      = "OWNWARD_SHARED_MCP_DESCRIPTOR"
	sharedMCPFinalDescriptorEnvironment = "OWNWARD_SHARED_MCP_FINAL_DESCRIPTOR"
	sharedMCPProbeGateEnvironment       = "OWNWARD_SHARED_MCP_PROBE_GATE"
	sharedMCPTokenEnvironment           = "OWNWARD_SHARED_MCP_TOKEN"
	sharedMCPIdentityEnvironment        = "OWNWARD_SHARED_MCP_IDENTITY"
	sharedMCPCompositionEnvironment     = "OWNWARD_SHARED_MCP_COMPOSITION"
	sharedMCPStatusPath                 = "/__ownward/service"
	sharedMCPShutdownPath               = "/__ownward/shutdown"
)

type sharedMCPServiceStatus struct {
	ServiceIdentity     string
	CompositionIdentity string
	UpgradeProtocol     string
	Admitting           bool
	StoreID             string
	Executable          string
}

type sharedMCPDescriptor struct {
	ManagedRoot     string `json:"managed_root,omitempty"`
	Schema          string `json:"schema"`
	PID             int    `json:"pid"`
	Endpoint        string `json:"endpoint"`
	BearerToken     string `json:"bearer_token"`
	ServiceIdentity string `json:"service_identity"`
	DataIdentity    string `json:"data_identity"`
	StartedAt       string `json:"started_at"`
}

type bearerTransport struct {
	token      string
	base       http.RoundTripper
	credential func() string
}

func (transport bearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header = request.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+transport.token)
	if transport.credential != nil {
		clone.Header.Set(principalHeader, transport.credential())
	}
	if op, ok := contract.Operation(request.Context()); ok {
		clone.Header.Set("X-Ownward-Operation", op.ID)
		clone.Header.Set("X-Ownward-Generation", strconv.FormatUint(op.Generation, 10))
	}
	return transport.base.RoundTrip(clone)
}

func runSharedMCPConnector(ctx context.Context, dataDir, binaryVersion, compositionIdentity string, stdout, stderr io.Writer) error {
	descriptor, err := ensureSharedMCPService(ctx, dataDir, binaryVersion, compositionIdentity, stderr)
	if err != nil {
		return err
	}
	host, err := newHostConnector(ctx, descriptor, dataDir)
	if err != nil {
		return err
	}
	transport := &connectorTransport{base: bearerTransport{token: descriptor.BearerToken, base: http.DefaultTransport, credential: host.credential}}
	httpClient := &http.Client{Transport: transport, Timeout: 2 * time.Minute}
	client := mcp.NewClient(&mcp.Implementation{Name: "ownward-connect-or-start", Version: binaryVersion}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: descriptor.Endpoint, HTTPClient: httpClient, MaxRetries: 1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return fmt.Errorf("连接共享 Ownward 内核失败: %w", err)
	}
	defer session.Close()
	initialize := session.InitializeResult()
	streamScope, err := configureStreamingConnector(transport, initialize, dataDir)
	if err != nil {
		return err
	}
	if streamScope != nil {
		defer streamScope.Close()
	}
	var organizationTools []*mcp.Tool
	for tool, toolErr := range session.Tools(ctx, nil) {
		if toolErr != nil {
			return fmt.Errorf("读取共享 Ownward 工具契约失败: %w", toolErr)
		}
		copyOfTool := connectorTool(tool)
		organizationTools = append(organizationTools, &copyOfTool)
	}
	stopOrganization := host.attachOrganization(ctx, initialize, organizationTools, func(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
		return organizationToolCall(ctx, streamScope, session, name, args)
	})
	defer stopOrganization()
	proxy := newConnectorServer(binaryVersion, initialize, host.organizationExecutor)
	host.addMaterialTool(proxy, func(ctx context.Context, refs []string) ([]contract.InformationCheck, error) {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_check", Arguments: map[string]any{"bases": refs}})
		if err != nil {
			return nil, err
		}
		if result.IsError {
			return nil, errors.New("来源核对未完成")
		}
		var out struct {
			Results []contract.InformationCheck `json:"results"`
		}
		err = decodeTool(result, &out)
		return out.Results, err
	})
	for _, tool := range organizationTools {
		copyOfTool := *tool
		proxy.AddTool(&copyOfTool, func(callContext context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return host.call(callContext, request, session)
		})
	}
	host.addOrganizationDemand(proxy, func(ctx context.Context, request *mcp.CallToolRequest, name string, args any) (*mcp.CallToolResult, error) {
		return organizationToolCall(ctx, streamScope, session, name, args)
	})
	if err := runConnectorIO(ctx, proxy, streamScope, os.Stdin, os.Stdout, stopOrganization); err != nil {
		return fmt.Errorf("共享 Ownward stdio 连接器结束: %w", err)
	}
	return nil
}

// 正式宿主可能只读取工具目录首屏；完整目录仍须落在64KiB信封内。
func newConnectorServer(version string, result *mcp.InitializeResult, executors ...contract.OrganizationExecutor) *mcp.Server {
	instructions := ""
	if result != nil {
		instructions = result.Instructions
	}
	if os.Getenv("OWNWARD_INFORMATION_USE_PATHS") == "v1" {
		instructions += "\n\n" + codexplugin.InformationUseInstructions
	}
	return mcp.NewServer(&mcp.Implementation{Name: "ownward", Version: version}, &mcp.ServerOptions{PageSize: 64, Instructions: instructions, Capabilities: organizationProxyCapabilities(result, executors...)})
}

func connectorTool(tool *mcp.Tool) mcp.Tool {
	copy := *tool
	// 输出Schema是可选目录元数据；上游仍校验真实输出，正文与输入契约不变。
	copy.OutputSchema = nil
	return copy
}

func organizationProxyCapabilities(result *mcp.InitializeResult, executors ...contract.OrganizationExecutor) *mcp.ServerCapabilities {
	out := &mcp.ServerCapabilities{}
	// The protocol is advertised only when this connector has a validated
	// executor registration. A kernel can expose semantic jobs without
	// promising that every host can run deferred organization.
	if len(executors) == 0 || executors[0] == nil {
		return out
	}
	if result != nil && result.Capabilities != nil {
		if capability, ok := result.Capabilities.Experimental["ownward.deferred-organization"]; ok {
			out.Experimental = map[string]any{"ownward.deferred-organization": capability}
		}
	}
	return out
}

func ensureSharedMCPService(ctx context.Context, dataDir, binaryVersion, compositionIdentity string, stderr io.Writer) (*sharedMCPDescriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	normalizedDataDir, err := normalizeDataDirectory(dataDir)
	if err != nil {
		return nil, err
	}
	identity, dataIdentity, err := sharedMCPIdentity(normalizedDataDir, binaryVersion, compositionIdentity)
	if err != nil {
		return nil, err
	}
	runtimeDir := filepath.Join(normalizedDataDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireServiceStartupLockContext(ctx, filepath.Join(runtimeDir, "mcp-service.lock"), 130*time.Second)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	descriptorPath := filepath.Join(runtimeDir, "mcp-service.json")
	ins := inspectSharedMCPDescriptor(ctx, descriptorPath)
	switch ins.State {
	case descriptorAlive:
		existing := ins.Descriptor
		aliveIdentity := ins.Status.ServiceIdentity
		if existing.ServiceIdentity == identity && aliveIdentity == identity && existing.DataIdentity == dataIdentity {
			return existing, nil
		}
		if existing.DataIdentity == dataIdentity && aliveIdentity == existing.ServiceIdentity {
			if compatible, e := sharedComposition(ctx, existing); e == nil && compatible == compositionIdentity {
				return existing, nil
			}
		}
		if existing.ManagedRoot != "" {
			return nil, errors.New("此信息体系由系统服务托管，请通过 ownward service-install --upgrade 完成版本切换")
		}
		return nil, fmt.Errorf("资料仍由另一版本服务使用，当前页面与连接已保留；请运行 ownward upgrade --data-dir %s 或经安装入口完成版本切换", normalizedDataDir)
	case descriptorUnknown:
		// Never delete a descriptor whose process liveness could not be disproved
		// (for example, cancelled ctx or a running process temporarily failing probe).
		if ins.Descriptor != nil && ins.Descriptor.ManagedRoot != "" && ctx.Err() == nil {
			return nil, errors.New("系统托管服务暂不可用，请保留原连接等待服务恢复")
		}
		return nil, ins.Err
	case descriptorDead:
		removeDescriptorIfMatches(descriptorPath, ins.Descriptor)
	}
	_, startup, err := startSharedMCPService(normalizedDataDir, descriptorPath, identity, stderr, compositionIdentity)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(120 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-startup:
			return nil, fmt.Errorf("资料服务在准备完成前退出，请核对安装与运行日志后重试: %v", err)
		default:
		}
		descriptor, readErr := readSharedMCPDescriptor(descriptorPath)
		if readErr == nil && descriptor.ServiceIdentity == identity && descriptor.DataIdentity == dataIdentity {
			aliveIdentity, probeErr := probeSharedMCP(ctx, descriptor)
			if probeErr == nil && aliveIdentity == identity {
				return descriptor, nil
			}
			lastErr = probeErr
		} else if readErr != nil {
			lastErr = readErr
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("共享 Ownward 内核未在 120 秒内就绪: %w", lastErr)
}

func normalizeDataDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		absolute = resolved
	}
	if runtime.GOOS == "windows" {
		absolute = strings.ToLower(absolute)
	}
	return absolute, nil
}

func sharedMCPIdentity(dataDir, binaryVersion, compositionIdentity string) (string, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	return sharedMCPIdentityForExecutable(executable, dataDir, binaryVersion, compositionIdentity)
}

func sharedMCPIdentityForExecutable(executable, dataDir, binaryVersion, compositionIdentity string) (string, string, error) {
	dataDir, err := normalizeDataDirectory(dataDir)
	if err != nil {
		return "", "", err
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		return "", "", err
	}
	bundleManifest, err := os.ReadFile(filepath.Join(filepath.Dir(executable), "embedding", "manifest.json"))
	if err != nil {
		return "", "", fmt.Errorf("识别共享向量能力清单: %w", err)
	}
	identity, dataIdentity := sharedMCPIdentityFromArtifacts(dataDir, binaryVersion, binary, bundleManifest, compositionIdentity)
	return identity, dataIdentity, nil
}

func sharedMCPIdentityFromArtifacts(dataDir, binaryVersion string, binary, bundleManifest []byte, compositionIdentity string) (string, string) {
	dataHash := sha256.Sum256([]byte(dataDir))
	dataIdentity := "sha256:" + hex.EncodeToString(dataHash[:])
	hash := sha256.New()
	_, _ = hash.Write([]byte(binaryVersion))
	_, _ = hash.Write(binary)
	_, _ = hash.Write([]byte(dataIdentity))
	_, _ = hash.Write(bundleManifest)
	_, _ = hash.Write([]byte(compositionIdentity))
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), dataIdentity
}

func startSharedMCPService(dataDir, descriptorPath, identity string, stderr io.Writer, composition ...string) (*os.Process, <-chan error, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	comp := ""
	if len(composition) > 0 {
		comp = composition[0]
	}
	return startSharedMCPServiceForExecutable(executable, dataDir, descriptorPath, "", identity, comp, false, stderr)
}

func startSharedMCPServiceForExecutable(executable, dataDir, descriptorPath, finalDescriptorPath, identity, composition string, probeGate bool, stderr io.Writer) (*os.Process, <-chan error, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, nil, err
	}
	token := hex.EncodeToString(tokenBytes)
	logPath := filepath.Join(filepath.Dir(descriptorPath), "mcp-service.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	args := []string{"mcp-http", "--data-dir", dataDir, "--listen", "127.0.0.1:0"}
	if probeGate {
		args = append(args, "--probe-gate")
	}
	command := exec.Command(executable, args...)
	command.Env = append(os.Environ(),
		sharedMCPDescriptorEnvironment+"="+descriptorPath,
		sharedMCPTokenEnvironment+"="+token,
		sharedMCPIdentityEnvironment+"="+identity,
	)
	if finalDescriptorPath != "" {
		command.Env = append(command.Env, sharedMCPFinalDescriptorEnvironment+"="+finalDescriptorPath)
	}
	if probeGate {
		command.Env = append(command.Env, sharedMCPProbeGateEnvironment+"=1")
	}
	if composition != "" {
		command.Env = append(command.Env, sharedMCPCompositionEnvironment+"="+composition)
	}
	command.Stdout = logFile
	command.Stderr = logFile
	configureSharedServiceProcess(command)
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("启动共享 Ownward 内核: %w", err)
	}
	if stderr != nil {
		_, _ = fmt.Fprintf(stderr, "Ownward shared core starting (pid %d)\n", command.Process.Pid)
	}
	_ = logFile.Close()
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return command.Process, done, nil
}

func parseSharedMCPDescriptorBytes(data []byte) (*sharedMCPDescriptor, error) {
	var descriptor sharedMCPDescriptor
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&descriptor); err != nil {
		return nil, err
	}
	if descriptor.Schema != "ownward.shared-mcp/v1" || descriptor.PID <= 0 || descriptor.BearerToken == "" || descriptor.ServiceIdentity == "" || descriptor.DataIdentity == "" {
		return nil, errors.New("共享 Ownward 端点描述无效")
	}
	parsed, err := url.Parse(descriptor.Endpoint)
	if err != nil || parsed.Scheme != "http" {
		return nil, errors.New("共享 Ownward 端点不是有效的本机 HTTP 地址")
	}
	host, _, err := net.SplitHostPort(parsed.Host)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("共享 Ownward 端点必须位于本机回环地址")
	}
	return &descriptor, nil
}

func readSharedMCPDescriptor(path string) (*sharedMCPDescriptor, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseSharedMCPDescriptorBytes(data)
}

type descriptorState int

const (
	descriptorAbsent descriptorState = iota
	descriptorDead
	descriptorAlive
	descriptorUnknown
)

type descriptorInspection struct {
	State      descriptorState
	Descriptor *sharedMCPDescriptor
	Status     sharedMCPServiceStatus
	Err        error
}

func isLoopbackConnectionRefused(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		msg := strings.ToLower(opErr.Error())
		if strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused") {
			return true
		}
	}
	return false
}

// inspectSharedMCPDescriptor classifies a service discovery descriptor into
// absent, confirmed-dead, alive, or unknown. Callers MUST NEVER remove a
// descriptor file when State is descriptorAlive or descriptorUnknown.
func inspectSharedMCPDescriptor(ctx context.Context, path string) descriptorInspection {
	if err := ctx.Err(); err != nil {
		return descriptorInspection{State: descriptorUnknown, Err: err}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return descriptorInspection{State: descriptorAbsent}
		}
		return descriptorInspection{State: descriptorUnknown, Err: err}
	}
	d, parseErr := parseSharedMCPDescriptorBytes(data)
	if parseErr != nil {
		return descriptorInspection{State: descriptorDead, Err: parseErr}
	}
	st, probeErr := probeSharedMCPStatus(ctx, d)
	if probeErr == nil {
		if st.ServiceIdentity == d.ServiceIdentity {
			return descriptorInspection{State: descriptorAlive, Descriptor: d, Status: st}
		}
		if checkProcessLiveness(d.PID) == processLivenessDead {
			return descriptorInspection{State: descriptorDead, Descriptor: d, Err: errors.New("运行服务已退出且端口被其他实例占用")}
		}
		return descriptorInspection{State: descriptorUnknown, Descriptor: d, Err: errors.New("运行服务身份已变化，已保留发现文件")}
	}
	if ctx.Err() != nil {
		return descriptorInspection{State: descriptorUnknown, Descriptor: d, Err: ctx.Err()}
	}
	switch checkProcessLiveness(d.PID) {
	case processLivenessDead:
		return descriptorInspection{State: descriptorDead, Descriptor: d, Err: probeErr}
	case processLivenessAlive:
		if d.PID == os.Getpid() && isLoopbackConnectionRefused(probeErr) {
			return descriptorInspection{State: descriptorDead, Descriptor: d, Err: probeErr}
		}
		return descriptorInspection{
			State:      descriptorUnknown,
			Descriptor: d,
			Err:        fmt.Errorf("服务进程（PID %d）仍在运行但状态探测未通过（已保留发现文件）: %w", d.PID, probeErr),
		}
	default:
		return descriptorInspection{
			State:      descriptorUnknown,
			Descriptor: d,
			Err:        fmt.Errorf("无法确认服务进程（PID %d）是否已退出（已保留发现文件）: %w", d.PID, probeErr),
		}
	}
}

// removeDescriptorIfMatches removes path ONLY if its current on-disk contents
// still match expected (or remain corrupt/unparseable when expected == nil).
func removeDescriptorIfMatches(path string, expected *sharedMCPDescriptor) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	cur, parseErr := parseSharedMCPDescriptorBytes(data)
	if expected == nil {
		if parseErr != nil {
			_ = os.Remove(path)
		}
		return
	}
	if parseErr == nil && cur.PID == expected.PID && cur.ServiceIdentity == expected.ServiceIdentity && cur.Endpoint == expected.Endpoint {
		_ = os.Remove(path)
	}
}

// removeDescriptorIfOwnedByPID removes path ONLY if its current on-disk contents
// belong to the specified PID (and optional serviceIdentity).
func removeDescriptorIfOwnedByPID(path string, pid int, serviceIdentity string) {
	if pid <= 0 {
		return
	}
	cur, err := readSharedMCPDescriptor(path)
	if err == nil && cur.PID == pid && (serviceIdentity == "" || cur.ServiceIdentity == serviceIdentity) {
		_ = os.Remove(path)
	}
}

// stopSharedMCPDescriptor shuts down the service referenced by path and waits
// until the process has definitively exited. It NEVER removes path on cancelled
// contexts, probe failures while the PID is still alive, or shutdown timeouts.
func stopSharedMCPDescriptor(ctx context.Context, path string, waitTimeout time.Duration, rejectManaged bool) error {
	ins := inspectSharedMCPDescriptor(ctx, path)
	switch ins.State {
	case descriptorAbsent:
		return nil
	case descriptorDead:
		removeDescriptorIfMatches(path, ins.Descriptor)
		return nil
	case descriptorUnknown:
		return ins.Err
	}
	d := ins.Descriptor
	if rejectManaged && d.ManagedRoot != "" {
		return errors.New("此资料库由系统托管服务运行，请使用 ownward service-install --upgrade 完成升级")
	}
	if err := shutdownSharedMCP(ctx, d); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		after := inspectSharedMCPDescriptor(ctx, path)
		if after.State == descriptorAbsent {
			if d.PID == os.Getpid() || checkProcessLiveness(d.PID) != processLivenessAlive {
				return nil
			}
		} else if after.State == descriptorDead {
			removeDescriptorIfMatches(path, d)
			return nil
		} else {
			return err
		}
	}
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		after := inspectSharedMCPDescriptor(ctx, path)
		switch after.State {
		case descriptorAbsent:
			if d.PID == os.Getpid() || checkProcessLiveness(d.PID) != processLivenessAlive {
				return nil
			}
		case descriptorDead:
			removeDescriptorIfMatches(path, d)
			return nil
		case descriptorAlive:
			if after.Descriptor.PID != d.PID || after.Descriptor.ServiceIdentity != d.ServiceIdentity {
				if d.PID == os.Getpid() || checkProcessLiveness(d.PID) != processLivenessAlive {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after := inspectSharedMCPDescriptor(ctx, path)
	if after.State == descriptorDead {
		removeDescriptorIfMatches(path, d)
		return nil
	}
	if after.State == descriptorAbsent && (d.PID == os.Getpid() || checkProcessLiveness(d.PID) != processLivenessAlive) {
		return nil
	}
	return errors.New("等待本地服务安全退出超时（已保留发现文件）")
}

func probeSharedMCPStatus(parent context.Context, descriptor *sharedMCPDescriptor) (sharedMCPServiceStatus, error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, descriptor.Endpoint+sharedMCPStatusPath, nil)
	if err != nil {
		return sharedMCPServiceStatus{}, err
	}
	request.Header.Set("Authorization", "Bearer "+descriptor.BearerToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return sharedMCPServiceStatus{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sharedMCPServiceStatus{}, fmt.Errorf("共享 Ownward 状态探测返回 %s", response.Status)
	}
	var raw map[string]string
	if err := json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&raw); err != nil {
		return sharedMCPServiceStatus{}, err
	}
	admitting := true
	if v, ok := raw["admitting"]; ok && v != "" {
		admitting = v == "true"
	}
	return sharedMCPServiceStatus{
		ServiceIdentity:     raw["service_identity"],
		CompositionIdentity: raw["composition_identity"],
		UpgradeProtocol:     raw["upgrade_protocol"],
		Admitting:           admitting,
		StoreID:             raw["store_id"],
		Executable:          raw["executable"],
	}, nil
}

func probeSharedMCP(parent context.Context, descriptor *sharedMCPDescriptor) (string, error) {
	status, err := probeSharedMCPStatus(parent, descriptor)
	if err != nil {
		return "", err
	}
	return status.ServiceIdentity, nil
}

func shutdownSharedMCP(parent context.Context, descriptor *sharedMCPDescriptor) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, descriptor.Endpoint+sharedMCPShutdownPath, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+descriptor.BearerToken)
	request.Header.Set("X-Ownward-Explicit-Stop", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		return fmt.Errorf("共享 Ownward 安全关闭返回 %s", response.Status)
	}
	return nil
}

func sharedComposition(parent context.Context, d *sharedMCPDescriptor) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, d.Endpoint+sharedMCPStatusPath, nil)
	if err != nil {
		return "", err
	}
	r.Header.Set("Authorization", "Bearer "+d.BearerToken)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", errors.New("当前运行状态无法核实")
	}
	var status map[string]string
	if err = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&status); err != nil {
		return "", err
	}
	if status["service_identity"] != d.ServiceIdentity {
		return "", errors.New("服务身份已变化")
	}
	return status["composition_identity"], nil
}

func publishSharedMCPDescriptorFromEnvironment(endpoint string) (publishFinal func() error, cleanup func(), err error) {
	path := strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment))
	if path == "" {
		return nil, func() {}, nil
	}
	finalPath := strings.TrimSpace(os.Getenv(sharedMCPFinalDescriptorEnvironment))
	identity := strings.TrimSpace(os.Getenv(sharedMCPIdentityEnvironment))
	token := strings.TrimSpace(os.Getenv(sharedMCPTokenEnvironment))
	dataDir, err := normalizeDataDirectory(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		return nil, nil, err
	}
	dataHash := sha256.Sum256([]byte(dataDir))
	descriptor := &sharedMCPDescriptor{Schema: "ownward.shared-mcp/v1", PID: os.Getpid(), Endpoint: endpoint, BearerToken: token, ServiceIdentity: identity, DataIdentity: "sha256:" + hex.EncodeToString(dataHash[:]), StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if identity == "" || token == "" {
		return nil, nil, errors.New("共享 Ownward 服务缺少启动身份或令牌")
	}
	if err := atomicWriteSharedMCPDescriptor(path, descriptor); err != nil {
		return nil, nil, err
	}
	removeIfOwned := func(target string) {
		if target == "" {
			return
		}
		current, err := readSharedMCPDescriptor(target)
		if err == nil && current.PID == descriptor.PID && current.ServiceIdentity == descriptor.ServiceIdentity {
			_ = os.Remove(target)
		}
	}
	if finalPath != "" && finalPath != path {
		publishFinal = func() error {
			if err := atomicWriteSharedMCPDescriptor(finalPath, descriptor); err != nil {
				return err
			}
			removeIfOwned(path)
			return nil
		}
	}
	cleanup = func() {
		removeIfOwned(path)
		if finalPath != "" && finalPath != path {
			removeIfOwned(finalPath)
		}
	}
	return publishFinal, cleanup, nil
}

func atomicWriteSharedMCPDescriptor(path string, descriptor *sharedMCPDescriptor) error {
	data, err := json.MarshalIndent(descriptor, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".mcp-service-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return boundedstore.ReplaceFileDurable(temporaryPath, path)
}
