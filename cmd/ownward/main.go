package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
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

	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/config"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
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
	case "version", "codex-configure", "codex-connect",
		"mcp", "mcp-http",
		"create", "update", "read", "evidence-read", "check", "search", "navigate", "rules", "status",
		"forget",
		"backup", "restore", "maintain", "rebuild", "migrate", "export-drafts":
		return true
	default:
		return false
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("请指定子命令（例：ownward mcp、ownward search、ownward create）")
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
	if command == "codex-configure" {
		return configureCodex(args[1:], stdout, stderr)
	}
	if command == "codex-connect" {
		return runCodexConnect(ctx, stdout, stderr)
	}
	if command == "forget" {
		return runForgetCLI(ctx, args[1:], stdout, stderr)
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
	output := flags.String("output", "", "输出文件或目录路径")
	backup := flags.String("backup", "", "待恢复的备份文件")
	archive := flags.String("archive", "", "待导出草稿的旧版备份归档")
	explicitRelations := flags.String("explicit-relations", "", "完整明确关系的 JSON 数组；新建时 $self 表示本资产")
	bases := flags.String("bases", "", "check 使用的 basis JSON 数组")
	listen := flags.String("listen", "127.0.0.1:0", "Streamable HTTP MCP 监听地址，仅允许本机回环地址")
	token := flags.String("token", "", "Streamable HTTP MCP 可选的 Bearer Token")
	keepOriginal := flags.Bool("keep-original", false, "update 时保留被替换版本的原件")
	includeOriginal := flags.Bool("include-original", false, "read 时一并返回已保存的原件")
	operationID := flags.String("operation-id", "", "可选显式跨进程写幂等操作标识")
	searchPageMode := flags.Bool("page", false, "search 时输出含续页游标与降级状态的完整页对象")
	searchCursor := flags.String("cursor", "", "search 续页游标（提供时自动使用完整页对象输出）")
	rebuildStatus := flags.Bool("status", false, "查看当前可续接重建状态")
	rebuildCancel := flags.Bool("cancel", false, "取消已中断的重建候选世代并清理")
	migrateAbort := flags.Bool("abort", false, "在切换提交前安全回退未完成的 v1->v2 迁移")
	newSystemID := flags.Bool("new-system-id", false, "从备份恢复为全新体系身份（用于分叉已冻结或退役备份）")
	dropDrafts := flags.Bool("drop-drafts", false, "在核对已导出的草稿清单一致后丢弃旧版未发布草稿")
	draftExport := flags.String("draft-export", "", "ownward export-drafts 生成的 export-manifest.json 路径")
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
	parsedContexts, err := parseContexts(contexts)
	if err != nil {
		return err
	}

	if command == "export-drafts" {
		if strings.TrimSpace(*output) == "" {
			return errors.New("export-drafts 必须提供 --output 导出目录")
		}
		targetDataDir := ""
		if strings.TrimSpace(*archive) == "" {
			loaded, lErr := config.Load(*dataDir)
			if lErr != nil {
				return lErr
			}
			targetDataDir = loaded.DataDir
		}
		manifest, mErr := assembly.ExportDrafts(ctx, targetDataDir, *archive, *output)
		if mErr != nil {
			return mErr
		}
		return writeJSON(stdout, manifest)
	}

	loaded, err := config.Load(*dataDir)
	if err != nil {
		return err
	}
	if loaded.System != "" && command != "migrate" {
		state, err := assembly.ReadLocalIdentity(ctx, loaded.DataDir)
		if err != nil || state.InformationControl == nil || state.InformationControl.SystemID != loaded.System {
			return errors.New("已选择的资料暂不可用，请核对数据目录配置；未创建替代资料")
		}
	}

	if command == "migrate" {
		if err := rejectIfLiveServiceRunning(ctx, loaded.DataDir); err != nil {
			return err
		}
		if *migrateAbort {
			if err := assembly.AbortMigration(ctx, loaded.DataDir); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"aborted": true, "data_dir": loaded.DataDir})
		}
		vectorBundleDir, err := currentVectorBundleDirectory()
		if err != nil {
			return err
		}
		res, err := assembly.Migrate(ctx, assembly.MigrateRequest{
			DataDir:             loaded.DataDir,
			VectorBundleDir:     vectorBundleDir,
			DropDrafts:          *dropDrafts,
			DraftExportManifest: *draftExport,
		})
		if err != nil {
			return err
		}
		_ = protectDataDirectory(loaded.DataDir)
		return writeJSON(stdout, res)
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

	if command == "status" && strings.TrimSpace(*id) == "" {
		if desc, ok := discoverMatchingLiveService(ctx, loaded.DataDir); ok {
			var out any
			if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/status", map[string]string{}, &out); err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		verdict, _, vErr := assembly.InspectAndAssess(ctx, loaded.DataDir, assembly.Collaborative, vectorBundleDir)
		if vErr != nil && verdict.Inspection.Kind == "" {
			return vErr
		}
		return writeJSON(stdout, verdict)
	}

	if command == "restore" {
		if err := rejectIfLiveServiceRunning(ctx, loaded.DataDir); err != nil {
			return err
		}
	}

	wholeCallOpID := strings.TrimSpace(*operationID)
	if (command == "create" || command == "update") && wholeCallOpID == "" {
		wholeCallOpID = connectionID()
	}
	var uncertainSentGen uint64
	var uncertainSent bool

	if command != "mcp-http" && command != "restore" {
		if delegated, sentGen, dErr := tryDelegateCLICommand(ctx, command, loaded.DataDir, cliCommandArgs{
			content:         *content,
			contentSet:      flagsWasSet(flags, "content"),
			kindValue:       *kindValue,
			kindSet:         flagsWasSet(flags, "kind"),
			id:              *id,
			revision:        *revision,
			query:           *query,
			limit:           *limit,
			depth:           *depth,
			output:          *output,
			bases:           *bases,
			keepOriginal:    *keepOriginal,
			includeOriginal: *includeOriginal,
			operationID:     wholeCallOpID,
			page:            *searchPageMode,
			cursor:          *searchCursor,
			rebuildStatus:   *rebuildStatus,
			rebuildCancel:   *rebuildCancel,
			contexts:        parsedContexts,
			contextsSet:     len(contexts) > 0,
			relations:       relations,
			qualified:       qualified,
			qualifiedSet:    flagsWasSet(flags, "explicit-relations"),
		}, stdout); delegated {
			return dErr
		} else if sentGen > 0 {
			uncertainSent = true
			uncertainSentGen = sentGen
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

	runtime, err := assembly.Open(assembly.Request{
		DataDir:             loaded.DataDir,
		RestoreBackup:       restoreBackup,
		RestoreNewSystemID:  *newSystemID,
		RestoreDropDrafts:   *dropDrafts,
		RestoreDraftExport:  *draftExport,
		AllowDerivedRebuild: command == "rebuild",
		ProductSemantics:    assembly.Collaborative,
		VectorBundleDir:     vectorBundleDir,
		WarmVector:          command == "mcp-http",
	})
	if err != nil {
		return err
	}
	defer runtime.Close()
	_ = protectDataDirectory(loaded.DataDir)

	service := runtime.Product()
	kernel := runtime.Kernel()

	switch command {
	case "mcp-http":
		debug.FreeOSMemory()
		if st := runtime.Streaming(); st != nil {
			st.StartShortVectorWorker()
		}
		resolvedBearer := strings.TrimSpace(*token)
		if resolvedBearer == "" {
			resolvedBearer = strings.TrimSpace(os.Getenv(sharedMCPTokenEnvironment))
		}
		resolvedControl := strings.TrimSpace(os.Getenv(sharedMCPControlTokenEnvironment))
		if resolvedControl == "" {
			resolvedControl, err = randomHexToken32()
			if err != nil {
				return err
			}
		}
		serviceDescPath := strings.TrimSpace(os.Getenv(sharedMCPDescriptorEnvironment))
		if serviceDescPath == "" && resolvedBearer != "" {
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
		secured := &controlHTTPServer{
			server:          productServer(runtime),
			control:         runtime.UserControl(),
			product:         runtime.Management(),
			kernel:          runtime.UnderlyingKernel(),
			runtime:         runtime,
			generation:      runtime.OperationGeneration,
			dataDir:         loaded.DataDir,
			serviceIdentity: svcIdentity,
			controlToken:    resolvedControl,
		}
		return runHTTPMCPWithOptions(ctx, secured, *listen, resolvedBearer, stdout, httpMCPOptions{
			serviceDescriptorPath: serviceDescPath,
			controlDescriptorPath: controlDescPath,
			controlToken:          resolvedControl,
			serviceIdentity:       svcIdentity,
			compositionIdentity:   compID,
			idleTimeout:           idleTimeout,
		})

	case "create":
		if uncertainSent && uncertainSentGen == 0 {
			return errors.New("无法确认已发送变更的操作代次")
		}
		kind, err := domain.ParseKind(*kindValue)
		if err != nil {
			return err
		}
		in := contract.CreateInput{
			ClientOperationID: wholeCallOpID,
			Kind:              kind,
			Content:           *content,
			Contexts:          parsedContexts,
			Relations:         qualified,
			Source:            domain.Source{Actor: "cli"},
		}
		callCtx := attachCLIMutationIdentity(ctx, wholeCallOpID, uncertainSentGen)
		value, err := service.Create(callCtx, in)
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)

	case "update":
		if uncertainSent && uncertainSentGen == 0 {
			return errors.New("无法确认已发送变更的操作代次")
		}
		if *revision == 0 {
			return errors.New("update 必须提供 --revision")
		}
		input := contract.UpdateInput{
			ClientOperationID: wholeCallOpID,
			ID:                *id,
			ExpectedRevision:  *revision,
			KeepOriginal:      *keepOriginal,
		}
		if flagsWasSet(flags, "explicit-relations") {
			input.Relations = &qualified
		}
		if flagsWasSet(flags, "content") || *content != "" {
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
		callCtx := attachCLIMutationIdentity(ctx, wholeCallOpID, uncertainSentGen)
		value, err := service.Update(callCtx, input)
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)

	case "read":
		value, err := service.ReadInformation(ctx, *id, contract.ReadOptions{IncludeOriginal: *includeOriginal})
		if err != nil {
			return err
		}
		return writeJSON(stdout, cliReadResponse{
			Information:    value.Information,
			Basis:          value.Basis,
			Clarifications: value.Clarifications,
			Original:       value.Original,
		})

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
		trimmedCursor := strings.TrimSpace(*searchCursor)
		if trimmedCursor == "" {
			if st := runtime.Streaming(); st != nil {
				st.CatchUpShortVectors(ctx, 8, 400*time.Millisecond)
			}
		}
		in := contract.SearchInput{
			Query:    *query,
			Contexts: parsedContexts,
			Limit:    *limit,
			Cursor:   trimmedCursor,
		}
		if *searchPageMode || trimmedCursor != "" {
			pageOut, err := runtime.Management().SearchPage(ctx, in)
			if err != nil {
				return err
			}
			return writeJSON(stdout, pageOut)
		}
		values, err := service.Search(ctx, in)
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

	case "status":
		value, err := runtime.Management().OrganizationFor(ctx, strings.TrimSpace(*id))
		if err != nil {
			return err
		}
		return writeJSON(stdout, value)

	case "backup":
		if strings.TrimSpace(*output) == "" {
			return errors.New("backup 必须提供 --output")
		}
		absOut, err := filepath.Abs(*output)
		if err != nil {
			return err
		}
		if err := runtime.Backup(absOut); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]string{"backup": *output})

	case "restore":
		result, err := kernel.Maintain(ctx, true)
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"restored":     *backup,
			"system_id":    runtime.UserControl().SystemID(),
			"organization": result,
		})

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

func attachCLIMutationIdentity(ctx context.Context, opID string, generation uint64) context.Context {
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return ctx
	}
	return contract.WithOperation(ctx, contract.OperationIdentity{
		ID:         opID,
		Generation: generation,
	})
}

type cliCommandArgs struct {
	content         string
	contentSet      bool
	kindValue       string
	kindSet         bool
	id              string
	revision        uint64
	query           string
	limit           int
	depth           int
	output          string
	bases           string
	keepOriginal    bool
	includeOriginal bool
	operationID     string
	page            bool
	cursor          string
	rebuildStatus   bool
	rebuildCancel   bool
	contexts        []domain.Context
	contextsSet     bool
	relations       []string
	qualified       []domain.ExplicitRelation
	qualifiedSet    bool
}

func computeDataIdentity(dataDir string) (string, error) {
	norm, err := normalizeDataDirectory(dataDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(norm))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func discoverMatchingLiveService(ctx context.Context, dataDir string) (*sharedMCPDescriptor, bool) {
	expectedDataID, err := computeDataIdentity(dataDir)
	if err != nil {
		return nil, false
	}
	descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	ins := inspectSharedMCPDescriptor(ctx, descPath)
	if ins.State != descriptorAlive || ins.Descriptor == nil {
		return nil, false
	}
	if ins.Descriptor.DataIdentity != expectedDataID {
		return nil, false
	}
	return ins.Descriptor, true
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
		return fmt.Errorf("资料目录仍有活动守护进程正在运行（PID %d），请先停止服务后再执行此操作", ins.Descriptor.PID)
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
	req, err := http.NewRequestWithContext(ctx, method, endpoint+controlPrefix+subPath, bodyReader)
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

func waitDaemonProcessDead(ctx context.Context, pid int) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) && ctx.Err() == nil {
		if checkProcessLiveness(pid) == processLivenessDead {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func fetchDaemonOperationGeneration(ctx context.Context, desc *sharedMCPDescriptor) (uint64, error) {
	if desc == nil {
		return 0, errors.New("服务描述缺失")
	}
	var genOut struct {
		Generation uint64 `json:"generation"`
	}
	if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "generation", nil, &genOut); err != nil {
		return 0, err
	}
	if genOut.Generation == 0 {
		return 0, errors.New("服务未提供有效操作代次")
	}
	return genOut.Generation, nil
}

// prepareDaemonMutationGeneration obtains and validates a non-zero operation
// generation BEFORE sending any mutation request. If the generation fetch fails
// before the mutation is sent:
//   - if no live daemon remains, waits for the old process to exit and signals
//     canDirect=true so CLI safely opens the store directly as an unsent call;
//   - if a live daemon exists, retries GET /generation once and fails closed if
//     still unavailable (never sending Generation=0 or crossing a barrier).
func prepareDaemonMutationGeneration(ctx context.Context, dataDir string, initial *sharedMCPDescriptor) (*sharedMCPDescriptor, uint64, bool, error) {
	gen, err := fetchDaemonOperationGeneration(ctx, initial)
	if err == nil {
		return initial, gen, false, nil
	}
	if ctx.Err() != nil {
		return nil, 0, false, ctx.Err()
	}
	nextDesc, ok := discoverMatchingLiveService(ctx, dataDir)
	if !ok {
		if initial != nil {
			waitDaemonProcessDead(ctx, initial.PID)
		}
		return nil, 0, true, nil
	}
	gen2, err2 := fetchDaemonOperationGeneration(ctx, nextDesc)
	if err2 == nil {
		return nextDesc, gen2, false, nil
	}
	return nil, 0, false, fmt.Errorf("获取服务操作代次失败: %w", err2)
}

func callLiveDaemonMutationJSON(ctx context.Context, dataDir string, initial *sharedMCPDescriptor, subPath string, reqBody any, out any) (bool, error) {
	err := callLiveDaemonJSON(ctx, initial.Endpoint, initial.BearerToken, "", subPath, reqBody, out)
	if err == nil || ctx.Err() != nil {
		return true, err
	}
	var netErr net.Error
	isTransportDrop := errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "connection") || strings.Contains(err.Error(), "EOF")
	if !isTransportDrop {
		return true, err
	}
	nextDesc, ok := discoverMatchingLiveService(ctx, dataDir)
	if !ok {
		if initial != nil {
			waitDaemonProcessDead(ctx, initial.PID)
		}
		return false, nil
	}
	return true, callLiveDaemonJSON(ctx, nextDesc.Endpoint, nextDesc.BearerToken, "", subPath, reqBody, out)
}

func tryDelegateCLICommand(ctx context.Context, command, dataDir string, a cliCommandArgs, stdout io.Writer) (bool, uint64, error) {
	desc, ok := discoverMatchingLiveService(ctx, dataDir)
	if !ok {
		return false, 0, nil
	}
	switch command {
	case "create":
		kind, err := domain.ParseKind(a.kindValue)
		if err != nil {
			return true, 0, err
		}
		opID := strings.TrimSpace(a.operationID)
		if opID == "" {
			opID = connectionID()
		}
		activeDesc, sentGen, canDirect, genErr := prepareDaemonMutationGeneration(ctx, dataDir, desc)
		if canDirect {
			return false, 0, nil
		}
		if genErr != nil {
			return true, 0, genErr
		}
		in := cliCreateRequest{
			Input: contract.CreateInput{
				ClientOperationID: opID,
				Kind:              kind,
				Content:           a.content,
				Contexts:          a.contexts,
				Relations:         a.qualified,
				Source:            domain.Source{Actor: "cli"},
			},
			OperationID: opID,
			Generation:  sentGen,
		}
		var out contract.MutationResult
		handled, dErr := callLiveDaemonMutationJSON(ctx, dataDir, activeDesc, "product/create", in, &out)
		if !handled {
			return false, sentGen, nil
		}
		if dErr != nil {
			return true, sentGen, dErr
		}
		return true, sentGen, writeJSON(stdout, out)

	case "update":
		if a.revision == 0 {
			return true, 0, errors.New("update 必须提供 --revision")
		}
		opID := strings.TrimSpace(a.operationID)
		if opID == "" {
			opID = connectionID()
		}
		input := contract.UpdateInput{
			ClientOperationID: opID,
			ID:                a.id,
			ExpectedRevision:  a.revision,
			KeepOriginal:      a.keepOriginal,
		}
		if a.qualifiedSet {
			qualifiedCopy := a.qualified
			input.Relations = &qualifiedCopy
		}
		if a.contentSet || a.content != "" {
			c := a.content
			input.Content = &c
		}
		if a.kindSet {
			kind, err := domain.ParseKind(a.kindValue)
			if err != nil {
				return true, 0, err
			}
			input.Kind = &kind
		}
		if a.contextsSet {
			ctxCopy := a.contexts
			input.Contexts = &ctxCopy
		}
		activeDesc, sentGen, canDirect, genErr := prepareDaemonMutationGeneration(ctx, dataDir, desc)
		if canDirect {
			return false, 0, nil
		}
		if genErr != nil {
			return true, 0, genErr
		}
		var out contract.MutationResult
		handled, dErr := callLiveDaemonMutationJSON(ctx, dataDir, activeDesc, "product/update", cliUpdateRequest{Input: input, OperationID: opID, Generation: sentGen}, &out)
		if !handled {
			return false, sentGen, nil
		}
		if dErr != nil {
			return true, sentGen, dErr
		}
		return true, sentGen, writeJSON(stdout, out)

	case "read":
		var out cliReadResponse
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/read", cliReadRequest{ID: a.id, IncludeOriginal: a.includeOriginal}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "evidence-read":
		var out contract.EvidenceRead
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/evidence-read", map[string]string{"id": a.id}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "check":
		var refs []string
		if err := json.Unmarshal([]byte(a.bases), &refs); err != nil {
			return true, 0, err
		}
		var out map[string]any
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/check", map[string]any{"bases": refs}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "search":
		trimmedCursor := strings.TrimSpace(a.cursor)
		in := contract.SearchInput{
			Query:    a.query,
			Contexts: a.contexts,
			Limit:    a.limit,
			Cursor:   trimmedCursor,
		}
		if a.page || trimmedCursor != "" {
			var out contract.SearchPage
			if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/search-page", in, &out); err != nil {
				return true, 0, err
			}
			return true, 0, writeJSON(stdout, out)
		}
		var out []contract.SearchResult
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/search", in, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "navigate":
		var out contract.NavigationResult
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/navigate", cliNavigateRequest{IDs: []string{a.id}, Relations: a.relations, Depth: a.depth, Limit: a.limit}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "rules":
		var out struct {
			Rules string `json:"rules"`
		}
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/rules", map[string]string{}, &out); err != nil {
			return true, 0, err
		}
		_, wErr := fmt.Fprint(stdout, out.Rules)
		return true, 0, wErr

	case "status":
		var out contract.OrganizationState
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/status", map[string]string{"id": strings.TrimSpace(a.id)}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "backup":
		if strings.TrimSpace(a.output) == "" {
			return true, 0, errors.New("backup 必须提供 --output")
		}
		absOut, err := filepath.Abs(a.output)
		if err != nil {
			return true, 0, err
		}
		ctrl, err := readMatchingControlDescriptor(dataDir, desc)
		if err != nil {
			return true, 0, err
		}
		var out map[string]string
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "backup", map[string]string{"output": absOut}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, map[string]string{"backup": a.output})

	case "maintain":
		ctrl, err := readMatchingControlDescriptor(dataDir, desc)
		if err != nil {
			return true, 0, err
		}
		var out any
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "maintain", map[string]string{}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	case "rebuild":
		ctrl, err := readMatchingControlDescriptor(dataDir, desc)
		if err != nil {
			return true, 0, err
		}
		action := "run"
		if a.rebuildCancel {
			action = "cancel"
		} else if a.rebuildStatus {
			action = "status"
		}
		var out any
		if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "rebuild", map[string]string{"action": action}, &out); err != nil {
			return true, 0, err
		}
		return true, 0, writeJSON(stdout, out)

	default:
		return false, 0, nil
	}
}

func parseForgetAssetSpecs(specs []string) ([]contract.AssetVersion, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]contract.AssetVersion, 0, len(specs))
	for _, raw := range specs {
		assetID, revStr, ok := strings.Cut(strings.TrimSpace(raw), "@")
		if !ok || strings.TrimSpace(assetID) == "" || strings.TrimSpace(revStr) == "" {
			return nil, fmt.Errorf("遗忘目标 %q 必须采用 <asset_id>@<revision> 格式", raw)
		}
		rev, err := strconv.ParseUint(strings.TrimSpace(revStr), 10, 64)
		if err != nil || rev == 0 {
			return nil, fmt.Errorf("遗忘目标 %q 的版本号无效", raw)
		}
		out = append(out, contract.AssetVersion{ID: strings.TrimSpace(assetID), Revision: rev})
	}
	return out, nil
}

func runForgetCLI(ctx context.Context, rawArgs []string, stdout, stderr io.Writer) error {
	var dataDir string
	var opID string
	var mode string
	var assetSpecs []string

	setMode := func(next string) error {
		if mode != "" && mode != next {
			return errors.New("forget 每次只能指定 --propose、--status、--approve 或 --decline 之一")
		}
		mode = next
		return nil
	}

	for i := 0; i < len(rawArgs); i++ {
		arg := rawArgs[i]
		name, inlineVal, hasInline := strings.Cut(arg, "=")
		switch name {
		case "-data-dir", "--data-dir":
			if hasInline {
				dataDir = inlineVal
			} else if i+1 < len(rawArgs) {
				i++
				dataDir = rawArgs[i]
			} else {
				return errors.New("--data-dir 缺少参数值")
			}
		case "-id", "--id":
			if hasInline {
				opID = inlineVal
			} else if i+1 < len(rawArgs) {
				i++
				opID = rawArgs[i]
			} else {
				return errors.New("--id 缺少参数值")
			}
		case "-asset", "--asset":
			if hasInline {
				assetSpecs = append(assetSpecs, inlineVal)
			} else if i+1 < len(rawArgs) {
				i++
				assetSpecs = append(assetSpecs, rawArgs[i])
			} else {
				return errors.New("--asset 缺少参数值")
			}
		case "-propose", "--propose":
			if err := setMode("propose"); err != nil {
				return err
			}
			if hasInline && inlineVal != "" && inlineVal != "true" {
				opID = inlineVal
			}
		case "-status", "--status":
			if err := setMode("status"); err != nil {
				return err
			}
			if hasInline && inlineVal != "" && inlineVal != "true" {
				opID = inlineVal
			} else if !hasInline && i+1 < len(rawArgs) && !strings.HasPrefix(rawArgs[i+1], "-") {
				i++
				opID = rawArgs[i]
			}
		case "-approve", "--approve":
			if err := setMode("approve"); err != nil {
				return err
			}
			if hasInline && inlineVal != "" && inlineVal != "true" {
				opID = inlineVal
			} else if !hasInline && i+1 < len(rawArgs) && !strings.HasPrefix(rawArgs[i+1], "-") {
				i++
				opID = rawArgs[i]
			}
		case "-decline", "--decline":
			if err := setMode("decline"); err != nil {
				return err
			}
			if hasInline && inlineVal != "" && inlineVal != "true" {
				opID = inlineVal
			} else if !hasInline && i+1 < len(rawArgs) && !strings.HasPrefix(rawArgs[i+1], "-") {
				i++
				opID = rawArgs[i]
			}
		default:
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("未知 forget 选项 %q", arg)
			}
			if opID == "" {
				opID = arg
			} else {
				return fmt.Errorf("多余的参数 %q", arg)
			}
		}
	}

	opID = strings.TrimSpace(opID)
	if mode == "" {
		return errors.New("forget 必须显式指定 --propose、--status、--approve <op_id> 或 --decline <op_id>")
	}
	if opID == "" {
		return errors.New("forget 必须提供操作标识 <op_id>")
	}
	targets, err := parseForgetAssetSpecs(assetSpecs)
	if err != nil {
		return err
	}
	if mode == "propose" && len(targets) == 0 {
		return errors.New("forget --propose 必须至少指定一项 --asset <id>@<revision>")
	}

	loaded, err := config.Load(dataDir)
	if err != nil {
		return err
	}
	if loaded.System != "" {
		state, sErr := assembly.ReadLocalIdentity(ctx, loaded.DataDir)
		if sErr != nil || state.InformationControl == nil || state.InformationControl.SystemID != loaded.System {
			return errors.New("已选择的资料暂不可用，请核对数据目录配置；未创建替代资料")
		}
	}
	vectorBundleDir, err := currentVectorBundleDirectory()
	if err != nil {
		return err
	}

	if mode == "approve" {
		return runForgetApproveTTY(ctx, loaded.DataDir, vectorBundleDir, opID, targets, stdout, stderr)
	}

	if desc, ok := discoverMatchingLiveService(ctx, loaded.DataDir); ok {
		switch mode {
		case "propose":
			var rec contract.ForgetReceipt
			if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/forget-propose", contract.ForgetRequest{ID: opID, Targets: targets}, &rec); err != nil {
				return err
			}
			return writeJSON(stdout, rec)
		case "status":
			var rec contract.ForgetReceipt
			if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, "", "product/forget-status", map[string]string{"id": opID}, &rec); err != nil {
				return err
			}
			return writeJSON(stdout, rec)
		case "decline":
			ctrl, cErr := readMatchingControlDescriptor(loaded.DataDir, desc)
			if cErr != nil {
				return cErr
			}
			var rec contract.ForgetReceipt
			if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "forget/decide", cliForgetDecideRequest{ID: opID, Approve: false, Targets: targets}, &rec); err != nil {
				return err
			}
			return writeJSON(stdout, rec)
		}
	}

	rt, err := assembly.Open(assembly.Request{
		DataDir:          loaded.DataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  vectorBundleDir,
	})
	if err != nil {
		return err
	}
	defer rt.Close()
	_ = protectDataDirectory(loaded.DataDir)
	mgmt := rt.Management()
	switch mode {
	case "propose":
		rec, err := mgmt.ProposeForget(ctx, contract.ForgetRequest{ID: opID, Targets: targets})
		if err != nil {
			return err
		}
		return writeJSON(stdout, rec)
	case "status":
		rec, err := mgmt.ForgetStatus(ctx, opID)
		if err != nil {
			return err
		}
		return writeJSON(stdout, rec)
	case "decline":
		rec, err := mgmt.DecideForgetTargets(ctx, opID, false, "", targets)
		if err != nil {
			return err
		}
		return writeJSON(stdout, rec)
	default:
		return fmt.Errorf("未知 forget 模式 %q", mode)
	}
}

func runForgetApproveTTY(ctx context.Context, dataDir, vectorBundleDir, opID string, targets []contract.AssetVersion, stdout, stderr io.Writer) error {
	if stdout != os.Stdout || !isInteractiveTerminal(os.Stdin) || !isInteractiveTerminal(os.Stdout) {
		return errors.New("forget --approve 必须在真实交互式终端（TTY）中运行；非交互管道或重定向已被拒绝，尚未执行任何删除")
	}
	verification, err := assembly.PreflightSharedConnector(assembly.Collaborative, vectorBundleDir)
	if err != nil {
		return err
	}
	if ins, iErr := boundedstore.InspectDeployment(ctx, dataDir); iErr != nil {
		return fmt.Errorf("检查资料目录状态失败，尚未执行删除: %w", iErr)
	} else if ins.Kind == boundedstore.DeploymentFresh {
		return errors.New("资料目录为空白未初始化状态，不存在待批准的遗忘提议")
	}

	desc, err := ensureSharedMCPService(ctx, dataDir, version, verification.Composition, stderr)
	if err != nil {
		return fmt.Errorf("后台守护未就绪或资料目录被占用，尚未执行删除（提议仍保持待确认状态）: %w", err)
	}
	ctrl, err := readMatchingControlDescriptor(dataDir, desc)
	if err != nil {
		return fmt.Errorf("无法获取后台守护本机控制令牌，尚未执行删除: %w", err)
	}

	var detail cliForgetInspectResponse
	if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "forget/inspect", cliForgetInspectRequest{ID: opID, Targets: targets}, &detail); err != nil {
		return err
	}
	switch detail.Receipt.Status {
	case "stopping", "cleaning", "completed":
		return writeJSON(stdout, detail.Receipt)
	case "declined":
		return fmt.Errorf("%w: 该遗忘操作已被拒绝，不能翻转批准", contract.ErrForgetConflict)
	}
	if detail.ConfirmCode == "" {
		return errors.New("未能生成有效的人工确认核验码，尚未执行删除")
	}

	fmt.Fprintf(stdout, "=== Ownward 永久遗忘确认（操作标识：%s）===\n", opID)
	fmt.Fprintf(stdout, "以下共 %d 项权威资料及其本机派生索引、历史原件将被不可逆永久擦除：\n", len(detail.Receipt.Preview))
	for idx, p := range detail.Receipt.Preview {
		origNote := "无"
		if p.HasOriginal {
			origNote = "含已保存原件（一并擦除）"
		}
		fmt.Fprintf(stdout, "[%d] ID: %s | 版本: %d | 类型: %s | 字节数: %d | 原件: %s | 创建于: %s\n",
			idx+1, p.ID, p.Revision, p.Kind, p.ContentBytes, origNote, p.CreatedAt)
		if p.Source.Actor != "" || p.Source.Ref != "" {
			fmt.Fprintf(stdout, "    来源: %s %s\n", p.Source.Actor, p.Source.Ref)
		}
		fmt.Fprintf(stdout, "    正文预览: %s\n", p.ContentPrefix)
	}
	fmt.Fprintf(stdout, "\n防误触核验码: %s\n", detail.ConfirmCode)
	fmt.Fprint(stdout, "请核对上方权威原文预览，输入 8 位核验码确认永久删除（其他任意输入取消）: ")

	reader := bufio.NewReader(os.Stdin)
	line, readErr := reader.ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("读取终端确认输入失败，尚未执行删除: %w", readErr)
	}
	entered := strings.ToUpper(strings.TrimSpace(line))
	if entered == "" || subtle.ConstantTimeCompare([]byte(entered), []byte(detail.ConfirmCode)) != 1 {
		return errors.New("核验码不匹配或已取消，尚未执行任何删除（提议仍保持待确认状态）")
	}

	var decided contract.ForgetReceipt
	if err := callLiveDaemonJSON(ctx, desc.Endpoint, desc.BearerToken, ctrl.ControlToken, "forget/decide", cliForgetDecideRequest{
		ID:          opID,
		Approve:     true,
		ConfirmCode: entered,
		Targets:     targets,
	}, &decided); err != nil {
		return err
	}
	return writeJSON(stdout, decided)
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
			Endpoint:        endpoint,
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
			Schema:          "ownward.shared-mcp/v1",
			PID:             pid,
			Endpoint:        endpoint,
			BearerToken:     bearerToken,
			ServiceIdentity: identity,
			DataIdentity:    dataIdentity,
			StartedAt:       startedAt,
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
	hasPendingForget := func() bool {
		if fg, ok := server.(interface{ HasPendingForget(context.Context) bool }); ok {
			return fg.HasPendingForget(ctx)
		}
		return false
	}

	var inFlight atomic.Int64
	var lastActivityUnixNano atomic.Int64
	lastActivityUnixNano.Store(time.Now().UnixNano())

	baseHandler := server.HTTPHandler()
	var handler http.Handler = baseHandler
	if opts.serviceDescriptorPath != "" || opts.controlDescriptorPath != "" {
		svcIdentity := opts.serviceIdentity
		if svcIdentity == "" {
			svcIdentity = os.Getenv(sharedMCPIdentityEnvironment)
		}
		compIdentity := opts.compositionIdentity
		if compIdentity == "" {
			compIdentity = os.Getenv(sharedMCPCompositionEnvironment)
		}
		handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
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
					"admitting":            "true",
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
					http.Error(writer, "explicit stop header required", http.StatusConflict)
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
	trackedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inFlight.Add(1)
		lastActivityUnixNano.Store(time.Now().UnixNano())
		defer func() {
			lastActivityUnixNano.Store(time.Now().UnixNano())
			inFlight.Add(-1)
		}()
		handler.ServeHTTP(w, r)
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
					if inFlight.Load() > 0 {
						lastActivityUnixNano.Store(time.Now().UnixNano())
						continue
					}
					if hasPendingForget() {
						lastActivityUnixNano.Store(time.Now().UnixNano())
						continue
					}
					idleFor := time.Since(time.Unix(0, lastActivityUnixNano.Load()))
					if idleFor >= opts.idleTimeout {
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
	fmt.Fprintln(writer, "用法: ownward <mcp|mcp-http|codex-configure|codex-connect|create|update|read|evidence-read|check|search|navigate|rules|status|forget|backup|restore|maintain|rebuild|migrate|export-drafts|version> [选项]")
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
