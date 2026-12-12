package mcpserver

import (
	"encoding/json"
	"reflect"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type RulesInput struct{}

type RulesOutput struct {
	Version string `json:"version"`
	Rules   string `json:"rules"`
}

type CreateInput struct {
	ClientOperationID string `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`

	Relations []domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"明确说明以 qualifies 绑定原资料，selector 以唯一原文定位说明。"`
	Content   string                    `json:"content" jsonschema:"属于用户且可长期复用的完整信息"`

	Contexts []domain.Context `json:"contexts,omitempty" jsonschema:"仅在信息含义或适用性依赖场景时提供"`
	Source   domain.Source    `json:"source,omitempty" jsonschema:"信息来源"`
}

type CreateOutput = contract.MutationResult

type CreateBatchInput struct {
	ClientOperationID string        `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程批量写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`
	Items             []CreateInput `json:"items" jsonschema:"一到二十条彼此独立的完整信息"`
}

type CreateBatchOutput struct {
	Results []contract.MutationBatchResult `json:"results"`
}

type ReadInput = contract.ReadInput
type ReadOutput = contract.InformationRead
type EvidenceReadInput = contract.EvidenceReadInput
type EvidenceReadOutput = contract.EvidenceReadPage

type CheckInput struct {
	Bases []string `json:"bases" jsonschema:"实际读取取得的依据引用，每批最多 64 项。"`
}

type CheckOutput = contract.CheckResult

type EvidenceSearchInput = contract.EvidenceSearchInput
type EvidenceSearchOutput = contract.EvidenceSearchPage

type UpdateInput struct {
	Patches           []contract.TextPatch `json:"patches,omitempty" jsonschema:"按唯一原文或字符区间替换 1 至 16 处；与 content 互斥"`
	ClientOperationID string               `json:"client_operation_id,omitempty" jsonschema:"可选显式跨进程写幂等标识；重发同一标识与相同参数将精确重放原回执，同键异参将被拒绝"`

	Relations        *[]domain.ExplicitRelation `json:"explicit_relations,omitempty" jsonschema:"完整明确关系列表；同资料附加说明以 qualifies 指向自身并提供 selector。"`
	ID               string                     `json:"id" jsonschema:"稳定的信息标识"`
	ExpectedRevision uint64                     `json:"expected_revision" jsonschema:"调用方最后读取到的版本，用于避免覆盖并发更新"`
	KeepOriginal     bool                       `json:"keep_original,omitempty" jsonschema:"设为 true 时将更新前版本留存至原件表供追溯；默认 false"`
	Content          *string                    `json:"content,omitempty" jsonschema:"更新后的完整信息内容"`

	Contexts *[]domain.Context `json:"contexts,omitempty" jsonschema:"更新后的完整场景集合；空数组表示清除场景"`
	Source   *domain.Source    `json:"source,omitempty" jsonschema:"更新后的来源"`
}

type UpdateOutput = contract.MutationResult

type CurateInput = contract.CurateRequest
type CurateOutput = contract.CurateResult

type PurgeInput = contract.PurgeRequest
type PurgeOutput = contract.PurgeReceipt

type SearchInput struct {
	Scope                    string           `json:"scope,omitempty" jsonschema:"active（默认）、archived 或 all"`
	DisableRelationExpansion bool             `json:"disable_relation_expansion,omitempty" jsonschema:"关闭本次一跳关系扩展"`
	Query                    string           `json:"query" jsonschema:"当前检索目标；复杂问题应随累计证据调整查询"`
	Contexts                 []domain.Context `json:"contexts,omitempty" jsonschema:"当前目的要求满足的场景约束"`
	Limit                    int              `json:"limit,omitempty" jsonschema:"返回数量，一到一百；默认十"`
	Cursor                   string           `json:"cursor,omitempty" jsonschema:"上一页返回的 next_cursor 快照与排序模式绑定游标；若快照或向量模式已变化则报错，须从首包重新检索"`
}

type SearchOutput = contract.SearchPage

type NavigateInput struct {
	IDs           []string `json:"ids,omitempty" jsonschema:"首包一至十六个来源标识；接续按 resume_requires 沿用原列表"`
	RelationTypes []string `json:"relation_types,omitempty" jsonschema:"按关系类型过滤"`
	Continuation  string   `json:"continuation,omitempty" jsonschema:"按原查询接续边或边内证据"`
	Depth         int      `json:"depth,omitempty" jsonschema:"一或二跳"`
	Limit         int      `json:"limit,omitempty" jsonschema:"每页最多一百条关系"`
}
type NavigateOutput = contract.NavigationResult

type SemanticWorkInput struct {
	PassageOffset int      `json:"passage_offset,omitempty" jsonschema:"目标正文的下一段编号，从零开始"`
	Lease         string   `json:"lease,omitempty" jsonschema:"延后组织工作先领取凭据，并提供唯一 asset_ids；旧工作省略"`
	Limit         int      `json:"limit,omitempty" jsonschema:"本次最多取得的语义工作数量，一到二十；默认一"`
	AssetIDs      []string `json:"asset_ids,omitempty" jsonschema:"需要定向取得的资产标识，一到二十条；提供后忽略 limit"`
}

type SemanticWorkOutput struct {
	RemainingAssetIDs []string         `json:"remaining_asset_ids,omitempty"`
	Work              []semantics.Work `json:"work"`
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
	DescRules               = "只读获取 Ownward 当前协作规则，说明长期信息沉淀范围、单轮可核验直取与多步探索规范、跨来源 qualifies 更正核验、可逆动态整理（ownward_curate）及物理彻底擦除（ownward_purge）分工。首次接入或不确定操作边界时调用。"
	DescCheck               = "跨轮重用资料前，提交一至六十四个 bases 核对现行依据。results 按原输入 index 逐项给出 unchanged、changed、unavailable 或 unverifiable，额外更正位于 details；需要时按 source_id 重新读取并核验。归档、擦除或无法验证的旧依据不能继续支撑行动。"
	DescCreate              = "保存一条可长期复用的完整原文。仅在含义或适用范围依赖场景时提供 contexts，已知关系用 explicit_relations 表达，如 supports 表示本条资料支持目标。回执返回稳定 id、revision、组织状态及适用的 basis；可按 id 取回完整资料。重试同一操作时，沿用原 client_operation_id 和参数。"
	DescCreateBatch         = "一次保存一至二十条资料。每项传自己的 content、语境、明确关系与来源，结果按输入次序返回 result 或 error。成功项以 id 和 revision 定位；按各项基准核验更正与依据。需要重放时使用原 client_operation_id 和相同整批参数，已提交的成功项不会再次创建。"
	DescRead                = "读取指定来源的元数据、更正与有界原文。max_runes 默认为 32000，传 0 可只核对元数据。未覆盖的更正须按引用或来源补读并核对修订。用 continuation 接续同次读取并逐页核对 id、revision 与实收区间；来源变化须重新定位。version_target=original 读取留存原件，include_archived 允许读取归档资料。"
	DescSearch              = "检索稳定资产标识、词项、同义内容、对象和一跳关系。用 contexts 声明本次场景条件，scope 选择 active、archived 或 all。归档范围或指定场景时可传空查询作键集浏览。只有 usable_directly=true 的结果可携依据直接使用；需翻页时沿用原查询及 next_cursor。"
	DescNavigate            = "从一至十六个活跃来源的 ids 出发，按 relation_types 与深度查相关边和精简节点。先核对关系含义及证据。普通边整条返回，超出单包时用 part 标识分段，直到 complete=true 再合并使用；按 continuation 接续，只有 resume_requires 提示的原列表需重传。"
	DescEvidenceSearch      = "在指定的活跃 source_id 内，按完整 query 查找可回读的原文依据。长查询的语义、对象和尾部限定均参与判断。先读候选验证，incomplete=true 表示仍有未查范围；只有任务仍缺依据时才用同一查询、有效 limit 和 cursor 继续。换词、改版或访问条件失效时从首包重新定位。"
	DescEvidenceRead        = "用 id 或一至十六个 ids 读取已定位的原文，context_runes 可扩读相邻字符。逐项核对来源、修订、实际区间、更正与 basis；单条失效见该项 error。更正过长时改用正窗口 ownward_read 和 continuation，逐页比对修订和实收范围。omitted_ids 列出本包未展开的项。"
	DescSemanticJobs        = "供可选语义执行器管理长资料组织待办租约：支持 claim 按序或定向领取唯一 300 秒执行凭据、renew 活跃续期、release 主动释放及 wait 有界等待新待办；执行凭据仅协调并发组织归属与幂等重放，绝不授予删除或额外控制权限。"
	DescSemanticWork        = "以独立语义组织角色取得待分析的目标资产全文与有界候选上下文（已有有效工作快照且候选未变时走免写锁快路径，缺快照时幂等准备落盘；同时支持持执行租约调用与未领取按需调用）。分析仅能依据所给原文，外部补充引用须在 input_assets 携带读取 basis。"
	DescSemanticSubmit      = "提交单条带能力来源、原文证据与不确定性的语义分析候选（支持持执行凭据或未领取按需提交）。内核严格复核资产修订、来源更正纪元（source_epoch）与证据锚点后决定发布；能可靠概括资产但无可靠跨资产关系时，须提交 complete 与空关系数组。"
	DescSemanticSubmitBatch = "一次提交一到二十条语义分析候选以降低批量沉淀与恢复开销。每条提交均由内核独立复核修订号、来源更正纪元（source_epoch）与证据锚点并返回状态；单条失败不阻断有效项，调用方仅针对失败项修正重提，无可靠跨资产关系时提交 complete 与空关系。"
	DescUpdate              = "按 id 和 expected_revision 修订当前资料。整篇替换传 content；原位修订传一至十六个 patches，以唯一 selector 或字符区间定位。只改语境、来源或关系时省略两者。需要留存更新前原件时设置 keep_original；范围歧义、重叠或版本冲突时先回读原文再重试。"
	DescCurate              = "可逆整理一至六十四条资料，保留原文和历史。quiet 减少泛查和关系扩展干扰，精准命中或匹配已声明主题时正常召回。normal 恢复常规检索。remove 移入归档。restore 逐条恢复时在 targets 各项填 id、expected_revision 和 expected_archive_op，整批恢复时只指定顶层 archive_op，省略 targets。"
	DescPurge               = "在用户明确要求物理彻底抹除时直接立起擦除屏障并执行零模型物理清零（action=execute 支持整项 asset、仅清历史原件与旧载荷 history、或唯一锚点局部脱敏 span_redact；action=status 按 operation_id 查询清理完成状态）。"
)

func productOutputSchema[T any](name string) (*jsonschema.Schema, error) {
	if name != "ownward_navigate" {
		return jsonschema.For[T](nil)
	}
	ref, err := jsonschema.For[domain.EvidenceReference](nil)
	if err != nil {
		return nil, err
	}
	options := &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): {AnyOf: []*jsonschema.Schema{{Type: "string"}, {Type: "number"}, ref}},
	}}
	out, err := jsonschema.For[T](options)
	if err != nil {
		return nil, err
	}
	edges := out.Properties["edges"]
	whole := edges.Items
	part := whole.Properties["part"]
	part.Type, part.Types = "object", nil
	fields := whole.Properties["fields"]
	fields.Type, fields.Types = "array", nil
	fields.Items.OneOf = []*jsonschema.Schema{{Required: []string{"value"}}, {Required: []string{"fragment"}}}
	delete(whole.Properties, "part")
	delete(whole.Properties, "fields")
	segment := &jsonschema.Schema{Type: "object", Required: []string{"part", "fields"},
		Properties: map[string]*jsonschema.Schema{"part": part, "fields": fields}, AdditionalProperties: whole.AdditionalProperties}
	edges.Items = &jsonschema.Schema{OneOf: []*jsonschema.Schema{whole, segment}}
	return out, nil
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

type StatusInput struct {
	ID string `json:"id" jsonschema:"稳定的信息标识"`
}
type StatusOutput struct {
	Organization contract.OrganizationState `json:"organization"`
}

const DescStatus = "按稳定信息标识只读查询当前派生组织与本地向量处理状态（pending、ready、uncertain 或 not_enabled）及建议接续动作（如 ownward_semantic_jobs），用于核对长信息语义抽取与向量索引是否已完成，全程零数据库写入。"
