package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/config"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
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

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return runDesktop(ctx, stderr)
	}
	if args[0] == "version" {
		fmt.Fprintln(stdout, version)
		return nil
	}
	command := args[0]
	if command == "draft-work" {
		return runDraftWork(ctx, args[1:], stdout, stderr)
	}
	if command == "install" {
		return runInstall(ctx, args[1:], stdout, stderr)
	}
	if command == "upgrade" {
		return runUpgrade(ctx, args[1:], stdout, stderr)
	}
	if command == "owner-window" && len(args) == 2 && args[1] == "--interactive" {
		return runDesktop(ctx, stderr)
	}
	if command == "codex-configure" {
		return configureCodex(args[1:], stdout, stderr)
	}
	if command == "codex-connect" {
		return runCodexConnect(ctx, stdout, stderr)
	}
	if command == "connect" || strings.HasPrefix(command, "service-") {
		return runAccessCommand(ctx, args, stdout, stderr)
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	dataDir := flags.String("data-dir", "", "Ownward 数据目录")
	content := flags.String("content", "", "信息内容")
	kindValue := flags.String("kind", string(domain.KindGeneral), "兼容既有资产的可选字段，不参与自主语义组织")
	id := flags.String("id", "", "信息标识")
	revision := flags.Uint64("revision", 0, "期望的信息版本")
	query := flags.String("query", "", "检索内容")
	limit := flags.Int("limit", 10, "最大返回数量")
	depth := flags.Int("depth", 1, "关系导航深度")
	output := flags.String("output", "", "备份输出文件")
	backup := flags.String("backup", "", "待恢复的备份文件")
	explicitRelations := flags.String("explicit-relations", "", "完整明确关系的 JSON 数组；新建时 $self 表示本资产")
	bases := flags.String("bases", "", "check 使用的 basis JSON 数组")
	listen := flags.String("listen", "127.0.0.1:0", "Streamable HTTP MCP 监听地址，仅允许本机回环地址")
	token := flags.String("token", "", "Streamable HTTP MCP 可选的 Bearer Token")
	probeGate := flags.Bool("probe-gate", false, "以探测门控模式启动服务，收到 /__ownward/control/admit 前拒绝业务流量")
	rebuildStatus := flags.Bool("status", false, "查看当前可续接重建状态")
	rebuildCancel := flags.Bool("cancel", false, "取消已中断的重建候选世代并清理")
	contexts := stringList{}
	flags.Var(&contexts, "context", "场景，格式为 key=value，可重复")
	relations := stringList{}
	flags.Var(&relations, "relation", "关系类型，可重复")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	var qualified []domain.ExplicitRelation
	if *explicitRelations != "" {
		if err := json.Unmarshal([]byte(*explicitRelations), &qualified); err != nil {
			return fmt.Errorf("明确关系无效: %w", err)
		}
	}
	loaded, err := config.Load(*dataDir)
	if err != nil {
		return err
	}
	if loaded.System != "" {
		state, err := assembly.ReadLocalIdentity(ctx, loaded.DataDir)
		if err != nil || state.InformationControl == nil || state.InformationControl.SystemID != loaded.System {
			return errors.New("已选择的资料暂不可用，请从 Ownward 入口重新定位；未创建替代资料")
		}
	}
	vectorBundleDir, err := currentVectorBundleDirectory()
	if err != nil {
		return err
	}
	if command == "mcp" {
		verification, err := assembly.PreflightSharedConnector(assembly.Collaborative, vectorBundleDir)
		if err != nil {
			return err
		}
		return runSharedMCPConnector(ctx, loaded.DataDir, version, verification.Composition, stdout, stderr)
	}
	if command == "owner-window" {
		return openOwnerWindow(ctx, loaded.DataDir, vectorBundleDir, stdout, stderr)
	}
	if command == "recover-owner" {
		// 活动服务仍持有资产锁；通过独立 OS 保护通道恢复，不杀进程或争夺写入权。
		if descriptor, readErr := readSharedMCPDescriptor(filepath.Join(loaded.DataDir, "runtime", "mcp-service.json")); readErr == nil {
			if _, probeErr := probeSharedMCP(ctx, descriptor); probeErr == nil {
				vault, err := localowner.ForData(loaded.DataDir)
				if err != nil {
					return err
				}
				proof, err := vault.Load(ownerRecoveryScope(loaded.DataDir), "owner-recovery")
				if err != nil {
					return err
				}
				h := hostConnector{descriptor: descriptor}
				var result map[string]string
				if err := h.controlCall(ctx, "recover", proof, struct{}{}, &result); err != nil {
					return err
				}
				return writeJSON(stdout, map[string]string{"status": "ready", "message": "管理连接已恢复"})
			}
		}
	}
	if command == "rebuild" {
		if delegated, err := tryDelegateLiveRebuild(ctx, loaded.DataDir, vectorBundleDir, *rebuildStatus, *rebuildCancel, stdout); delegated {
			return err
		}
	}
	restoreBackup := ""
	if command == "restore" {
		if strings.TrimSpace(*backup) == "" {
			return errors.New("restore 必须提供 --backup")
		}
		restoreBackup, err = filepath.Abs(*backup)
		if err != nil {
			return fmt.Errorf("解析备份路径: %w", err)
		}
	}
	allowProbingOpen := command == "mcp-http" && (*probeGate || os.Getenv(sharedMCPProbeGateEnvironment) == "1")
	runtime, err := assembly.Open(assembly.Request{
		DataDir: loaded.DataDir, RestoreBackup: restoreBackup,
		ProductSemantics: assembly.Collaborative, VectorBundleDir: vectorBundleDir,
		AllowProbingOpen: allowProbingOpen,
	})
	if err != nil {
		return err
	}
	defer runtime.Close()
	service := runtime.Product()
	kernel := runtime.Kernel()
	if command == "restore" {
		// 显式本机恢复属于 OS 保护的所有者入口；资产恢复已使旧凭据失效。
		vault, err := localowner.ForData(loaded.DataDir)
		if err != nil {
			return err
		}
		var credential string
		if runtime.UserControl().SystemID() == "" {
			credential, err = runtime.UserControl().InitializeOwner("所有者")
		} else {
			credential, err = runtime.UserControl().RecoverOwner()
		}
		if err != nil {
			return err
		}
		if err := vault.Save(runtime.UserControl().SystemID(), "owner", credential); err != nil {
			return err
		}
	}
	if command == "setup" || command == "recover-owner" {
		vault, err := localowner.ForData(loaded.DataDir)
		if err != nil {
			return err
		}
		var credential string
		if command == "setup" {
			credential, err = runtime.UserControl().InitializeOwner("所有者")
		} else {
			credential, err = runtime.UserControl().RecoverOwner()
		}
		if err != nil {
			return err
		}
		if err := vault.Save(runtime.UserControl().SystemID(), "owner", credential); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]string{"status": "ready", "message": "管理连接已建立"})
	}
	if command != "mcp-http" && command != "rules" {
		vault, err := localowner.ForData(loaded.DataDir)
		if err != nil {
			return err
		}
		credential, err := vault.Load(runtime.UserControl().SystemID(), "owner")
		if err != nil {
			return errors.New("管理连接尚未建立或需要恢复")
		}
		ctx = informationcontrol.Authenticate(ctx, credential)
		if command == "backup" || command == "restore" || command == "maintain" || command == "rebuild" {
			bound, finish, err := runtime.UserControl().Begin(ctx, contract.ManagePermission)
			if err != nil {
				return err
			}
			ctx = bound
			if err := finish(); err != nil {
				return err
			}
		}
	}
	parsedContexts, err := parseContexts(contexts)
	if err != nil {
		return err
	}
	switch command {
	case "mcp-http":
		debug.FreeOSMemory()
		resolvedToken := strings.TrimSpace(*token)
		if resolvedToken == "" {
			resolvedToken = strings.TrimSpace(os.Getenv(sharedMCPTokenEnvironment))
		}
		gated := *probeGate || os.Getenv(sharedMCPProbeGateEnvironment) == "1"
		admitting := &atomic.Bool{}
		admitting.Store(!gated)
		secured := &controlHTTPServer{
			server:          productServer(runtime),
			control:         runtime.UserControl(),
			product:         runtime.Management(),
			kernel:          runtime.UnderlyingKernel(),
			runtime:         runtime,
			generation:      runtime.OperationGeneration,
			dataDir:         loaded.DataDir,
			admitting:       admitting,
			serviceIdentity: strings.TrimSpace(os.Getenv(sharedMCPIdentityEnvironment)),
		}
		secured.window, err = newOwnerWindow(runtime, loaded.DataDir)
		if err != nil {
			return err
		}
		if err := secured.prepareRecovery(ownerRecoveryScope(loaded.DataDir)); err != nil {
			return err
		}
		return runHTTPMCP(ctx, secured, *listen, resolvedToken, stdout)
	case "create":
		kind, err := domain.ParseKind(*kindValue)
		if err != nil {
			return err
		}
		value, err := service.Create(ctx, contract.CreateInput{Kind: kind, Content: *content, Contexts: parsedContexts, Relations: qualified, Source: domain.Source{Actor: "cli"}})
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)
	case "update":
		if *revision == 0 {
			return errors.New("update 必须提供 --revision")
		}
		input := contract.UpdateInput{ID: *id, ExpectedRevision: *revision}
		if flagsWasSet(flags, "explicit-relations") {
			input.Relations = &qualified
		}
		if *content != "" {
			input.Content = content
		}
		if flagsWasSet(flags, "kind") {
			kind, err := domain.ParseKind(*kindValue)
			if err != nil {
				return err
			}
			input.Kind = &kind
		}
		if len(contexts) > 0 {
			input.Contexts = &parsedContexts
		}
		value, err := service.Update(ctx, input)
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)
	case "read":
		value, err := service.ReadInformation(ctx, *id)
		if err != nil {
			return err
		}
		return writeJSON(stdout, struct {
			domain.Information
			Basis          string                   `json:"basis"`
			Clarifications []contract.Clarification `json:"clarifications"`
		}{value.Information, value.Basis, value.Clarifications})
	case "evidence-read":
		value, err := service.ReadEvidenceWithBasis(ctx, *id)
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)
	case "check":
		var refs []string
		if err := json.Unmarshal([]byte(*bases), &refs); err != nil {
			return err
		}
		results, err := service.CheckInformation(ctx, refs)
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"results": results})
	case "search":
		values, err := service.Search(ctx, contract.SearchInput{Query: *query, Contexts: parsedContexts, Limit: *limit})
		if err != nil {
			return err
		}
		return writeJSON(stdout, values)
	case "navigate":
		value, err := service.Navigate(ctx, []string{*id}, relations, *depth, *limit)
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)
	case "rules":
		fmt.Fprint(stdout, service.Rules(ctx))
		return nil
	case "backup":
		if strings.TrimSpace(*output) == "" {
			return errors.New("backup 必须提供 --output")
		}
		if err := runtime.Backup(*output); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]string{"backup": *output})
	case "restore":
		result, err := kernel.Maintain(ctx, true)
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"restored": *backup, "organization": result})
	case "maintain", "rebuild":
		if command == "rebuild" && (*rebuildStatus || *rebuildCancel) {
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

func parseContexts(values []string) ([]domain.Context, error) {
	contexts := make([]domain.Context, 0, len(values))
	for _, value := range values {
		key, item, ok := strings.Cut(value, "=")
		if !ok || strings.TrimSpace(key) == "" || strings.TrimSpace(item) == "" {
			return nil, fmt.Errorf("场景 %q 必须采用 key=value 格式", value)
		}
		contexts = append(contexts, domain.Context{Key: key, Value: item})
	}
	return contexts, nil
}

func flagsWasSet(flags *flag.FlagSet, name string) bool {
	found := false
	flags.Visit(func(current *flag.Flag) {
		if current.Name == name {
			found = true
		}
	})
	return found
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

func runHTTPMCP(ctx context.Context, server httpMCPServer, address, token string, stdout io.Writer) error {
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
	if owner, ok := server.(interface{ SetOwnerQuit(func()) }); ok {
		owner.SetOwnerQuit(func() {
			select {
			case shutdownRequested <- struct{}{}:
			default:
			}
		})
	}
	endpoint := "http://" + net.JoinHostPort(tcpAddress.IP.String(), strconv.Itoa(tcpAddress.Port))
	publishFinal, cleanupDescriptor, err := publishSharedMCPDescriptorFromEnvironment(endpoint)
	if err != nil {
		_ = listener.Close()
		return err
	}
	defer cleanupDescriptor()
	isAdmitting := func() bool {
		if gate, ok := server.(interface{ IsAdmitting() bool }); ok {
			return gate.IsAdmitting()
		}
		return true
	}
	storeID := func() string {
		if st, ok := server.(interface{ StoreID() string }); ok {
			return st.StoreID()
		}
		return ""
	}
	if setter, ok := server.(interface{ SetPublishAdmitted(func() error) }); ok {
		setter.SetPublishAdmitted(func() error {
			if publishFinal != nil {
				if err := publishFinal(); err != nil {
					return err
				}
			}
			if publisher, ok := server.(interface{ PublishOwnerEntry(string) error }); ok {
				_ = publisher.PublishOwnerEntry(endpoint)
			}
			return nil
		})
	}
	baseHandler := server.HTTPHandler()
	var handler http.Handler = baseHandler
	if strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment)) != "" {
		handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case sharedMCPStatusPath:
				if request.Method != http.MethodGet {
					http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				payload := map[string]string{
					"service_identity":     os.Getenv(sharedMCPIdentityEnvironment),
					"composition_identity": os.Getenv(sharedMCPCompositionEnvironment),
					"upgrade_protocol":     "v1",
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
				if request.Header.Get("X-Ownward-Explicit-Stop") != "1" {
					http.Error(writer, "explicit version transition required", http.StatusConflict)
					return
				}
				if request.Method != http.MethodPost {
					http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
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
	}
	if strings.TrimSpace(token) != "" {
		handler = bearerTokenHandler(handler, strings.TrimSpace(token))
	}
	if mounted, ok := server.(interface{ BrowserHandler(string) http.Handler }); ok {
		browser := mounted.BrowserHandler(endpoint)
		if browser != nil {
			gatedBrowser := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !isAdmitting() {
					http.Error(w, "service probing, not yet admitting", http.StatusServiceUnavailable)
					return
				}
				browser.ServeHTTP(w, r)
			})
			handler = mountOwnerWindow(handler, gatedBrowser)
		}
	}
	if isAdmitting() {
		if publisher, ok := server.(interface{ PublishOwnerEntry(string) error }); ok {
			// Rebuildable window metadata must not gate ordinary machine access.
			// The explicit owner command can retry and report an entry-only error.
			_ = publisher.PublishOwnerEntry(endpoint)
		}
	}
	httpServer := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	if err := writeJSON(stdout, map[string]string{"endpoint": endpoint}); err != nil {
		_ = listener.Close()
		return err
	}
	result := make(chan error, 1)
	go func() { result <- httpServer.Serve(listener) }()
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
	stopRequests()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return err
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
	fmt.Fprintln(writer, "用法: ownward <install|upgrade|setup|recover-owner|owner-window|mcp|mcp-http|codex-configure|codex-connect|create|update|read|evidence-read|check|search|navigate|rules|backup|restore|maintain|rebuild|version> [选项]")
	fmt.Fprintln(writer, "信息类型:", strings.Join(kindNames(), ", "))
}

func kindNames() []string {
	values := domain.Kinds()
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, strconv.Quote(string(value)))
	}
	return result
}

type stringList []string

func (s *stringList) String() string {
	return strings.Join(*s, ",")
}

func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}
