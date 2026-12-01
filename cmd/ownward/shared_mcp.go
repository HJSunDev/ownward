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
	"strconv"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/codexplugin"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	sharedMCPDescriptorEnvironment        = "OWNWARD_SHARED_MCP_DESCRIPTOR"
	sharedMCPControlDescriptorEnvironment = "OWNWARD_SHARED_MCP_CONTROL_DESCRIPTOR"
	sharedMCPTokenEnvironment             = "OWNWARD_SHARED_MCP_TOKEN"
	sharedMCPControlTokenEnvironment      = "OWNWARD_SHARED_MCP_CONTROL_TOKEN"
	sharedMCPIdentityEnvironment          = "OWNWARD_SHARED_MCP_IDENTITY"
	sharedMCPCompositionEnvironment       = "OWNWARD_SHARED_MCP_COMPOSITION"
	sharedMCPIdleTimeoutEnvironment       = "OWNWARD_SHARED_MCP_IDLE_TIMEOUT"
	disableSharedDaemonSpawnEnvironment   = "OWNWARD_DISABLE_SHARED_DAEMON_SPAWN"
	sharedMCPStatusPath                   = "/__ownward/service"
	sharedMCPShutdownPath                 = "/__ownward/shutdown"
	controlTokenHeader                    = "X-Ownward-Control-Token"
)

type sharedMCPServiceStatus struct {
	ServiceIdentity     string
	CompositionIdentity string
	Admitting           bool
	StoreID             string
	Executable          string
}

type sharedMCPDescriptor struct {
	Schema          string `json:"schema"`
	PID             int    `json:"pid"`
	Endpoint        string `json:"endpoint"`
	BearerToken     string `json:"bearer_token"`
	ServiceIdentity string `json:"service_identity"`
	DataIdentity    string `json:"data_identity"`
	StartedAt       string `json:"started_at"`
}

type sharedMCPControlDescriptor struct {
	Schema          string `json:"schema"`
	PID             int    `json:"pid"`
	Endpoint        string `json:"endpoint"`
	ControlToken    string `json:"control_token"`
	ServiceIdentity string `json:"service_identity"`
	DataIdentity    string `json:"data_identity"`
	StartedAt       string `json:"started_at"`
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (transport bearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header = request.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+transport.token)
	if op, ok := contract.Operation(request.Context()); ok {
		clone.Header.Set("X-Ownward-Operation", op.ID)
		clone.Header.Set("X-Ownward-Generation", strconv.FormatUint(op.Generation, 10))
	}
	base := transport.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func protectDataDirectory(dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := protectDirectoryACL(dataDir); err != nil {
		return err
	}
	storesDir := filepath.Join(dataDir, "stores")
	if info, err := os.Stat(storesDir); err == nil && info.IsDir() {
		_ = protectDirectoryACL(storesDir)
		if entries, rErr := os.ReadDir(storesDir); rErr == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				subDir := filepath.Join(storesDir, entry.Name())
				_ = protectDirectoryACL(subDir)
				sqlitePath := filepath.Join(subDir, "ownward.sqlite")
				if st, sErr := os.Stat(sqlitePath); sErr == nil && !st.IsDir() {
					_ = protectFileACL(sqlitePath)
				}
			}
		}
	}
	runtimeDir := filepath.Join(dataDir, "runtime")
	if info, err := os.Stat(runtimeDir); err == nil && info.IsDir() {
		if err := protectDirectoryACL(runtimeDir); err != nil {
			return err
		}
	}
	return nil
}

// runSharedMCPConnector connects `ownward mcp` stdio to the shared local daemon.
// It strictly loads ONLY `mcp-service.json` (`bearer_token`) and never reads `mcp-control.json`.
func runSharedMCPConnector(ctx context.Context, dataDir, binaryVersion, compositionIdentity string, stdout, stderr io.Writer) error {
	descriptor, err := ensureSharedMCPService(ctx, dataDir, binaryVersion, compositionIdentity, stderr)
	if err != nil {
		return err
	}
	host, err := newHostConnector(ctx, descriptor, dataDir)
	if err != nil {
		return err
	}
	host.binaryVersion = binaryVersion
	host.compositionIdentity = compositionIdentity
	host.stderr = stderr
	transport := &connectorTransport{base: bearerTransport{token: descriptor.BearerToken, base: http.DefaultTransport}}
	httpClient := &http.Client{Transport: transport, Timeout: 2 * time.Minute}
	client := mcp.NewClient(&mcp.Implementation{Name: "ownward-connect-or-start", Version: binaryVersion}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: descriptor.Endpoint, HTTPClient: httpClient, MaxRetries: 1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return fmt.Errorf("连接共享 Ownward 内核失败: %w", err)
	}
	host.session = session
	defer func() {
		if cur := host.currentSession(session); cur != nil {
			_ = cur.Close()
		}
	}()
	initialize := session.InitializeResult()
	streamScope, err := configureStreamingConnector(transport, initialize, dataDir)
	if err != nil {
		return err
	}
	if streamScope != nil {
		defer streamScope.Close()
	}
	host.streaming = streamScope
	host.bindStreamDelivery(streamScope)
	var organizationTools []*mcp.Tool
	for tool, toolErr := range session.Tools(ctx, nil) {
		if toolErr != nil {
			return fmt.Errorf("读取共享 Ownward 工具契约失败: %w", toolErr)
		}
		copyOfTool := connectorTool(tool)
		organizationTools = append(organizationTools, &copyOfTool)
	}
	stopOrganization := host.attachOrganization(ctx, initialize, organizationTools, func(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
		return organizationToolCall(ctx, streamScope, host.currentSession(session), name, args)
	})
	defer stopOrganization()
	proxy := newConnectorServer(binaryVersion, initialize, host.organizationExecutor)
	host.addMaterialTool(proxy, func(ctx context.Context, refs []string) ([]contract.InformationCheck, error) {
		active := host.currentSession(session)
		result, err := active.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_check", Arguments: map[string]any{"bases": refs}})
		if err != nil && ctx.Err() == nil {
			if next, rErr := host.reconnectSession(ctx, active); rErr == nil {
				result, err = next.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_check", Arguments: map[string]any{"bases": refs}})
			}
		}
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
			return host.call(callContext, request, host.currentSession(session))
		})
	}
	host.addOrganizationDemand(proxy, func(ctx context.Context, request *mcp.CallToolRequest, name string, args any) (*mcp.CallToolResult, error) {
		active := host.currentSession(session)
		res, err := organizationToolCall(ctx, streamScope, active, name, args)
		if err != nil && ctx.Err() == nil {
			if next, rErr := host.reconnectSession(ctx, active); rErr == nil {
				res, err = organizationToolCall(ctx, streamScope, next, name, args)
			}
		}
		return res, err
	})
	if err := runConnectorIO(ctx, proxy, streamScope, os.Stdin, os.Stdout, stopOrganization); err != nil {
		return fmt.Errorf("共享 Ownward stdio 连接器结束: %w", err)
	}
	return nil
}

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
	copy.OutputSchema = nil
	return copy
}

func organizationProxyCapabilities(result *mcp.InitializeResult, executors ...contract.OrganizationExecutor) *mcp.ServerCapabilities {
	out := &mcp.ServerCapabilities{}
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
	if err := protectDataDirectory(normalizedDataDir); err != nil {
		return nil, err
	}
	runtimeDir := filepath.Join(normalizedDataDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, err
	}
	if err := protectDirectoryACL(runtimeDir); err != nil {
		return nil, err
	}
	lock, err := acquireServiceStartupLockContext(ctx, filepath.Join(runtimeDir, "mcp-service.lock"), 130*time.Second)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	descriptorPath := filepath.Join(runtimeDir, "mcp-service.json")
	controlPath := filepath.Join(runtimeDir, "mcp-control.json")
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
		return nil, fmt.Errorf("资料仍由另一版本服务使用（PID %d），请先停止旧服务后再试", existing.PID)
	case descriptorUnknown:
		return nil, ins.Err
	case descriptorDead:
		removeDescriptorIfMatches(descriptorPath, ins.Descriptor)
		removeControlDescriptorIfDead(controlPath, ins.Descriptor)
	}
	if os.Getenv(disableSharedDaemonSpawnEnvironment) == "1" {
		return nil, errors.New("后台守护启动已被禁用或不可用")
	}
	_, startup, err := startSharedMCPService(normalizedDataDir, descriptorPath, controlPath, identity, stderr, compositionIdentity)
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
		time.Sleep(15 * time.Millisecond)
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
	bundleManifest, err := os.ReadFile(filepath.Join(filepath.Dir(executable), "embedding", "manifest.json"))
	if err != nil {
		return "", "", fmt.Errorf("识别共享向量能力清单: %w", err)
	}
	exeFile, err := os.Open(executable)
	if err != nil {
		return "", "", err
	}
	defer exeFile.Close()
	dataHash := sha256.Sum256([]byte(dataDir))
	dataIdentity := "sha256:" + hex.EncodeToString(dataHash[:])
	hash := sha256.New()
	_, _ = hash.Write([]byte(binaryVersion))
	if _, err := io.CopyBuffer(hash, exeFile, make([]byte, 256*1024)); err != nil {
		return "", "", err
	}
	_, _ = hash.Write([]byte(dataIdentity))
	_, _ = hash.Write(bundleManifest)
	_, _ = hash.Write([]byte(compositionIdentity))
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), dataIdentity, nil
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

func randomHexToken32() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func startSharedMCPService(dataDir, descriptorPath, controlPath, identity string, stderr io.Writer, composition ...string) (*os.Process, <-chan error, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	comp := ""
	if len(composition) > 0 {
		comp = composition[0]
	}
	bearerToken, err := randomHexToken32()
	if err != nil {
		return nil, nil, err
	}
	controlToken, err := randomHexToken32()
	if err != nil {
		return nil, nil, err
	}
	logPath := filepath.Join(filepath.Dir(descriptorPath), "mcp-service.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	_ = protectFileACL(logPath)
	command := exec.Command(executable, "mcp-http", "--data-dir", dataDir, "--listen", "127.0.0.1:0")
	command.Env = append(os.Environ(),
		sharedMCPDescriptorEnvironment+"="+descriptorPath,
		sharedMCPControlDescriptorEnvironment+"="+controlPath,
		sharedMCPTokenEnvironment+"="+bearerToken,
		sharedMCPControlTokenEnvironment+"="+controlToken,
		sharedMCPIdentityEnvironment+"="+identity,
	)
	if comp != "" {
		command.Env = append(command.Env, sharedMCPCompositionEnvironment+"="+comp)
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
	if err := validateLoopbackEndpoint(descriptor.Endpoint); err != nil {
		return nil, err
	}
	return &descriptor, nil
}

func parseSharedMCPControlDescriptorBytes(data []byte) (*sharedMCPControlDescriptor, error) {
	var descriptor sharedMCPControlDescriptor
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&descriptor); err != nil {
		return nil, err
	}
	if descriptor.Schema != "ownward.mcp-control/v1" || descriptor.PID <= 0 || descriptor.ControlToken == "" || descriptor.ServiceIdentity == "" || descriptor.DataIdentity == "" {
		return nil, errors.New("本机 Ownward 控制端点描述无效")
	}
	if err := validateLoopbackEndpoint(descriptor.Endpoint); err != nil {
		return nil, err
	}
	return &descriptor, nil
}

func validateLoopbackEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "http" {
		return errors.New("共享 Ownward 端点不是有效的本机 HTTP 地址")
	}
	host, _, err := net.SplitHostPort(parsed.Host)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("共享 Ownward 端点必须位于本机回环地址")
	}
	return nil
}

func readSharedMCPDescriptor(path string) (*sharedMCPDescriptor, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseSharedMCPDescriptorBytes(data)
}

func readSharedMCPControlDescriptor(path string) (*sharedMCPControlDescriptor, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseSharedMCPControlDescriptorBytes(data)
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

func removeControlDescriptorIfDead(path string, deadService *sharedMCPDescriptor) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	cur, parseErr := parseSharedMCPControlDescriptorBytes(data)
	if parseErr != nil {
		_ = os.Remove(path)
		return
	}
	if deadService != nil && cur.PID == deadService.PID {
		_ = os.Remove(path)
		return
	}
	if checkProcessLiveness(cur.PID) == processLivenessDead {
		_ = os.Remove(path)
	}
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
	st, err := probeSharedMCPStatus(parent, d)
	if err != nil {
		return "", err
	}
	if st.ServiceIdentity != d.ServiceIdentity {
		return "", errors.New("服务身份已变化")
	}
	return st.CompositionIdentity, nil
}

func publishSharedMCPDescriptorsFromEnvironment(endpoint, resolvedBearerToken, resolvedControlToken string) (cleanup func(), err error) {
	servicePath := strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment))
	controlPath := strings.TrimSpace(os.Getenv(sharedMCPControlDescriptorEnvironment))
	if servicePath == "" && controlPath == "" {
		return func() {}, nil
	}
	identity := strings.TrimSpace(os.Getenv(sharedMCPIdentityEnvironment))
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

	if servicePath != "" && resolvedBearerToken == "" {
		return nil, errors.New("共享 Ownward 服务缺少启动令牌")
	}
	if controlPath != "" && resolvedControlToken != "" {
		ctrlDesc := &sharedMCPControlDescriptor{
			Schema:          "ownward.mcp-control/v1",
			PID:             pid,
			Endpoint:        endpoint,
			ControlToken:    resolvedControlToken,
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
			Schema:          "ownward.shared-mcp/v1",
			PID:             pid,
			Endpoint:        endpoint,
			BearerToken:     resolvedBearerToken,
			ServiceIdentity: identity,
			DataIdentity:    dataIdentity,
			StartedAt:       startedAt,
		}
		if err := atomicWriteSharedMCPDescriptor(servicePath, desc); err != nil {
			if controlPath != "" && resolvedControlToken != "" {
				_ = os.Remove(controlPath)
			}
			return nil, err
		}
	}
	cleanup = func() {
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
	}
	return cleanup, nil
}

func atomicWriteProtectedJSON(path string, prefix string, payload any) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := protectDirectoryACL(dir); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(dir, prefix)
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
	if err := protectFileACL(temporaryPath); err != nil {
		return err
	}
	if err := boundedstore.ReplaceFileDurable(temporaryPath, path); err != nil {
		return err
	}
	return protectFileACL(path)
}

func atomicWriteSharedMCPDescriptor(path string, descriptor *sharedMCPDescriptor) error {
	return atomicWriteProtectedJSON(path, ".mcp-service-*.tmp", descriptor)
}

func atomicWriteSharedControlDescriptor(path string, descriptor *sharedMCPControlDescriptor) error {
	return atomicWriteProtectedJSON(path, ".mcp-control-*.tmp", descriptor)
}
