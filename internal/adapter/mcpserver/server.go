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
	OrganizationMode string                    `json:"organization_mode,omitempty" jsonschema:"协商支持 deferred-v1 的宿主可延后组织准备；省略保持原行为"`
	Relations        []domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"明确说明以 qualifies 绑定原资料，selector 以唯一原文定位说明。"`
	Content          string                    `json:"content" jsonschema:"属于用户且可长期复用的完整信息"`
	Kind             string                    `json:"kind,omitempty" jsonschema:"兼容既有资产的可选字段；通常省略，不参与自主语义组织"`
	Contexts         []domain.Context          `json:"contexts,omitempty" jsonschema:"仅在信息含义或适用性依赖场景时提供"`
	Source           domain.Source             `json:"source,omitempty" jsonschema:"信息来源"`
}

type CreateOutput struct {
	Result contract.MutationResult `json:"result"`
}

type CreateBatchInput struct {
	Items []CreateInput `json:"items" jsonschema:"一到二十条彼此独立的完整信息"`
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
	OrganizationMode string                     `json:"organization_mode,omitempty" jsonschema:"协商支持 deferred-v1 的宿主可延后组织准备；省略保持原行为"`
	Relations        *[]domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"完整明确关系列表；同资料附加说明以 qualifies 指向自身并提供 selector。"`
	ID               string                     `json:"id" jsonschema:"稳定的信息标识"`
	ExpectedRevision uint64                     `json:"expected_revision" jsonschema:"调用方最后读取到的版本，用于避免覆盖并发更新"`
	KeepOriginal     bool                       `json:"keep_original,omitempty" jsonschema:"设为 true 时将更新前版本留存至原件表供追溯；默认 false"`
	Content          *string                    `json:"content,omitempty" jsonschema:"更新后的完整信息内容"`
	Kind             *string                    `json:"kind,omitempty" jsonschema:"兼容既有资产的可选字段；通常省略，不参与自主语义组织"`
	Contexts         *[]domain.Context          `json:"contexts,omitempty" jsonschema:"更新后的完整场景集合；空数组表示清除场景"`
	Source           *domain.Source             `json:"source,omitempty" jsonschema:"更新后的来源"`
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
	OrganizationOffset int              `json:"organization_offset,omitempty" jsonschema:"待组织资产枚举的偏移；结果附带查询相关的未组织资产，按确定性相关性排序，可用于分页"`
}

type PendingOrganizationAsset struct {
	ID             string `json:"id"`
	Kind           string `json:"kind,omitempty"`
	Revision       uint64 `json:"revision"`
	Excerpt        string `json:"excerpt,omitempty"`
	Status         string `json:"status"`
	RequiredAction string `json:"required_action"`
}

type PendingOrganization struct {
	Total  int                        `json:"total"`
	Assets []PendingOrganizationAsset `json:"assets"`
}

type SearchOutput struct {
	Results             []contract.SearchResult `json:"results"`
	PendingOrganization *PendingOrganization    `json:"pending_organization,omitempty"`
}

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

func New(service contract.ProductCapability, version string) *Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "ownward", Version: version},
		&mcp.ServerOptions{Instructions: service.Rules(context.Background()), Capabilities: &mcp.ServerCapabilities{}},
	)
	value := &Server{service: service, server: server}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_forget_request",
		Description: "登记整项资产永久遗忘提议（不执行任何删除，局部改写须用 ownward_update）。返回服务端权威原文预览与终端确认指引；仅人类在真实终端运行 ownward forget --approve 输入核验码后才会执行擦除。",
		Annotations: closedWorldAnnotations(false, false, true),
	}, value.forgetRequest)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_forget_status",
		Description: "按遗忘操作标识只读查询当前状态（awaiting_owner_confirmation、declined、cleaning 或 completed）。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.forgetStatus)
	mcp.AddTool(server, &mcp.Tool{Name: "ownward_check", Description: "重新使用旧材料前批量核对实际取得的 basis。变化则重新读取来源及相关说明；未变仅证明来源状态，不能证明当前适用性或信息完整。", Annotations: closedWorldAnnotations(true, false, true)}, value.check)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_rules",
		Description: "读取 Ownward 的信息范围、使用、维护和主动补充规则。首次使用或不确定是否应保存、如何检索时调用。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.rules)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_create",
		Description: "创建属于用户且可长期复用的信息。体系负责组织结构，调用方不得为了保存信息而自行设计目录或关系图；保存成功后可继续其他工作；organization.required_action 由宿主在可用工作时机接续。",
		Annotations: closedWorldAnnotations(false, false, false),
	}, value.create)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_create_batch",
		Description: "一次创建一批彼此独立的信息，复用同一向量处理批次以降低批量沉淀成本。每条结果独立返回，失败项不得被静默忽略。",
		Annotations: closedWorldAnnotations(false, false, false),
	}, value.createBatch)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_read",
		Description: "按稳定标识读取当前信息；original 提示留存原件，include_original 可按需取得原件正文与来源。basis 仅代表当前信息，原件是历史证据。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.read)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_evidence_search",
		Description: "在已经命中的一项长信息内按当前问题即时定位可追溯原文区间；不创建子资产或持久化分段。返回引用须用 ownward_evidence_read 读取。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.evidenceSearch)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_evidence_read",
		Description: "按证据引用读取当前原文区间，来源、版本、区间及内容均经校验。original 提示留存原件；核对原件时用 source_id 调 ownward_read 并设 include_original=true。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.evidenceRead)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_status",
		Description: "读取一项信息当前的组织状态，判断语义或向量处理是否仍待完成、已完成或明确不确定。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.status)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_update",
		Description: "更新现有个人信息并保留稳定标识；必须提供最后读取到的版本，避免覆盖并发变化；保存成功后可继续其他工作；organization.required_action 由宿主在可用工作时机接续。",
		Annotations: closedWorldAnnotations(false, true, false),
	}, value.update)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_search",
		Description: "检索与当前目的相关的低成本线索。简单检索可以一次完成；复杂检索应依据累计证据继续调整查询或沿关系扩展，再按需读取完整内容。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.search)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_navigate",
		Description: "从已有信息沿有据关系取得原文入口与条件；未穷尽时将 continuation 作为唯一导航起点接续。来源变化时从资产重新开始。",
		Annotations: closedWorldAnnotations(true, false, true),
	}, value.navigate)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_work",
		Description: "以独立的语义能力角色取得待理解的有界工作。只分析工作中的资产和各自候选上下文，不使用当前任务意图，也不直接修改资产或关系图；关系涉及本项资产；引用工作候选之外另行读取的补充资料时，用 input_assets 一并携带身份、版本与读取取得的 basis。",
		Annotations: closedWorldAnnotations(false, false, true),
	}, value.semanticWork)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_submit",
		Description: "提交带能力来源、依据、置信度和不确定性的语义候选。Ownward 内核校验工作版本、证据与结构后决定如何进入派生组织状态；能可靠概括资产但没有可靠关系时提交 complete 和空关系，只有无法可靠理解资产基本含义时才提交 uncertain。",
		Annotations: closedWorldAnnotations(false, false, true),
		InputSchema: semanticInputSchema[SemanticSubmitInput](),
	}, value.semanticSubmit)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ownward_semantic_submit_batch",
		Description: "一次提交一批彼此独立的语义候选，减少批量沉淀和重建中的交互成本。每条结果独立校验并返回；失败项不会阻断有效项，调用方必须仅纠正并重试失败项，不得静默忽略。没有可靠关系不代表资产含义不确定，应提交 complete 和空关系。",
		Annotations: closedWorldAnnotations(false, false, true),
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

func closedWorldAnnotations(readOnly, destructive, idempotent bool) *mcp.ToolAnnotations {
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
	return contract.CreateInput{OrganizationMode: input.OrganizationMode, Kind: kind, Content: input.Content, Contexts: input.Contexts, Relations: input.Relations, Source: input.Source}, nil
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
		OrganizationMode: input.OrganizationMode,
		Relations:        input.Relations,
		ID:               input.ID,
		ExpectedRevision: input.ExpectedRevision,
		KeepOriginal:     input.KeepOriginal,
		Content:          input.Content,
		Contexts:         input.Contexts,
		Source:           input.Source,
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
	values, err := s.service.Search(ctx, contract.SearchInput{Query: input.Query, Contexts: input.Contexts, Limit: input.Limit})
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
