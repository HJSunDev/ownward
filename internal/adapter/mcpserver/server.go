package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Server struct {
	service contract.ProductCapability
	server  *mcp.Server
}

var _ contract.AccessAdapter = (*Server)(nil)

type RulesInput struct{}

type RulesOutput struct {
	Rules string `json:"rules"`
}

type CreateInput struct {
	ClientOperationID string                    `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`
	OrganizationMode  string                    `json:"organization_mode,omitempty" jsonschema:"兼容保留的历史可选字段；当前写入统一执行瞬时确定性落盘并异步处理向量与语义组织"`
	Relations         []domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"明确说明以 qualifies 绑定原资料，selector 以唯一原文定位说明。"`
	Content           string                    `json:"content" jsonschema:"属于用户且可长期复用的完整信息"`
	Kind              string                    `json:"kind,omitempty" jsonschema:"兼容既有资产的可选字段；通常省略，不参与自主语义组织"`
	Contexts          []domain.Context          `json:"contexts,omitempty" jsonschema:"仅在信息含义或适用性依赖场景时提供"`
	Source            domain.Source             `json:"source,omitempty" jsonschema:"信息来源"`
}

type CreateOutput struct {
	Result contract.MutationResult `json:"result"`
}

type CreateBatchInput struct {
	ClientOperationID string        `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程批量写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`
	Items             []CreateInput `json:"items" jsonschema:"一到二十条彼此独立的完整信息"`
}

type CreateBatchOutput struct {
	Results []contract.MutationBatchResult `json:"results"`
}

type ReadInput struct {
	ID              string `json:"id" jsonschema:"稳定的信息标识"`
	IncludeOriginal bool   `json:"include_original,omitempty" jsonschema:"需要核对留存原件时设为 true；默认只提示原件版本，不重复返回原件全文"`
}

type ReadOutput = contract.InformationRead

type EvidenceReadInput struct {
	ID string `json:"id" jsonschema:"从检索结果取得的细粒度证据引用标识"`
}

type EvidenceReadOutput = contract.EvidenceRead

type CheckInput struct {
	Bases []string `json:"bases" jsonschema:"实际读取取得的依据引用，每批最多 64 项。"`
}
type CheckOutput struct {
	Results []contract.InformationCheck `json:"results"`
}

type EvidenceSearchInput struct {
	SourceID string `json:"source_id" jsonschema:"从信息检索结果取得的稳定来源标识"`
	Query    string `json:"query" jsonschema:"需要在该长信息内定位的当前证据目标"`
	Limit    int    `json:"limit,omitempty" jsonschema:"返回数量，一到八；默认三"`
}

type EvidenceSearchOutput struct {
	Evidence []domain.EvidenceReference `json:"evidence"`
}

type StatusInput struct {
	ID string `json:"id" jsonschema:"稳定的信息标识"`
}

type StatusOutput struct {
	Organization contract.OrganizationState `json:"organization"`
}

type UpdateInput struct {
	ClientOperationID string                     `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`
	OrganizationMode  string                     `json:"organization_mode,omitempty" jsonschema:"兼容保留的历史可选字段；当前写入统一执行瞬时确定性落盘并异步处理向量与语义组织"`
	Relations         *[]domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"完整明确关系列表；同资料附加说明以 qualifies 指向自身并提供 selector。"`
	ID                string                     `json:"id" jsonschema:"稳定的信息标识"`
	ExpectedRevision  uint64                     `json:"expected_revision" jsonschema:"调用方最后读取到的版本，用于避免覆盖并发更新"`
	KeepOriginal      bool                       `json:"keep_original,omitempty" jsonschema:"设为 true 时将更新前版本留存至原件表供追溯；默认 false"`
	Content           *string                    `json:"content,omitempty" jsonschema:"更新后的完整信息内容"`
	Kind              *string                    `json:"kind,omitempty" jsonschema:"兼容既有资产的可选字段；通常省略，不参与自主语义组织"`
	Contexts          *[]domain.Context          `json:"contexts,omitempty" jsonschema:"更新后的完整场景集合；空数组表示清除场景"`
	Source            *domain.Source             `json:"source,omitempty" jsonschema:"更新后的来源"`
}

type ForgetRequestInput struct {
	ID      string                  `json:"id" jsonschema:"调用方为本次遗忘提议指定的唯一操作标识"`
	Targets []contract.AssetVersion `json:"targets" jsonschema:"拟永久遗忘的整项资产身份与当前版本号，一到六十四项；局部修改须使用 ownward_update"`
}

type ForgetStatusInput struct {
	ID string `json:"id" jsonschema:"遗忘提议的操作标识"`
}

type ForgetReceiptOutput struct {
	Receipt contract.ForgetReceipt `json:"receipt"`
}

type UpdateOutput struct {
	Result contract.MutationResult `json:"result"`
}

type SearchInput struct {
	Query              string           `json:"query" jsonschema:"当前检索目标；复杂问题应随累计证据调整查询"`
	Contexts           []domain.Context `json:"contexts,omitempty" jsonschema:"当前目的要求满足的场景约束"`
	Limit              int              `json:"limit,omitempty" jsonschema:"返回数量，一到一百；默认十"`
	Cursor             string           `json:"cursor,omitempty" jsonschema:"上一页返回的 next_cursor 快照与排序模式绑定游标；若快照或向量模式已变化则报错，须从首包重新检索"`
	OrganizationOffset int              `json:"organization_offset,omitempty" jsonschema:"待组织资产枚举的偏移；结果附带查询相关的未组织资产，按确定性相关性排序，可用于分页"`
}

type PendingOrganizationAsset = contract.PendingOrganizationAsset
type PendingOrganization = contract.PendingOrganization
type SearchOutput = contract.SearchPage

type NavigateInput struct {
	StartIDs      []string `json:"start_ids" jsonschema:"检索取得的稳定资产标识；有 continuation 时将其单独放入数组接续导航，组织变化后从资产重新开始"`
	RelationTypes []string `json:"relation_types,omitempty" jsonschema:"可选的关系类型约束"`
	Depth         int      `json:"depth,omitempty" jsonschema:"导航深度，一到五；默认一"`
	Limit         int      `json:"limit,omitempty" jsonschema:"最多返回的关系数量；默认五十"`
}

type NavigateOutput struct {
	Result contract.NavigationResult `json:"result"`
}

type SemanticWorkInput struct {
	Lease    string   `json:"lease,omitempty" jsonschema:"延后组织工作先领取凭据，并提供唯一 asset_ids；旧工作省略"`
	Limit    int      `json:"limit,omitempty" jsonschema:"本次最多取得的语义工作数量，一到二十；默认一"`
	AssetIDs []string `json:"asset_ids,omitempty" jsonschema:"需要定向取得的资产标识，一到二十条；提供后忽略 limit"`
}

type SemanticWorkOutput struct {
	Work []semantics.Work `json:"work"`
}

type SemanticSubmitInput struct {
	Submission semantics.Submission `json:"submission" jsonschema:"对语义工作形成的候选判断"`
}

type SemanticSubmitOutput struct {
	Organization contract.OrganizationState `json:"organization"`
}

type SemanticSubmitBatchInput struct {
	Submissions []semantics.Submission `json:"submissions" jsonschema:"同一批有界语义工作对应的候选判断；一到二十条"`
}

type SemanticSubmitBatchOutput struct {
	Results []contract.SemanticSubmissionResult `json:"results"`
}

const (
	DescRules               = "只读获取 Ownward 当前协作规则（ownward.product-rules/v5），说明信息沉淀范围、单轮可核验直取与多步主动探索规范、跨来源 qualifies 更正核验、按需语义组织及不可逆遗忘提议流程。首次接入或不确定操作边界时调用。"
	DescStatus              = "按稳定信息标识只读查询当前派生组织与本地向量处理状态（pending、ready、uncertain 或 not_enabled）及建议接续动作（如 ownward_semantic_jobs），用于核对长信息语义抽取与向量索引是否已完成，全程零数据库写入。"
	DescCheck               = "在跨轮次接续或重新引用旧材料前，批量只读核对此前从 ownward_read、ownward_evidence_read 或 ownward_search（usable_directly=true）取得的 basis 是否仍然当前有效；变化须重读来源与更正说明。"
	DescCreate              = "创建属于用户且可长期复用的完整信息并立即确定性落盘（词法检索 0ms 立即可查，向量与语义组织异步接续）。附加更正说明时用 explicit_relations(qualifies)；需要跨进程重试幂等时传入唯一 client_operation_id。"
	DescCreateBatch         = "一次确定性提交一到二十条彼此独立的长期信息并立即完成词法倒排落盘（0ms 词法立即可查，本地向量与长文语义组织在后台或按需接续）。每条结果在回执中独立返回，调用方须检查并处理单条失败项；跨进程重试幂等可传入顶层 client_operation_id。"
	DescRead                = "按稳定标识只读获取当前权威信息全文、关联更正说明（clarifications）及可经 ownward_check 复核的 basis；original 字段提示是否存在留存历史原件，设 include_original=true 可一并读取历史原件全文与来源证据。"
	DescSearch              = "混合词法、本地向量与关系图只读检索相关信息（整包严格受 48000 字符上限约束，incomplete=true 时传 cursor=next_cursor 续页）。仅 usable_directly=true 的短小无外部更正命中可单轮直接作为原文依据使用；usable_directly=false 须进步读取核验。"
	DescNavigate            = "从已知稳定资产标识出发沿显式与有据语义关系只读遍历关联节点与证据边（全路径零 SQLite 写入）；incomplete=true 时将返回的无状态签名游标 nav3: continuation 单独放入 start_ids 接续翻页，库纪元变化失效后请从原资产重新导航。"
	DescEvidenceSearch      = "在已命中的单条长信息内部，按当前具体问题只读定位最相关的原文区间证据引用（每次返回一到八条细粒度引用，不拆分子资产、全程零数据库写入）。返回的证据标识仅作区间定位线索，实际采信内容前须调用 ownward_evidence_read 读取原文并核对更正说明。"
	DescEvidenceRead        = "按证据引用标识只读读取经哈希与区间校验的长信息原文片段、前置上下文、关联更正说明及区间 basis；original 字段提示留存原件版本，需核对历史原件全文时用 source_id 调用 ownward_read(include_original=true)。"
	DescSemanticJobs        = "供可选语义执行器管理长资料组织待办租约：支持 claim 按序或定向领取唯一 300 秒执行凭据、renew 活跃续期、release 主动释放及 wait 有界等待新待办；执行凭据仅协调并发组织归属与幂等重放，绝不授予删除或额外控制权限。"
	DescSemanticWork        = "以独立语义组织角色取得待分析的目标资产全文与有界候选上下文（已有有效工作快照且候选未变时走免写锁快路径，缺快照时幂等准备落盘；同时支持持执行租约调用与未领取按需调用）。分析仅能依据所给原文，外部补充引用须在 input_assets 携带读取 basis。"
	DescSemanticSubmit      = "提交单条带能力来源、原文证据与不确定性的语义分析候选（支持持执行凭据或未领取按需提交）。内核严格复核资产修订、来源更正纪元（source_epoch）与证据锚点后决定发布；能可靠概括资产但无可靠跨资产关系时，须提交 complete 与空关系数组。"
	DescSemanticSubmitBatch = "一次提交一到二十条语义分析候选以降低批量沉淀与恢复开销。每条提交均由内核独立复核修订号、来源更正纪元（source_epoch）与证据锚点并返回状态；单条失败不阻断有效项，调用方仅针对失败项修正重提，无可靠跨资产关系时提交 complete 与空关系。"
	DescUpdate              = "按稳定标识与 expected_revision 条件更新既有信息（保留稳定 ID，防止覆盖并发修改；设 keep_original=true 可留存更新前原件）。局部纠错或内容修订一律使用本工具，不要误用遗忘提议；支持可选 client_operation_id。"
	DescForgetRequest       = "登记一到六十四项整条资产的永久遗忘提议（纯提议零删除权，局部改写须用 ownward_update）。首次或未决提议返回服务端权威原文预览与终端指令，仅人类在真实终端运行 ownward forget --approve 输入核验码后才执行擦除。"
	DescForgetStatus        = "按遗忘提议操作标识只读查询服务端真实进展与回执状态（awaiting_owner_confirmation 待终端确认、declined 已拒绝、stopping/cleaning 后台擦除中、completed 已彻底擦除），全程零数据库写入。"
)

func New(service contract.ProductCapability, version string) *Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "ownward", Version: version},
		&mcp.ServerOptions{Instructions: service.Rules(context.Background()), Capabilities: &mcp.ServerCapabilities{}},
	)
	value := &Server{service: service, server: server}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_forget_request",
		Description: DescForgetRequest,
		Annotations: ClosedWorldAnnotations(false, false, true),
	}, value.forgetRequest)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_forget_status",
		Description: DescForgetStatus,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.forgetStatus)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_check",
		Description: DescCheck,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.check)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_rules",
		Description: DescRules,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.rules)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_create",
		Description: DescCreate,
		Annotations: ClosedWorldAnnotations(false, false, false),
	}, value.create)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_create_batch",
		Description: DescCreateBatch,
		Annotations: ClosedWorldAnnotations(false, false, false),
	}, value.createBatch)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_read",
		Description: DescRead,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.read)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_evidence_search",
		Description: DescEvidenceSearch,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.evidenceSearch)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_evidence_read",
		Description: DescEvidenceRead,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.evidenceRead)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_status",
		Description: DescStatus,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.status)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_update",
		Description: DescUpdate,
		Annotations: ClosedWorldAnnotations(false, true, false),
	}, value.update)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_search",
		Description: DescSearch,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.search)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_navigate",
		Description: DescNavigate,
		Annotations: ClosedWorldAnnotations(true, false, true),
	}, value.navigate)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_work",
		Description: DescSemanticWork,
		Annotations: ClosedWorldAnnotations(false, false, true),
	}, value.semanticWork)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_submit",
		Description: DescSemanticSubmit,
		Annotations: ClosedWorldAnnotations(false, false, true),
		InputSchema: semanticInputSchema[SemanticSubmitInput](),
	}, value.semanticSubmit)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_submit_batch",
		Description: DescSemanticSubmitBatch,
		Annotations: ClosedWorldAnnotations(false, false, true),
		InputSchema: semanticInputSchema[SemanticSubmitBatchInput](),
	}, value.semanticSubmitBatch)
	return value
}

func semanticInputSchema[T any]() *jsonschema.Schema {
	var organizationSchema jsonschema.Schema
	if err := json.Unmarshal(semantics.OrganizationOutputSchema(), &organizationSchema); err != nil {
		panic(err)
	}
	relationSchema, err := jsonschema.For[semantics.Relation](nil)
	if err != nil {
		panic(err)
	}
	relationSchema.Properties["type"].Enum = stringEnum(semantics.AllowedRelationTypes())
	relationSchema.Properties["direction"].Enum = stringEnum(semantics.AllowedRelationDirections())
	relationSchema.Required = appendRequired(relationSchema.Required, "evidence", "direction")
	endpointSchema, err := jsonschema.For[semantics.GraphEndpoint](nil)
	if err != nil {
		panic(err)
	}
	endpointSchema.Properties["selector"] = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{endpointSchema.Properties["selector"], {Type: "null"}}}
	unitSchema, err := jsonschema.For[semantics.SemanticUnit](nil)
	if err != nil {
		panic(err)
	}
	unitSchema.Properties["selector"] = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{unitSchema.Properties["selector"], {Type: "null"}}}
	mentionSchema, err := jsonschema.For[semantics.Mention](nil)
	if err != nil {
		panic(err)
	}
	mentionSchema.Properties["selector"] = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{mentionSchema.Properties["selector"], {Type: "null"}}}
	unitSchema.Properties["mentions"].Items = mentionSchema
	schema, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[semantics.Organization]():  &organizationSchema,
		reflect.TypeFor[semantics.Relation]():      relationSchema,
		reflect.TypeFor[semantics.GraphEndpoint](): endpointSchema,
		reflect.TypeFor[semantics.SemanticUnit]():  unitSchema,
		reflect.TypeFor[semantics.Mention]():       mentionSchema,
	}})
	if err != nil {
		panic(err)
	}
	return schema
}

func appendRequired(required []string, names ...string) []string {
	present := make(map[string]struct{}, len(required)+len(names))
	for _, name := range required {
		present[name] = struct{}{}
	}
	for _, name := range names {
		if _, exists := present[name]; exists {
			continue
		}
		required = append(required, name)
		present[name] = struct{}{}
	}
	return required
}

func stringEnum(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = value
	}
	return result
}

func ClosedWorldAnnotations(readOnly, destructive, idempotent bool) *mcp.ToolAnnotations {
	openWorld := false
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    readOnly,
		DestructiveHint: &destructive,
		IdempotentHint:  idempotent,
		OpenWorldHint:   &openWorld,
	}
}

func (s *Server) MCP() *mcp.Server {
	return s.server
}

func (s *Server) Run(ctx context.Context, transport mcp.Transport) error {
	return s.server.Run(ctx, transport)
}

func (s *Server) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return s.server
	}, &mcp.StreamableHTTPOptions{JSONResponse: true})
}

func (s *Server) rules(ctx context.Context, _ *mcp.CallToolRequest, _ RulesInput) (*mcp.CallToolResult, RulesOutput, error) {
	return nil, RulesOutput{Rules: s.service.Rules(ctx)}, nil
}

func (s *Server) create(ctx context.Context, _ *mcp.CallToolRequest, input CreateInput) (*mcp.CallToolResult, CreateOutput, error) {
	value, err := coreCreateInput(input)
	if err != nil {
		return nil, CreateOutput{}, err
	}
	result, err := s.service.Create(ctx, value)
	if err != nil {
		return nil, CreateOutput{}, err
	}
	return nil, CreateOutput{Result: result}, nil
}

func (s *Server) createBatch(ctx context.Context, _ *mcp.CallToolRequest, input CreateBatchInput) (*mcp.CallToolResult, CreateBatchOutput, error) {
	items := make([]contract.CreateInput, len(input.Items))
	for index, item := range input.Items {
		value, err := coreCreateInput(item)
		if err != nil {
			return nil, CreateBatchOutput{}, err
		}
		items[index] = value
	}
	if input.ClientOperationID != "" {
		if op, ok := contract.Operation(ctx); ok && op.ID != "" && op.ID != input.ClientOperationID {
			return nil, CreateBatchOutput{}, fmt.Errorf("client_operation_id 与传输操作身份不一致")
		} else if !ok || op.ID == "" {
			op.ID = input.ClientOperationID
			ctx = contract.WithOperation(ctx, op)
		}
	}
	results, err := s.service.CreateBatch(ctx, items)
	if err != nil {
		return nil, CreateBatchOutput{}, err
	}
	return nil, CreateBatchOutput{Results: results}, nil
}

func coreCreateInput(input CreateInput) (contract.CreateInput, error) {
	kind := domain.KindGeneral
	if input.Kind != "" {
		parsed, err := domain.ParseKind(input.Kind)
		if err != nil {
			return contract.CreateInput{}, err
		}
		kind = parsed
	}
	return contract.CreateInput{ClientOperationID: input.ClientOperationID, OrganizationMode: input.OrganizationMode, Kind: kind, Content: input.Content, Contexts: input.Contexts, Relations: input.Relations, Source: input.Source}, nil
}

func (s *Server) read(ctx context.Context, _ *mcp.CallToolRequest, input ReadInput) (*mcp.CallToolResult, ReadOutput, error) {
	value, err := s.service.ReadInformation(ctx, input.ID, contract.ReadOptions{IncludeOriginal: input.IncludeOriginal})
	if err != nil {
		return nil, ReadOutput{}, err
	}
	return nil, value, nil
}

func (s *Server) evidenceRead(ctx context.Context, _ *mcp.CallToolRequest, input EvidenceReadInput) (*mcp.CallToolResult, EvidenceReadOutput, error) {
	value, err := s.service.ReadEvidenceWithBasis(ctx, input.ID)
	if err != nil {
		return nil, EvidenceReadOutput{}, err
	}
	return nil, value, nil
}

func (s *Server) check(ctx context.Context, _ *mcp.CallToolRequest, input CheckInput) (*mcp.CallToolResult, CheckOutput, error) {
	results, err := s.service.CheckInformation(ctx, input.Bases)
	return nil, CheckOutput{Results: results}, err
}

func (s *Server) evidenceSearch(ctx context.Context, _ *mcp.CallToolRequest, input EvidenceSearchInput) (*mcp.CallToolResult, EvidenceSearchOutput, error) {
	limit := input.Limit
	if limit == 0 {
		limit = 3
	}
	values, err := s.service.SearchEvidence(ctx, contract.EvidenceSearchInput{SourceID: input.SourceID, Query: input.Query, Limit: limit})
	if err != nil {
		return nil, EvidenceSearchOutput{}, err
	}
	return nil, EvidenceSearchOutput{Evidence: values}, nil
}

func (s *Server) status(ctx context.Context, _ *mcp.CallToolRequest, input StatusInput) (*mcp.CallToolResult, StatusOutput, error) {
	if contextual, ok := s.service.(interface {
		OrganizationFor(context.Context, string) (contract.OrganizationState, error)
	}); ok {
		state, err := contextual.OrganizationFor(ctx, input.ID)
		return nil, StatusOutput{Organization: state}, err
	}
	value, err := s.service.Organization(input.ID)
	if err != nil {
		return nil, StatusOutput{}, err
	}
	return nil, StatusOutput{Organization: value}, nil
}

func (s *Server) update(ctx context.Context, _ *mcp.CallToolRequest, input UpdateInput) (*mcp.CallToolResult, UpdateOutput, error) {
	update := contract.UpdateInput{
		ClientOperationID: input.ClientOperationID,
		OrganizationMode:  input.OrganizationMode,
		Relations:         input.Relations,
		ID:                input.ID,
		ExpectedRevision:  input.ExpectedRevision,
		KeepOriginal:      input.KeepOriginal,
		Content:           input.Content,
		Contexts:          input.Contexts,
		Source:            input.Source,
	}
	if input.Kind != nil {
		kind, err := domain.ParseKind(*input.Kind)
		if err != nil {
			return nil, UpdateOutput{}, err
		}
		update.Kind = &kind
	}
	result, err := s.service.Update(ctx, update)
	if err != nil {
		return nil, UpdateOutput{}, err
	}
	return nil, UpdateOutput{Result: result}, nil
}

func (s *Server) forgetRequest(ctx context.Context, _ *mcp.CallToolRequest, input ForgetRequestInput) (*mcp.CallToolResult, ForgetReceiptOutput, error) {
	fc, ok := s.service.(contract.ForgetControl)
	if !ok {
		return nil, ForgetReceiptOutput{}, fmt.Errorf("当前服务未启用遗忘提议接口")
	}
	rec, err := fc.ProposeForget(ctx, contract.ForgetRequest{ID: input.ID, Targets: input.Targets})
	if err != nil {
		return nil, ForgetReceiptOutput{}, err
	}
	return nil, ForgetReceiptOutput{Receipt: rec}, nil
}

func (s *Server) forgetStatus(ctx context.Context, _ *mcp.CallToolRequest, input ForgetStatusInput) (*mcp.CallToolResult, ForgetReceiptOutput, error) {
	fc, ok := s.service.(contract.ForgetControl)
	if !ok {
		return nil, ForgetReceiptOutput{}, fmt.Errorf("当前服务未启用遗忘状态查询接口")
	}
	rec, err := fc.ForgetStatus(ctx, input.ID)
	if err != nil {
		return nil, ForgetReceiptOutput{}, err
	}
	return nil, ForgetReceiptOutput{Receipt: rec}, nil
}

func (s *Server) search(ctx context.Context, _ *mcp.CallToolRequest, input SearchInput) (*mcp.CallToolResult, SearchOutput, error) {
	in := contract.SearchInput{
		Query:              input.Query,
		Contexts:           input.Contexts,
		Limit:              input.Limit,
		Cursor:             input.Cursor,
		OrganizationOffset: input.OrganizationOffset,
	}
	if paged, ok := s.service.(contract.SearchPageCapability); ok {
		page, err := paged.SearchPage(ctx, in)
		if err != nil {
			return nil, SearchOutput{}, err
		}
		return nil, page, nil
	}
	values, err := s.service.Search(ctx, in)
	if err != nil {
		return nil, SearchOutput{}, err
	}
	return nil, SearchOutput{Results: values}, nil
}

func (s *Server) navigate(ctx context.Context, _ *mcp.CallToolRequest, input NavigateInput) (*mcp.CallToolResult, NavigateOutput, error) {
	result, err := s.service.Navigate(ctx, input.StartIDs, input.RelationTypes, input.Depth, input.Limit)
	if err != nil {
		return nil, NavigateOutput{}, err
	}
	return nil, NavigateOutput{Result: result}, nil
}

func (s *Server) semanticWork(ctx context.Context, _ *mcp.CallToolRequest, input SemanticWorkInput) (*mcp.CallToolResult, SemanticWorkOutput, error) {
	if input.Lease != "" {
		return nil, SemanticWorkOutput{}, fmt.Errorf("该入口不支持延后组织协议")
	}
	var work []semantics.Work
	var err error
	if len(input.AssetIDs) > 0 {
		work, err = s.service.SemanticWorkFor(ctx, input.AssetIDs)
	} else {
		work, err = s.service.SemanticWork(ctx, input.Limit)
	}
	if err != nil {
		return nil, SemanticWorkOutput{}, err
	}
	return nil, SemanticWorkOutput{Work: work}, nil
}

func (s *Server) semanticSubmit(ctx context.Context, _ *mcp.CallToolRequest, input SemanticSubmitInput) (*mcp.CallToolResult, SemanticSubmitOutput, error) {
	state, err := s.service.SubmitSemantic(ctx, input.Submission)
	if err != nil {
		return nil, SemanticSubmitOutput{}, err
	}
	return nil, SemanticSubmitOutput{Organization: state}, nil
}

func (s *Server) semanticSubmitBatch(ctx context.Context, _ *mcp.CallToolRequest, input SemanticSubmitBatchInput) (*mcp.CallToolResult, SemanticSubmitBatchOutput, error) {
	results, err := s.service.SubmitSemanticBatch(ctx, input.Submissions)
	if err != nil {
		return nil, SemanticSubmitBatchOutput{}, err
	}
	return nil, SemanticSubmitBatchOutput{Results: results}, nil
}
