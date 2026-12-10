# 核心产品与架构全局校准

> 类型：全局产品与架构审视校准（专项任务）

## 一、核心目标与产品架构边界

前期虽已剥离超前建设的外围重型功能，但核心基础系统的产品设计、功能闭环、使用体验与内部架构并未从根源彻底理顺；既有下游文档中遗留的错误前提与历史包袱仍在反向限制和误导后续设计，已暴露出导致产品无法正常使用的底线缺陷，且全局范围内仍可能存在尚未查清的体验断层与架构负担。本任务在继续单模块改造前先行立项，仅以[愿景](../vision.md)、[项目哲学](../philosophy.md)、[架构演进方向](../architecture/evolution-direction.md)及[需求起点](../origin/user-requirements-original.md)为上游依据，明确当前唯一聚焦的核心产品、功能与架构边界；现行产品需求子文档、交付定义、架构概述、模块文档、在途任务设计与生产实现均作为待审视和校准的对象，不得反向束缚正确设计。后续全局问题排查、误导源头清理与各模块收敛改造，一律以本节确立的边界与底线为准绳，确保一次定准、不再返工。

### 1.1 产品定位与主体边界

Ownward 是归属用户本人、与通用智能个体平级且不绑定任何单一智能体的**独立个人信息基础设施**。其核心与面向人类的图形前端解耦，当前唯一聚焦的核心形态是**面向智能体原生的本机个人信息核心系统**：

- **服务对象与协作分工：** 通过兼容主流智能体的标准工具契约供各类智能个体开箱直连、共享同一份权威个人信息体系，并通过内建协作规则引导智能体主动取用、核对与反向沉淀信息。任务对话、开放语义理解与面向用户的交互完全由外部智能体承担；Ownward 不内置代答任务的通用智能体，不耦合任何外部沟通软件或特定宿主的私有扩展，也绝不越过智能体向用户索要带外人工确认或命令行运维干预。
- **信息范围：** 承载用户长期复用的广义个人信息资产，涵盖个人经历、心理活动、知识技能、工作资料，以及智能体在真实任务中积累的错误教训、避坑经验与最优解决路径；依赖具体情境的经验与场景关联，通用信息不强制场景化；属于单一智能体会话瞬时过程的短期状态不混入长期资产。
- **当前明确排除的范围：** 面向人类的可视化浏览与文稿编辑界面、多主体分级权限与审批队列、跨设备远程组网托管与实时同步交接、本地办公文档与多模态原文件的批量解析摄入器（仅在底层保留最小来源原件接缝），以及**在产品尚未正式发布 `1.0`、零外部存量用户阶段针对早期已废弃开发态旧表结构（`v1/v2`）、未发布草稿箱（`owner_drafts`）、远程冻结/退役归档（`frozen/retired`）与旧桌面安装壳（`desktop.json`）的跨版本物理格式迁移及历史兼容包袱**，均不在当前核心交付范围内，严禁其概念或预设倒灌核心设计与存储结构（本次定型的最终干净表结构直接作为首发 `sqlite_format = 1`）。

### 1.2 核心功能交付边界

在当前聚焦范围内，系统围绕智能体的高频真实使用交付以下四个紧密咬合的完整能力闭环：

1. **低摩擦瞬时沉淀与自主多维组织：** 智能体无需预建目录或人工分类即可毫秒级持久写入信息，提交后立即可经词法检索查到，前台绝不阻塞等待模型推理；体系在后台或按需维护跨时期信息的多重归属与多维关联（层级、并列、交叉、组合及场景限定）并构建语义检索表示，确保无论短记录还是长篇资料，在标准智能体接入下均具备完整的检索与关联支撑。
2. **高速精准检索、可靠取用与经验回流：** 检索与关联探索响应迅速；对简单明确且无外部更正的命中支持一步直接取得完整可用依据，对复杂跨期、长文局部或带更正限定的问题提供混合召回、关系导航与篇内精准定位供智能体多步主动深探；配套跨轮来源变化核验与信息使用支撑，帮助智能体在信息零散或存在历史变化时拿准有效依据、不被过期结论误导，并在解决新问题后顺畅将经验回写沉淀，形成越用越强的正向循环。
3. **纯粹直通的存量信息动态维护：** 存量信息的修改更新（含全文与局部精准修改）、保留真实历史的更正限定、日常检索降噪、零损可逆移出与找回恢复、以及不可逆彻底擦除（覆盖整项资产、历史残留与局部敏感片段），职责边界清晰正交，且全部由智能体按工具契约调用直接原子生效；日常整理以零损可逆机制兜底容错，明确彻底擦除则在零外部模型依赖下立起停止使用与交付拦截屏障，将受控原文、留存原件、历史残余与全部派生副本彻底清零且永不复活。
4. **资产独立持有、持久安全与无损演进：** 用户的原始信息资产与某一代内核实现、索引结构及外部模型严格独立；支持干净的本地备份导出、空白环境独立快速恢复、严格的存储格式版本与完整性门禁，以及在派生契约或索引演进时仅凭权威资产从零全量重建派生层，确保内核持续演进、重建或异常中断绝不损伤既有信息资产。

### 1.3 架构与体验硬底线（一票否决门槛）

一切现行实现审视与后续方案设计，必须同时满足“基础扎实、体验顺滑、极简轻量而功能强大”的四条硬底线；触碰任一红线即判不成立：

1. **严守智能体原生本位，零人工审批与死账负担：** 核心系统只通过清晰确定性的契约服务智能体（本机管理命令仅承担备份、恢复、维护、重建与显式停服等运维职责，不介入智能体日常读写删改链路）；凡把内部防线、安全记账或实现复杂度转嫁为要求用户跨窗确认、记忆内部标识或手动执行命令消账的设计，一律否决。
2. **标准接入长期高频真可用，零特定宿主依赖与路径割裂：** 仅支持基础标准工具协议的智能体开箱接入后，从首次使用到长期大规模高频积累维护，全功能链路必须自然闭环、稳定可用；凡出现随使用次数累积卡死退化、核心能力依赖特定宿主私有插件才完整生效、或基准评测流程与真实智能体接入运行形态不一致的，一律否决。
3. **对外契约极简正交，智能体认知成本最低：** 暴露给智能体的工具数量、参数结构与内建协作规则必须收敛至最精炼正交的最小完备集，让智能体一眼选对、一次调通；内部后台调度、异步队列与宿主私有事件严禁混入常规智能体工具面板制造上下文噪音，模块间严禁原语重叠或职责打架。
4. **内核轻量强悍，持久权威与可演进策略彻底解耦：** 严格保持单目录单写权威、长期资产唯一真相且派生层单向可重建、确定性状态控制与可替换语义策略解耦、有界内存/存储预算及交付前有效性复核；凡能以简单统一原语解决的问题，绝不叠床架屋增设重型状态机、多余凭据通道、冗余持久表或未正式发版前的跨代格式转换与废弃功能兼容分支，凡在长时间尺度下构成维护负担的设计坚决不做。

---

## 二、全系统问题清单

对照第一节确立的核心边界与四条硬底线，全系统（`HEAD@dd1f0c8` 基线文档、当前工作区草稿、生产实现与在途设计）发现的全部真实问题统一在此维护与更新。

### 1. 现行生产与产品文档缺失降噪、可逆移出/恢复与分粒度擦除能力，移除遗忘强加“带外人工确认”断路死账，且本机缺显式停服命令而守护停服端点越权暴露 `[已核实]`

- **场景与实际偏离：** 对照 `§1.2` 第 3 条与 `§1.3` 第 1 条，智能体维护存量信息时本应通过确定性工具契约直接完成日常检索降噪、零损可逆移出与找回恢复、以及覆盖整项资产/历史残留/局部敏感片段的不可逆彻底擦除，且常规服务凭据与本机运维控制严格隔离、本机管理命令提供受控显式停服；实际现行生产实现与 `HEAD@dd1f0c8` 基线产品文档完全缺失日常检索降噪、可逆移出/恢复及历史残留与局部片段擦除能力，仅提供整项资产提议 `ownward_forget_request` 并强制用户切去本机交互终端抄输动态核验码（在途重整设计又引入“累计 20 条未核阅归档上限”死账、跨进程主权确认链与遮蔽敏感词盲签矛盾），同时回环共享守护将 `/__ownward/shutdown` 包裹在常规 `bearerTokenHandler` 内而未校验 `X-Ownward-Control-Token` 与在途擦除保活，而本机 CLI 又根本不存在 `stop` 停服子命令（全仓唯一请求 `/shutdown` 的 `shutdownSharedMCP` 为生产零调用且错发 `BearerToken` 的测试死函数），导致用户遇活动守护占用提示时只能手工强杀进程并击穿在途擦除保活屏障。
- **根因与依据：** `HEAD@dd1f0c8` 基线产品/待办文档（`docs/product/{requirements,information-control,information-change}.md`、`docs/workbench/engineering-backlog.md`，当前工作区已处于第 5 步前序净源草稿态）以及现行生产文档与代码（[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L17)、[overview.md](../architecture/overview.md#L26)、[information-control/README.md](../modules/information-control/README.md#L9)、[README.md](../../README.md#L106-L115)、[streaming.go](../../internal/adapter/mcpserver/streaming.go#L47-L48)、[server.go](../../internal/adapter/mcpserver/server.go#L104-L116)、[rules.go](../../internal/productrules/rules.go#L21)、[information-deletion-optimization.md](information-deletion-optimization.md#L334-L336)）将移除窄化为整项硬删并强绑带外人类确认；同时 [main.go](../../cmd/ownward/main.go#L44-L55)（及 [L621](../../cmd/ownward/main.go#L621)、[L1465-L1486](../../cmd/ownward/main.go#L1465-L1486)）与 [shared_mcp.go](../../cmd/ownward/shared_mcp.go#L280-L291)（及 [L666-L684](../../cmd/ownward/shared_mcp.go#L666-L684)）既缺失 `ownward stop` 运维入口，又未对 `/__ownward/shutdown` 实施 `X-Ownward-Control-Token` 鉴权与在途擦除禁停拦截。
- **目标状态：** 补齐并统一日常检索降噪、零损可逆移出与找回恢复、以及覆盖整项资产/历史残余/局部敏感片段的彻底擦除闭环；清净带外人工确认前提，砍除待批状态机、未核阅计数水位、专有弹窗桥、物主签名核验及介入日常删除链路的终端审批/清账命令（`--approve / --ack-archived`）；智能体调用维护工具全部直接原子生效（明确彻底擦除标标准 `destructiveHint` 供宿主自决），补齐持 `X-Ownward-Control-Token` 的 `ownward stop` 显式停服命令并将 `/__ownward/shutdown` 与特权 `/__ownward/control/*` 统一纳入控制令牌鉴权、拒绝 `Origin` 头及在途擦除禁停保护。

### 2. 默认 MCP 面板混放私有钩子、底层租约与碎片化维护工具，且无后台组织器时全库永久 `pending` 持续刷屏并与面板收敛冲突 `[已核实]`

- **场景与实际偏离：** 普通智能体连接 `ownward mcp` 时本应只面对精炼自明的核心工具集与干净状态回执；实际一方面底层 `mcp-http` 暴露 17 个工具、经 stdio 代理叠加至 19 个（在途删除设计更把存量维护拆碎为 `remove / restore / purge / curate / lifecycle` 5 个工具推高至 22 个），混放 Codex 私有钩子 `ownward_host_event`、底层 300 秒租约协议（`ownward_semantic_jobs`、`ownward_semantic_work`、`ownward_semantic_submit`、`ownward_semantic_submit_batch`）、`ownward_organize` 及已忽略的历史入参（`organization_mode`、`kind`）；另一方面每次写入无条件登记外部语义待办，甚至已完成本地向量嵌入的 `<= 320` 字节短记录也硬编码标为 `pending`——导致在无后台大模型组织器的标准宿主下**全库 100% 记录永久滞留 `pending`**，每次写/查状态均返回 `required_action: "ownward_semantic_jobs"`，每次 `ownward_search` 更划拨最高 `16,000` 字符预算追加 `pending_organization` 重复摘录，既长期挤占检索窗口，又在清退默认面板底层租约工具后造成返回指引指向不存在工具的自相矛盾。
- **根因与依据：** 共享服务与连接器未隔离内部作业协议与常规接口，输入结构保留退役兼容字段（[streaming.go](../../internal/adapter/mcpserver/streaming.go#L32-L48)、[server.go](../../internal/adapter/mcpserver/server.go#L32-L35)、[server.go](../../internal/adapter/mcpserver/server.go#L93-L99)、[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L172-L212)、[host_materials.go](../../cmd/ownward/host_materials.go#L48-L52)、[information_use.go](../../cmd/ownward/information_use.go#L20-L86)、[information-deletion-optimization.md](information-deletion-optimization.md#L334)）；同时写路径与本地嵌入发布硬编码全量外部语义待办与 `pending` 状态，并在每次检索结果尾部无条件拼接 `pending_organization`（[streaming.go](../../internal/core/streaming.go#L448)、[streaming.go](../../internal/core/streaming.go#L645-L660)、[assets.go](../../internal/boundedstore/assets.go#L162-L166)、[streaming_short_vectors.go](../../internal/core/streaming_short_vectors.go#L449-L459)、[streaming_search.go](../../internal/core/streaming_search.go#L1138)、[streaming_search.go](../../internal/core/streaming_search.go#L1391-L1474)、[rules.go](../../internal/productrules/rules.go#L19)）。
- **目标状态：** 默认工具面板清除宿主私有钩子、底层碎片化租约协议与历史兼容废字段，收敛为职责正交的最小完备集；区分“本地保底向量就绪”与“深度跨源语义组织就绪”，移除常规 `ownward_search` 默认尾随的 `pending_organization` 摘录刷屏与指向已隐藏底层租约工具的 `required_action`，使无外部后台组织器的标准宿主长期零噪音稳定运行，同时保留干净低噪的按需/受管语义组织通道。

### 3. 超 `320` UTF-8 字节的常规长记录缺本地保底向量且语义组织阶段完全跳过向量候选召回，同时内置后台组织器绑死 Windows Codex `[已核实]`

- **场景与实际偏离：** 智能体沉淀超过 `320` UTF-8 字节（约百余汉字，涵盖绝大多数真实排错经验与工作纪要）的资料后，无论未组织前换词检索还是执行 `ownward_semantic_work` 寻找跨时期语义候选建立关联，本应均具备本地向量支撑；实际一方面内核对 `> 320` 字节资产不仅跳过后台保底向量嵌入，甚至在执行 `ownward_semantic_work` 组装跨源候选时也因 `len(vector) == 0` 直接跳过 `VectorSearch` 候选召回（仅剩字面词项与对象名重叠，跨时期同义异词的相关长资料无法进入候选建边），另一方面随仓唯一内置的后台自动语义组织执行器仅支持 Windows 平台 Codex `app-server`。
- **根因与依据：** ① 本地保底向量与语义候选准备将原始文本嵌入硬性限制在 `MaxRawEmbeddingBytes / semanticEmbeddingChunkBytes = 320` 以内，超长资产在后台微批、重建与 `ownward_semantic_work` 候选召回中均直接跳过本地嵌入与 `VectorSearch`（[types.go](../../internal/core/types.go#L31-L36)、[streaming_short_vectors.go](../../internal/core/streaming_short_vectors.go#L321-L358)、[streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L436-L458)、[streaming_embedding_batch.go](../../internal/core/streaming_embedding_batch.go#L30-L33)、[streaming_semantic_work.go](../../internal/core/streaming_semantic_work.go#L77-L106) 及 [L203-L216](../../internal/core/streaming_semantic_work.go#L203-L216)）；② 内置后台自动组织执行器强耦合 Windows Codex 进程管理与协议（[organization_host.go](../../cmd/ownward/organization_host.go#L42-L103)、[organization_other.go](../../internal/codexplugin/organization_other.go#L12-L19)）。
- **目标状态：** 常规长篇资料无需等待外部大模型即可由自带本地嵌入模型独立建立分块保底语义向量，并在 `ownward_semantic_work` 中直接复用（或按需流式计算）该分块聚合向量参与 `VectorSearch` 跨源候选召回；后台与按需语义组织闭环摆脱对单一宿主及单一操作系统的私有绑定。

### 4. 长文仅存单条组织级聚合向量且 `ownward_evidence_search` 纯靠词项重叠，同义换词即漏检 `[已核实]`

- **场景与实际偏离：** 智能体检索命中长篇资料后调用 `ownward_evidence_search` 在篇内定位关键段落时，若提问措辞与原文及组织单元字面用词不同（同义表述），本应仍能定位到语义对应的原文区间；实际直接无命中，且流式分支将空切片编码为 `{"evidence":null}`，迫使智能体盲读全文或漏失依据。
- **根因与依据：** 向量表按整份 `organization` 仅保存唯一一条聚合向量而无片段级向量索引（[retrieval_schema.go](../../internal/boundedstore/retrieval_schema.go#L24)）；`ownward_evidence_search` 全程不调用本地向量能力——已组织长文仅对单元文本（`statement`、`selector.exact`、`mentions`）与原文窗口做单字/双字词项重叠打分，未组织长文则连单元文本都缺失（[lexical.go](../../internal/retrieval/lexical.go#L28-L58)、[text_scorer.go](../../internal/boundedstore/text_scorer.go#L70-L86)、[evidence.go](../../internal/boundedstore/evidence.go#L386-L534)），无命中时 `nil` 切片直接经 `json.Marshal` 输出 `null`（[streaming_evidence.go](../../internal/core/streaming_evidence.go#L105-L111)、[streaming_fields.go](../../internal/core/streaming_fields.go#L16-L20)）。
- **目标状态：** 长文表示与篇内证据定位支持语义相似但字面不同的真实查询，空结果返回规范数组 `[]`，免除整篇盲读。

### 5. 信息使用编排与多片段证据读取在评测、Codex 插件与标准 MCP 间三轨割裂 `[已核实]`

- **场景与实际偏离：** 基准评测与各宿主检验和使用的应当是同一套标准 `ownward mcp` 产品能力；实际存在三轨割裂：① `LongMemEval-S` 等评测通过评测桥加载 Python `ownward_information_use.py`，运行标准连接器没有的 `FRAME / OFFER / RESPONSE` 编排、前排证据预读与恢复前批量核对，并动态注入生产 MCP 不存在的虚拟批量读取工具 `ownward_evidence_read_many` 及 `ref1 / ref2` 短别名，且将该外围脚本封入核心生产组合清单；② 生产连接器仅在 Codex 插件私有环境变量 `OWNWARD_INFORMATION_USE_PATHS=v1` 下才追加 `InformationUseInstructions`（其中还残留评测结构化输出 JSON Schema），标准 `ownward mcp` 宿主完全收不到一致引导；③ 标准 MCP 的 `ownward_evidence_read` 仅支持单条 `id`，智能体核验检索命中、关系边或更正说明给出的多处证据片段时被迫多次串行往返。
- **根因与依据：** `integrations/python/ownward_information_use.py` 被封入 [current-collaborative.json](../../manifests/compositions/v1/current-collaborative.json#L86-L89) 并由评测桥 [information_use_flow.py](../../benchmarks/support/information_use_flow.py#L5-L24) 与 [run.py](../../benchmarks/longmemeval_s/run.py#L1504-L1526) 驱动（含虚拟工具与短别名转换，见 [ownward_information_use.py](../../integrations/python/ownward_information_use.py#L7-L88)）；[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L224-L226) 与 [`.mcp.json`](../../internal/codexplugin/plugins/ownward/.mcp.json#L7) 通过隐藏环境变量切分 [information_use.txt](../../internal/codexplugin/information_use.txt#L1-L33)；而标准 [server.go](../../internal/adapter/mcpserver/server.go#L60-L62) 与 [streaming_evidence.go](../../internal/core/streaming_evidence.go#L114) 仅支持单条证据读取。
- **目标状态：** 彻底消除评测专用编排/虚拟工具、Codex 环境变量隐藏分支与真实标准 MCP 接入的多轨割裂；将多片段证据高效读取与精炼证据使用准则统一收归标准 MCP 工具契约与内建 `ownward_rules` 主链对所有标准宿主一致生效，外围评测脚本移出生产核心封存清单。

### 6. 来源依据核验漏采搜索单轮直取 `basis`，且连接器混入仅服务 Windows Codex 的私有 Hook 状态机 `[已核实]`

- **场景与实际偏离：** 智能体跨轮接续任务时，对前序轮次取得的正文依据（含 `ownward_search` 中 `usable_directly=true` 单轮直取的正文）本应具备完整一致的核验闭环；实际一方面连接器 `observeMaterial`、Codex `hooks.json` 与 Python 编排均漏采了搜索直取返回的 `basis`，另一方面为单一宿主（Windows Codex）定制的 `ownward_host_event` 工具与本地工作集缓存锁被硬塞进通用连接器，既污染了所有标准宿主的默认工具面板，又未给其他标准宿主带来收益。
- **根因与依据：** `PostToolUse` 匹配器、[host_materials.go](../../cmd/ownward/host_materials.go#L168-L191) `observeMaterial` 与 [ownward_information_use.py](../../integrations/python/ownward_information_use.py#L314-L325) 仅处理 `read / evidence_read / check`，遗漏了 [streaming_search.go](../../internal/core/streaming_search.go#L586-L624) 生成的单轮直取 `basis`；同时连接器默认挂载 Codex 专用事件入口（[hooks.json](../../internal/codexplugin/plugins/ownward/hooks/hooks.json#L4-L9)、[host_materials.go](../../cmd/ownward/host_materials.go#L39-L95)）。
- **目标状态：** 补齐含搜索单轮直取在内的全入口 `basis` 口径闭环，清退侵入通用连接器默认工具面的单一宿主私有钩子；遵循标准 MCP 被动服务物理边界，在标准工具交互与内建规则内提供零特定宿主绑定的轻量核对支撑，不为强求零调用隔空拦截而堆叠新外挂。

### 7. `ownward_update` 改动正文时仅支持“整篇全文覆盖”，长资料局部修订成本高且易误伤旁文 `[已核实]`

- **场景与实际偏离：** `ownward_update` 虽允许省略 `content` 单独修改场景或关系元数据，但只要智能体需要修订长篇经验或工作资料正文中的一两句话，本应仅定位并提交变更片段，实际却必须将整篇全文重新生成并回传覆盖——既显著拉高大模型输出延迟与开销，又容易在全文重写时无意篡改或遗漏无关段落（`expected_revision` 仅防并发写冲突，无法识别同次提交对旁文的误改）。
- **根因与依据：** `UpdateInput` 与流式更新路径在修改正文分支仅接收完整替换字符串 `content`，无局部区间替换原语（[server.go](../../internal/adapter/mcpserver/server.go#L91-L102)、[streaming.go](../../internal/core/streaming.go#L509-L522)、[assets.go](../../internal/boundedstore/assets.go#L123-L139)）。
- **目标状态：** 在保留省略 `content` 单改元数据与全文覆盖的同时，支持确定性、防歧义的长文局部精准修订，免除无谓的全文重传与旁文误伤风险。

### 8. 在途删除设计在“普通更新与彻底擦除”衔接处存在历史残余漏口与局部替换职责混界 `[已核实]`

- **场景与实际偏离：** ① 用户误存隐私后若智能体先通过常规 `ownward_update`（默认 `keep_original=false`，不写 `asset_originals`）改净了现行正文，随后要求把底层残留的旧版明文也彻底物理清零并保留现行干净正文时，`span_redact` 因现行版已无敏感词无法定位，`retained_original` 又绑死存在 `asset_originals` 行，导致只能用整项 `asset` 擦除连同现行好正文一起毁掉；② `span_redact` 的 `replacement` 允许填入任意开放文本，与 `ownward_update` 常规编辑职责混界。
- **根因与依据：** 在途删除设计及挂起工作树实现（见 [information-deletion-optimization.md](information-deletion-optimization.md#L334-L336) 归档说明与 `E:/Dev/ownward-info-deletion-task/worktree/internal/boundedstore/lifecycle.go`）仅围绕存在 `asset_originals` 行定义历史原件擦除，未覆盖 `keep_original=false` 留下的同资产 `reclaim_jobs` / 历史旧载荷单清需求，且未限制 `replacement` 仅用于脱敏占位。
- **目标状态：** 保留现行有效版本并清零同资产全部底层历史残余的能力对有无 `asset_originals` 均无条件成立；`span_redact` 严格收束于纯抹除或短脱敏占位，常规内容改写统一归 `ownward_update`。

### 9. 权威显式关系导航与关联扩展强耦合异步派生组织行，长资料关联隐身且纯恢复库调导航直接报错 `[已核实]`

- **场景与实际偏离：** 智能体在 `ownward_create` 或 `ownward_update` 中显式声明 `explicit_relations`（如 `part_of`、`supports`、`contradicts`、`related_to`、`qualifies`）时，此类关系属于用户与智能体明确提交的权威事实，本应与词法索引一样提交即刻可经 `ownward_navigate` 双向遍历并在 `ownward_search` 一跳关联扩展中生效；实际只要该资产超过 `320` 字节尚未完成外部语义组织、或刚更新版本尚未重跑异步组织，其显式关系在 `ownward_navigate` 与检索关联扩展中完全消失；而在备份刚恢复至空白目录（派生层按契约剥离为空）后直接调用 `ownward_navigate`，更会直接报 `sql: no rows in result set` 错误。
- **根因与依据：** 写入提交路径 [assets.go](../../internal/boundedstore/assets.go#L109-L180) 与 [links.go](../../internal/boundedstore/links.go#L12-L34) 的 `explicit_links` 表仅记录 `qualifies` 布尔位而未持久化显式关系 `type`，显式关系边仅在生成派生 `organizations` 行时才由 [graph.go](../../internal/boundedstore/graph.go#L43-L65) 投影进 `graph_links`；同时 [navigation.go](../../internal/boundedstore/navigation.go#L95-L105) 强制内连接活动 `organizations` 且要求 `a.revision=o.revision`，而 [streaming_search.go](../../internal/core/streaming_search.go#L1491-L1494) `navigateTool` 在 `derived_state` 为空（如 [archive_assets.go](../../internal/boundedstore/archive_assets.go#L20) 剥离派生后的恢复库）时直接将 `sql.ErrNoRows` 当作致命错误返回。
- **目标状态：** 权威显式关系与异步派生关系解耦——显式声明的完整关系类型随资产事务确定性落盘，无需等待异步派生组织或在无派生世代的恢复库上即可在 `ownward_navigate` 与检索关联扩展中即时双向可达；派生为空时 `ownward_navigate` 稳定返回显式关系或空结果而绝不报错。

### 10. 生产代码、配置与存储层残留近七千行未发版跨代迁移及前朝废案兼容遗产、写路径 `v1` 三遍哈希税、不可达非流式适配器与废弃死代码 `[已核实]`

- **场景与实际偏离：** 在产品尚未发布 `1.0`、零外部存量用户的前提下，核心系统本应保持单一纯净的首发 `sqlite_format = 1` 主链、单遍流式参数哈希与零冗余持久表；实际代码库与构建封存清单中不仅残留前代架构的不可达双轨实现、整文件死代码、死包、孤立死函数、宿主空壳命令与废弃游标表，更背负着为早已砍掉的前朝废案（第 3 层网页草稿箱 `owner_drafts` 与桌面安装壳 `desktop.json`、第 4 层远程交接冻结/退役 `frozen/retired` 与双副本在线升级探测、前 SQLite 平文件日志、以及早期 `v1` 写操作回执摘要兼容）编写的近七千行跨版本迁移与运行期双算包袱（每笔前台写入额外重复流式哈希两遍全文 JSON；在途删除工作树 `migrate.go` 更涨至 `6,133` 行）。
- **根因与依据：** ① 未发版跨代迁移、前朝废案兼容与写路径 `v1` 双算遗产：[migrate.go](../../internal/boundedstore/migrate.go#L29-L45)（整文件 `5,687` 行，含 [L5190-L5687](../../internal/boundedstore/migrate.go#L5190-L5687) `exportDraftsFromSQLite`）及单测 [unit1_v2_migration_and_epochs_test.go](../../internal/boundedstore/unit1_v2_migration_and_epochs_test.go#L1)（`4,312` 行）、CLI [main.go](../../cmd/ownward/main.go#L50)（及 [L105-L108](../../cmd/ownward/main.go#L105-L108)、[L128-L183](../../cmd/ownward/main.go#L128-L183)）的 `migrate / export-drafts / --drop-drafts / --draft-export / --new-system-id`、[compat.go](../../internal/boundedstore/compat.go#L31-L41)（及 [L182](../../internal/boundedstore/compat.go#L182)、[L192-L202](../../internal/boundedstore/compat.go#L192-L202)、[L259-L345](../../internal/boundedstore/compat.go#L259-L345)）、[assembly/compat.go](../../internal/assembly/compat.go#L198-L212)（及 [L459-L532](../../internal/assembly/compat.go#L459-L532)）、[bounded.go](../../internal/assembly/bounded.go#L25-L27)、[deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L175-L214)（及 [L497-L498](../../internal/boundedstore/deployment_archive.go#L497-L498)）、[contract/control.go](../../internal/contract/control.go#L11-L29)（及 [L40](../../internal/contract/control.go#L40)、[L54](../../internal/contract/control.go#L54)、[L99-L107](../../internal/contract/control.go#L99-L107)）、[control_authority.go](../../internal/boundedstore/control_authority.go#L40)、[informationcontrol/control.go](../../internal/informationcontrol/control.go#L15)（及 [L92-L94](../../internal/informationcontrol/control.go#L92-L94)）与 [store.go](../../internal/boundedstore/store.go#L32-L33)（及 [L840-L856](../../internal/boundedstore/store.go#L840-L856)）中的 `v1/v2`、`migrate.json`、`owner_drafts`、`LegacyHandoffState / LegacyFrozen / LegacyRetired`、`checkLegacyBlockingArtifacts`、`DeferForgetCompletion / DeferProbingMutations` 分支、前台写主链多跑两遍全文 SHA-256 的 [scope.go](../../internal/rpcstream/scope.go#L315-L355) `LegacyCanonicalCallDigests`（及 [streaming.go](../../internal/core/streaming.go#L273-L295)、[operation.go](../../internal/contract/operation.go#L18)、[assets.go](../../internal/boundedstore/assets.go#L227)）、[config.go](../../internal/config/config.go#L14-L33)（及 [L54-L141](../../internal/config/config.go#L54-L141)）中解析 `desktop.json` 与平文件 `authority/control.json` 的寻址链，以及平文件时代评测迁移死脚本 [migrate_materials.py](../../benchmarks/longmemeval_s/migrate_materials.py#L47-L90)；② 不可达非流式适配器、封存整文件死代码与死包死函数：[server.go](../../internal/adapter/mcpserver/server.go#L17-L23)（及 [L190-L579](../../internal/adapter/mcpserver/server.go#L190-L579)）非流式 `mcpserver.Server`（令 [storage_server.go](../../cmd/ownward/storage_server.go#L12) 回退分支永不可达）、全仓零调用仍封入组合清单的整文件 [streaming_preview.go](../../internal/core/streaming_preview.go#L1-L20)、零调用的 [openai.go](../../internal/semantics/openai.go#L28-L60) `NewOpenAI` 与 [provider.go](../../internal/semantics/provider.go#L104-L140) `Heuristic` 及 [assembly.go](../../internal/assembly/assembly.go#L32)（[L245-L285](../../internal/assembly/assembly.go#L245-L285)）`Organized` 分支、全仓零引用的 `internal/systemmetrics`（[metrics_windows.go](../../internal/systemmetrics/metrics_windows.go#L1-L30)、[metrics_other.go](../../internal/systemmetrics/metrics_other.go#L1-L20)）及各包孤立死函数（[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L697-L767) `publishSharedMCPDescriptorsFromEnvironment`、[information_control.go](../../cmd/ownward/information_control.go#L131) `attachOperation`、[informationcontrol/product.go](../../internal/informationcontrol/product.go#L39-L52) `NewProductPaused / ResumeCleanup`、[informationcontrol/control.go](../../internal/informationcontrol/control.go#L58-L78) `Changed / NotifyChanged`、[streaming.go](../../internal/adapter/mcpserver/streaming.go#L171-L175) `RunIO`、[effective_contexts.go](../../internal/boundedstore/effective_contexts.go#L47-L54) `ExplicitContextKey`、[streaming_graph.go](../../internal/core/streaming_graph.go#L176-L180) `streamingRelationWeight` / [L254-L279](../../internal/core/streaming_graph.go#L254-L279) `completeSearchEvidence`、[streaming_result.go](../../internal/core/streaming_result.go#L116-L120) `writeSearchRecord`）；③ 宿主空壳/别名命令与旧游标表：[codex_connect.go](../../cmd/ownward/codex_connect.go#L12-L27) 与 [main.go](../../cmd/ownward/main.go#L71-L76) 的 `codex-configure / codex-connect`、以及 [retrieval_schema.go](../../internal/boundedstore/retrieval_schema.go#L40) 与 [navigation.go](../../internal/boundedstore/navigation.go#L188-L199) 废弃的 `navigation_cursors` 表与 `nav2:` 分支（注：`benchmarks/acceptance/migration/v1` 为验收套件证据身份现役基线，`cmd/ownward-frontier` 与 `internal/kernelv2candidate` 为活跃演进门禁夹具，均属有效验证资产而非死代码）。
- **目标状态：** 彻底删除 `migrate.go`、跨代迁移单测、`ownward migrate / export-drafts`、全仓 `v1/v2 / owner_drafts / LegacyHandoffState(frozen/retired) / --new-system-id / checkLegacyBlockingArtifacts / DeferProbing* / desktop.json / control.json / LegacyCanonicalCallDigests` 前朝遗产与 `migrate_materials.py` 死脚本，连同不可达非流式 `mcpserver.Server`、`streaming_preview.go`、零调用 `OpenAI / Heuristic / Organized`、`internal/systemmetrics`、各包孤立死函数、`codex-configure / codex-connect` 及 `navigation_cursors / nav2:` 一并清零，完整保留现役验收证据身份模块与活跃演进门禁夹具。

### 11. 写入与更新回执无界回显整篇原文挤占上下文，且丢弃已计算的来源核验 `basis` `[已核实]`

- **场景与实际偏离：** 智能体调用 `ownward_create`、`ownward_create_batch` 或 `ownward_update` 提交信息后，本应收到精炼有界的确认回执（稳定 `id`、最新 `revision`、组织状态及可供后续跨轮 `ownward_check` 核验的同构 `basis`）；实际写回执将整篇 `content` 原文（无 `48,000` 字符上限，最高可达 `256 MiB`）原样回显进工具返回——既使长文创建与 20 条批写上下文开销翻倍、在宿主截断超长输出时截丢末尾状态字段，又使仅改元数据或局部修订时仍在输出侧重传数万字全文，同时把回执写出过程已算好的正文哈希直接丢弃、不返回 `basis`，导致智能体跨轮接续时无法对自己刚写入或修订的资产直接执行 `ownward_check`。
- **根因与依据：** `StreamingAssets.deliver` 在非读取分支（`read == false`）直接复用读取路径的 `s.writeInformation(ctx, io.MultiWriter(w, hash), meta)` 流式写出完整正文，却在随后 `if read` 分支外跳过 `writeReadBasis` 丢弃已计算的 `hash` 与 `runes`（[streaming.go](../../internal/core/streaming.go#L582-L677)、[server.go](../../internal/adapter/mcpserver/server.go#L40-L51)、[server.go](../../internal/adapter/mcpserver/server.go#L117-L119)、[bounded.go](../../internal/assembly/bounded.go#L223)）。
- **目标状态：** 写入、批写与更新回执收敛为紧凑有界的确定性元数据回执（不重复回显整篇原文），并同步返回与读取路径逐字符同构的最新版本 `basis`，与第 6 项共同形成创建、更新、单轮直取、片段读取与全文读取全入口无缝衔接的 `ownward_check` 核验闭环。

### 12. 备份导出夹带待回收旧明文且未纳管跨目录临时包，恢复命令锁外越界落盘并强绑前台全库同步向量重建 `[已核实]`

- **场景与实际偏离：** 对照 `§1.2` 第 4 条，用户执行 `ownward backup` 应当导出无残余旧明文且受擦除账本完整管控的干净备份，执行 `ownward restore` 应当在目录独占锁内安全恢复至空白目录并凭随包确定性词法索引即刻可用；实际一方面备份导出未清理 `reclaim_jobs` 旧版明文及未引用暂存分块即封装 `.zip`，且在目标目录创建的 `.backup-*.tmp` 未记入 `controlled_copies`、发布仅检查 `access_header.revision` 并直接调用在非硬链文件系统上易失败的 `os.Link`；另一方面 `ownward restore` 在持有 `<data-dir>` 独占锁之前先向父目录写临时解压目录，落盘后又硬编码同步执行全库 `rebuild` 逐条嵌入向量，在大规模存量库上长时间占死目录独占锁并阻塞 `ownward mcp` 接入。
- **根因与依据：** ① [archive_assets.go](../../internal/boundedstore/archive_assets.go#L20-L49) 的 `stripArchiveDerived` 未清零 [assets.go](../../internal/boundedstore/assets.go#L142) 排入 `reclaim_jobs` 的被取代旧载荷与孤立 `payloads / content_chunks`，且 [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L85-L126) 未将 `.backup-*.tmp` 与目标路径纳入 `controlled_copies` 防崩溃/并发擦除泄漏；② [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L157-L162) 在目录锁外向父目录建临时区，而 [main.go](../../cmd/ownward/main.go#L269-L279) 与 [main.go](../../cmd/ownward/main.go#L500-L509) 在 `restore` 分支直接调用 `kernel.Maintain(ctx, true)` 触发全库同步 [streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L81-L200)（及 [L436-L465](../../internal/core/streaming_rebuild.go#L436-L465)），违背 [overview.md](../architecture/overview.md#L116) 边界。
- **目标状态：** 备份导出在私有快照上彻底剥离 `reclaim_jobs`、未完结暂存与无引用孤立载荷后再 `VACUUM`，并将临时/目标路径纳入 `controlled_copies` 与删除纪元竞态拦截、采用同卷原子禁覆盖发布；`ownward restore` 在目标 `<data-dir>` 独占锁内纯只读校验源 `.zip`、完成三态安全落盘与秘密轮换后即刻返回，向量与语义派生交由后台或显式 `ownward rebuild` 异步/按需补齐。

### 13. 长文按需扩读与分段读取断路：`ownward_read` 无区间预算无界倾泻全文易截丢末尾更正与 `basis`，且 `ownward_evidence_read` 无法扩读邻近段落 `[已核实]`

- **场景与实际偏离：** 内建协作规则明确要求智能体“长文优先经 `ownward_evidence_search` 与 `ownward_evidence_read` 读取相关证据片段，**上下文不足再扩读**，确需全文才完整读取”；实际一方面未组织长文证据切片遇空行 `\n\n` 或 `384` 字符即截断，而 `ownward_evidence_read` 仅接收锁死精确字节区间的 `e2-...` ID 且只附文首 `source_prelude`，没有任何参数可扩读命中段前后的相邻段落（跨空行分段的排错步骤、表格或代码无法局部扩读）；另一方面唯一兜底工具 `ownward_read` 无任何字符区间/窗口参数与单包预算上限，一次性流式倾泻整篇正文（最高 `256 MiB`，`include_original=true` 再叠加整份原件），并将关键安全字段 `clarifications` 与 `basis` 置于 JSON 最末尾——一旦长资料超出标准 MCP 宿主工具输出上限被截断，智能体既读不到后半篇正文，又直接丢失末尾的外部 `qualifies` 更正说明与 `basis`。
- **根因与依据：** [rules.go](../../internal/productrules/rules.go#L13) 与 [information_use.txt](../../internal/codexplugin/information_use.txt#L4) 规定了按需局部扩读，但 [evidence_stream.go](../../internal/derived/evidence_stream.go#L65-L118) 在空行处硬截断、[server.go](../../internal/adapter/mcpserver/server.go#L53-L64) 与 [streaming_evidence.go](../../internal/core/streaming_evidence.go#L114-L200) 无邻域扩读参数；同时 [streaming.go](../../internal/core/streaming.go#L220-L236)（及 [L627-L641](../../internal/core/streaming.go#L627-L641)）与 [streaming_read.go](../../internal/core/streaming_read.go#L123-L135)（及 [L171-L305](../../internal/core/streaming_read.go#L171-L305)）虽已在底层具备 `Store.OpenRange` 与 `writeReadBasisRange`，对外 `ownward_read` 却未开放有界字符区间读取与续读信号，也未对单次读取施加窗口上限保护。
- **目标状态：** 无需增设新工具，在现有读取契约内打通长文有界分段读取/续读与证据片段邻近上下文按需扩读，确保任意超长资料均可分步完整读取且每包均完整保留 `clarifications` 与对应区间/全文 `basis`，与内建规则严丝合缝闭环。

### 14. `ownward_semantic_work` 无字符预算无界倾泻 `1 + 12` 篇全文致长文组织截断爆窗，且语义组织侧存在评测专用下标转换修复外挂割裂与 `inferred_contexts` 屏蔽 `[已核实]`

- **场景与实际偏离：** 对照 `§1.2` 第 1 条与 `§1.3` 第 2 条红线，标准接入下的语义组织在长期积累大量长篇技术资料后仍须有界稳定运行、与基准评测同轨一致，且能为情境依赖经验稳定推导 `inferred_contexts`；实际存在三重短板：① `ownward_semantic_work` 完全没有任何单包或单候选字符预算上限——单次调用（`limit` 最高 `20`）对每项工作流式倾泻整篇目标全文，并对最多 `12` 个候选逐一 `OpenContent` 无上限写出整篇候选原文（单篇最高 `256 MiB`，即便候选已具备 `OrganizationSnapshot` 仍重复倾泻整篇原文叠加 `CopyOrganizationInventory`），在长资料积累下极易撞穿标准 MCP 输出上限或撑爆模型上下文与 `MaxTokens` 额度；② `LongMemEval-S` 评测在公开契约外私搭重型 Python 转换与修复层（预切编号段落 `passages`、改写为整数下标再反算前后缀、拆 `within_source / cross_source` 并运行专用 JSON Pointer 修复），而真实标准 MCP 裸收未分段全文、要求模型手抄唯一原文子串且无局部修复支撑；③ 评测输出 Schema 设 `additionalProperties: False` 漏掉 `inferred_contexts` 且公开组织指令未引导推导情境场景，致 4,734 份评测资料中 `inferred_contexts` 生成数为 `0`。
- **根因与依据：** ① [streaming_semantic_work.go](../../internal/core/streaming_semantic_work.go#L347-L411)（及 [L430-L487](../../internal/core/streaming_semantic_work.go#L430-L487)）无字符预算无界输出目标与 `12` 篇候选全文（配合 [organization.go](../../internal/codexplugin/organization.go#L213-L215) 令牌上限易直接失败）；② 评测侧 [run.py](../../benchmarks/longmemeval_s/run.py#L1269-L1314)、[semantic_representation.py](../../benchmarks/longmemeval_s/semantic_representation.py#L85-L205)（及 [L642-L687](../../benchmarks/longmemeval_s/semantic_representation.py#L642-L687)）与 [organization_repair.py](../../benchmarks/longmemeval_s/organization_repair.py#L12-L90) 构造了脱离内核公开契约（[work.go](../../internal/semantics/work.go#L29-L40)、[work.go](../../internal/semantics/work.go#L80-L92)、[organization.go](../../internal/codexplugin/organization.go#L99-L191)）的私有表示，并在 `analyses.items` 封死 `additionalProperties: False` 排除 `inferred_contexts`，且 [organization_contract.json](../../internal/semantics/organization_contract.json#L1-L20) 未包含情境场景推导指引（实证记录见 [ingestion-and-derived-data.md](../modules/storage/ingestion-and-derived-data.md#L76)）。
- **目标状态：** 为 `ownward_semantic_work` 施加确定性整包与候选字符预算保护（已组织候选优先交付结构化摘要/单元清单免重复倾泻全文，未组织候选截断有界代表片段）；将编号段落定位表示、精确提交校验反馈与情境依赖经验的 `inferred_contexts` 引导统一内化进内核公开语义组织契约与跨平台受管组织执行主链，彻底消除评测专用外挂作弊层。

### 15. 已结束旧任务单未归档止血并串联上下游 14 篇现行文档反向误导设计，固化未发版跨代迁移、前朝废案兼容与拟淘汰旧机制前提 `[已核实]`

- **场景与实际偏离：** 对照 `§1.1` 排除范围与第一节清源要求，已完成的历史阶段任务单必须明确标为非现行历史档案不再充当上位裁决依据，现行上游产品需求、演进待办与下游架构/交付/模块/工程文档及根 `README.md` 均应贴合“未发布 `1.0` 首发干净 `sqlite_format = 1`”的第一层真实边界；实际一方面已完成的历史重整单 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md) 未加历史归档声明，仍在 [docs/README.md](../README.md#L31) 与 [first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L5) 中被奉为现行细化依据，把“未发版 `v1 → v2` 七切点 `ownward migrate`、`owner_drafts / export-drafts`、`frozen / retired` 分叉 `--new-system-id`、`desktop.json` 寻址与两阶段 TTY 遗忘”扩散固化进上下游共 14 篇文档（甚至误导前序草稿在 `requirements.md`、`information-control.md` 与 `engineering-backlog.md` 残留“格式迁移 / 冻结退役历史归档分叉”伪前提，并在 [final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md#L23-L25) 保留平文件旧日志转 SQLite 说明）；另一方面现行下游文档仍广泛将 `<= 320` 字节短向量上限、搜索默认暴露 `pending_organization`、`FRAME` 分阶段编排与 `ownward_information_use.py`、`OWNWARD_INFORMATION_USE_PATHS=v1`、Windows Codex 私有插件/`codex-configure`、两阶段终端 `ownward_forget_*` 及废弃 `navigation_cursors` 写为现行契约。
- **根因与依据：** 旧系统误导源与上下游扩散链见 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md#L67)（及 [L109-L110](core-memory-foundation-convergence.md#L109-L110)、[L368-L405](core-memory-foundation-convergence.md#L368-L405)）、[docs/README.md](../README.md#L31)、[requirements.md](../product/requirements.md#L37)（及 [L83](../product/requirements.md#L83)）、[information-control.md](../product/information-control.md#L18)（及 [L26](../product/information-control.md#L26)、[L34](../product/information-control.md#L34)、[L41](../product/information-control.md#L41)、[L46](../product/information-control.md#L46)）、[engineering-backlog.md](../workbench/engineering-backlog.md#L7)（及 [L20-L22](../workbench/engineering-backlog.md#L20-L22)）、[information-deletion-optimization.md](information-deletion-optimization.md#L336)（及 [L356](information-deletion-optimization.md#L356)）、[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L5)（及 [L17-L26](../delivery/first-version-delivery-definition.md#L17-L26)、[L50-L55](../delivery/first-version-delivery-definition.md#L50-L55)、[L64](../delivery/first-version-delivery-definition.md#L64)、[L78](../delivery/first-version-delivery-definition.md#L78)、[L92](../delivery/first-version-delivery-definition.md#L92)）、[overview.md](../architecture/overview.md#L80-L95)（及 [L106](../architecture/overview.md#L106)、[L114](../architecture/overview.md#L114)、[L126](../architecture/overview.md#L126)、[L161-L179](../architecture/overview.md#L161-L179)）、[embedding/README.md](../modules/embedding/README.md#L38-L42)、[information-change/README.md](../modules/information-change/README.md#L70-L85)、[information-control/README.md](../modules/information-control/README.md#L9-L51)、[information-use/README.md](../modules/information-use/README.md#L21-L26)、[prompts.md](../modules/information-use/prompts.md#L12-L34)、[retrieval/README.md](../modules/retrieval/README.md#L72)、[semantics/README.md](../modules/semantics/README.md#L62)、[graph-organization.md](../modules/semantics/graph-organization.md#L70-L82)、[storage/README.md](../modules/storage/README.md#L66)、[storage/architecture.md](../modules/storage/architecture.md#L67)、[bounded-runtime-design.md](../modules/storage/bounded-runtime-design.md#L34-L80)、[ingestion-and-derived-data.md](../modules/storage/ingestion-and-derived-data.md#L20-L107)（及 [L189-L194](../modules/storage/ingestion-and-derived-data.md#L189-L194)）、[final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md#L23-L25)、[information-use-exploration.md](../engineering/information-use-exploration.md#L7) 及 [README.md](../../README.md#L21-L140)。
- **目标状态：** 分两阶段零返工彻底斩断旧文档误导链——先在第 5 步一次性清净上游源头 **8 篇文档**（原样复用完全未受波及的 `future-capabilities.md`、`information-change.md`、`related-information.md` 3 篇已签净源内容，精准清除 `requirements.md`、`information-control.md`、`engineering-backlog.md`、`information-deletion-optimization.md` 4 篇中残留的跨代格式迁移/`sqlite_format = 3`/冻结退役分叉伪前提，并为历史已完成单 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md) 增补顶部归档止血声明明确其不再充当现行契约）；再在第 15 步对照双签冻结源码一次性同步校准全部下游架构、交付、模块、工程（含 `final-test-preparation-reuse.md` 与 `information-use-exploration.md`）、文档总入口 `docs/README.md` 与根 `README.md`，确保未发版前朝废词与旧机制全仓零残留。

### 16. 检索场景过滤（`contexts`）在多路召回、精确 ID 快径与一跳图扩展上全面失配，多场景长期积累下引发召回饿死、越界漏放与异场景种子污染 `[已核实]`

- **场景与实际偏离：** 对照 `§1.1` 与 `§1.2` 第 1–2 条，情境依赖的经验通过显式 `contexts` 或推导 `inferred_contexts` 绑定场景后，智能体传入 `contexts` 调用 `ownward_search` 本应精准召回兼容当前场景的候选并仅以合法场景命中做关联扩展；实际在多项目/多场景长期积累下存在三处断层：① 向量召回仅查 `organization_contexts` 而忽略显式 `lexical_contexts`（词法召回反之仅查 `lexical_contexts`，对象线索 `NameSource` 完全不滤场景），导致显式标有其他项目冲突场景的大量记录长驱直入占满 `candidateLimit` 候选堆并抬高阈值剪掉目标场景命中，最终在后置合并过滤时被整批剔除、造成语义/词法/对象召回饿死归零；② 精确资产 ID 检索快径直接跳过完整有效场景核对，把带有冲突 `inferred_contexts` 的记录越界漏放；③ 一跳图扩展在执行有效场景过滤**之前**即取前 4 名作为扩展种子，导致冲突场景记录挤占种子位并沿边把通用邻居及指向冲突场景的 `RelationEvidence` 污染进目标场景结果。
- **根因与依据：** 显式场景与推导场景分存两表（[lexical.go](../../internal/boundedstore/lexical.go#L431)、[organization.go](../../internal/boundedstore/organization.go#L468)、[effective_contexts.go](../../internal/boundedstore/effective_contexts.go#L40)），但召回阶段 [vectors.go](../../internal/boundedstore/vectors.go#L484) 仅调 `matchStoredContexts("organization_contexts")`（[context_filter.go](../../internal/boundedstore/context_filter.go#L50-L61) 对未声明键判兼容放行）、[lexical.go](../../internal/boundedstore/lexical.go#L939)（及 [L1152](../../internal/boundedstore/lexical.go#L1152)）仅核 `lexical_contexts`、[name_source.go](../../internal/boundedstore/name_source.go#L214-L258) 零场景过滤；且 [streaming_search.go](../../internal/core/streaming_search.go#L897-L906) 精确 ID 快径绕过 `MatchesEffectiveContexts`，[streaming_search.go](../../internal/core/streaming_search.go#L989-L1058)（及 [L1088-L1097](../../internal/core/streaming_search.go#L1088-L1097)）先做一跳 `NavigatePage` 扩展后做有效场景过滤。
- **目标状态：** 词法、向量、对象线索三路召回与精确 ID 快径在候选准入截断前统一按完整有效场景（显式覆盖同键推导）过滤，杜绝异场景候选占满 Top-K 饿死目标召回与越界漏放；一跳关系扩展严格限定在通过有效场景过滤的合法种子与兼容邻居之间执行。

### 17. `ownward_navigate` 缺单包字符预算且先倾泻重型节点线索致末尾 `edges` 易被截丢，并逐边重复全量落盘拷贝源正文 `[已核实]`

- **场景与实际偏离：** 智能体对高连接度核心资产调用 `ownward_navigate` 探索关联时，本应在受控单包字符预算内快速拿到核心关系边与精炼节点摘要，超预算时通过 `nav3:` 游标平滑续页；实际 `ownward_navigate` 无任何整包字符上限保护，在 JSON 中先全量输出全部 `nodes`（每个节点除摘要与无界场景外还倾泻最多 `24 × 384 = 9,216` 字符的内部检索线索 `cues`），最后才输出核心 `edges`（有据边还在 `evidence` 与 `grounded.meaning` 重复输出两遍无上限 `meaning`）——单次默认 50 条边导航即可突破十余万字符，在标准 MCP 宿主截断超长输出时直接截丢末尾整组 `edges`；同时服务端每处理一条有据边都新建并销毁一次 `streamingTexts`，将同一篇中心长资料正文从 SQLite 重复全量拷贝到临时文件并重算字符检查点最高达 100 次。
- **根因与依据：** [navigation.go](../../internal/boundedstore/navigation.go#L129-L132) 仅限条数（默认 50、上限 100）而无字符预算切页；[product.go](../../internal/contract/product.go#L137-L142)、[streaming_search.go](../../internal/core/streaming_search.go#L1507-L1532)、[streaming_result.go](../../internal/core/streaming_result.go#L193-L245) 与 [normalize.go](../../internal/semanticstream/normalize.go#L106) 将全量 `Cues` 塞入前置 `nodes` 并重复写出边说明；[streaming_graph.go](../../internal/core/streaming_graph.go#L188-L197) 与 [streaming_text.go](../../internal/core/streaming_text.go#L272-L310) 未跨同页多条边复用已打开的 `streamingTexts` 正文缓存。
- **目标状态：** 为 `ownward_navigate` 建立与 `ownward_search` 对齐的单包字符预算上限与 `nav3:` 按预算安全切页，精简节点冗余内部字段、消除有据边说明重复并优先保障核心 `edges` 完整交付；同次导航请求内跨多条边共享按资产复用的流式正文读取缓存，消除同源长文 `O(N)` 重复落盘拷贝。

### 18. 派生契约演进被全入口硬拒且 CLI 在线委托漏验守护版本致 `ownward rebuild` 失灵，同时持久格式契约错置为未发版 `v1 → v2` 跨代迁移包袱 `[已核实]`

- **场景与实际偏离：** 对照 `§1.1`、`§1.2` 第 4 条与 `§1.3` 第 4 条（及 [需求起点](../origin/user-requirements-original.md#L24)“信息与内核独立分离”），产品首发直接锁定单一干净的权威物理表结构 `sqlite_format = 1`（对非匹配格式直接报错拒开，不背负未发版跨代迁移包袱），而当内核演进引起派生契约（`derived_schema`、`derived_layout` 或 `vector_space`）变化时，必须支持在不损伤权威资产的前提下仅凭权威资产从零全量重建派生层；实际存在三重断路：① 只要 `store_compat.derived_schema` 变化（即使处于空派生状态），启动兼容判定、开库与备份恢复一律判为不可恢复硬拒（`ActionReject`），连离线 `ownward rebuild / backup` 都打不开，且 `rebuild` 在存在旧世代时强读旧 `organizations` 记录而缺纯权威从零重建路径；② 当旧版 `mcp-http` 守护尚在 15 分钟空闲保活期内时，CLI 在线委托 `discoverMatchingLiveService` 仅比对 `DataIdentity` 而漏验 `ServiceIdentity / CompositionIdentity`，导致升级新版二进制后运行 `ownward rebuild / maintain / backup` 会静默委托给旧守护按旧契约执行；③ 现行代码将 `CurrentSQLiteFormat` 设为 `2` 并在打开、恢复、组合清单与性能门禁中强耦合 `v1 → v2` 迁移状态机。
- **根因与依据：** ① [compat.go](../../internal/assembly/compat.go#L291-L295)（及 [L332-L336](../../internal/assembly/compat.go#L332-L336)）、[bounded.go](../../internal/assembly/bounded.go#L64-L69)、[compat.go](../../internal/boundedstore/compat.go#L1117-L1119)（及 [L1128-L1130](../../internal/boundedstore/compat.go#L1128-L1130)）与 [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L206-L208) 对 `derived_schema` 差异直接 `ActionReject` 硬拒，且 [streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L406-L432) 无条件解析旧世代 `organizations`；② [main.go](../../cmd/ownward/main.go#L588-L602)（及 [L757-L761](../../cmd/ownward/main.go#L757-L761)、[L921-L966](../../cmd/ownward/main.go#L921-L966)）`discoverMatchingLiveService` 未像 [shared_mcp.go](../../cmd/ownward/shared_mcp.go#L280-L291) 那样校验守护版本与组合身份；③ [compat.go](../../internal/boundedstore/compat.go#L24-L25)、[current-collaborative.json](../../manifests/compositions/v1/current-collaborative.json#L518-L519)（及 [L753](../../manifests/compositions/v1/current-collaborative.json#L753)）、[production_storage.go](../../internal/performance/production_storage.go#L404) 与 [verify.py](../../benchmarks/acceptance/suite/adapters/product_resource/verify.py#L612) 绑定 `sqlite_format == 2` 与跨代迁移链路。
- **目标状态：** 将本次定型的最终干净权威表结构直接定为首发 **`sqlite_format = 1`**（`CurrentSQLiteFormat = 1, MinSQLiteFormat = 1`），打开库与恢复 `.zip` 仅执行严格的 `sqlite_format == 1` 格式版本与结构完整性硬门禁；CLI 在线委托严格校验活动守护 `ServiceIdentity + CompositionIdentity`（版本失配时拒绝静默委托并提示先执行 `ownward stop`）；当权威契约匹配而 `derived_schema`、`derived_layout` 或 `vector_space` 演进时统一导向 `ownward rebuild`（备份恢复亦在剥离旧派生后刷新为当前兼容契约直接就绪），安全丢弃不兼容旧派生世代、仅凭权威资产从零重建全部词法与分窗保底向量。

### 19. 回环 `HTTPBridge` 仅设 4 槽零排队直返 `503` 触发连接器断连误杀同会话并发请求，且交付拒止直接拆断整条 stdio 会话 `[已核实]`

- **场景与实际偏离：** 标准 MCP 智能体单轮并行发起 `>= 5` 次工具调用或多智能体会话共享同一 `mcp-http` 守护时，本应有界排队平稳执行，且单笔请求因擦除屏障被交付门禁拦截时仅该笔返回错误而不影响同连接其他请求；实际存在三处传输与并发脆弱点：① `HTTPBridge` 对所有 `POST` 仅设 4 个并发槽且零等待直接返回 `HTTP 503`（连接器后台空闲组织在释放跨进程锁后发起 5 秒长轮询 `wait` 更会占满槽位饿死前台请求）；② 连接器未区分瞬时 `503` 忙状态与守护进程断连，一遇 `503` 立即触发重连并在建连后执行 `old.Close()`，直接强拆共享 `*mcp.ClientSession` 误杀同一 stdio 会话上其余正常执行中的在途调用；③ 流式管道在 `call.Expand`（含写出前 `VerifyDelivery` 拦截）报错时直接调用 `closeAll()` 掐断整条 stdio 读写管道，导致宿主整条 MCP 会话掉线。
- **根因与依据：** ① [http.go](../../internal/rpcstream/http.go#L28-L40) 使用 `make(chan struct{}, 4)` 非阻塞 `default` 秒拒 `503`，而 [organization_host.go](../../cmd/ownward/organization_host.go#L295-L299) 在释放 `machine.lock` 后阻塞调用 5 秒 `wait`（[organization_jobs.go](../../internal/boundedstore/organization_jobs.go#L239)）；② [connector_operation.go](../../cmd/ownward/connector_operation.go#L110-L118)（及 [L163-L176](../../cmd/ownward/connector_operation.go#L163-L176)）、[host_connector.go](../../cmd/ownward/host_connector.go#L72-L92)（及 [L136-L144](../../cmd/ownward/host_connector.go#L136-L144)）与 [organization_connector.go](../../cmd/ownward/organization_connector.go#L51-L77) 对任意错误重连并 `old.Close()`；③ [io.go](../../internal/rpcstream/io.go#L94-L105) 在单笔 `Expand` 拒止时直接执行 `closeAll()`。
- **目标状态：** 回环 `HTTPBridge` 改为绑定请求 `Context` 的有界排队准入（并与后台轮询隔离，前台永不被后台 `wait` 占槽饿死）；连接器仅在真实连接/传输断开时重连且不强拆仍有在途调用的活跃会话；单笔交付门禁拦截立即释放该调用临时缓冲并返回合法 JSON-RPC `isError: true` 结果帧，保持同条 stdio 会话完好不断连。

---

## 三、全局推进流程

### 3.1 审查标准

本标准用于审查并约束后续全流程推进；**主流程单与第 9–11 步过审定案后实化展开的代码执行批次图，均须经零背景子智能体与协作搭档对照以下五项独立审查全部显式签 `通过` 后方可进入执行（严禁主责方自审放行）**：

1. **全量资产起点纳管、零垃圾清盘与真机合龙终验。** 起点须完整纳管[第二节总账](#二全系统问题清单)、既有未闭环待办（原暂存 16 条工作待办、[first-three-modules-product-audit.md](first-three-modules-product-audit.md)、[temp-information-deletion-ux-issues.md](temp-information-deletion-ux-issues.md)、[engineering-backlog.md](../workbench/engineering-backlog.md)）、旧系统误导源任务单（[core-memory-foundation-convergence.md](core-memory-foundation-convergence.md) 与 [information-deletion-optimization.md](information-deletion-optimization.md) 统一增补归档收束声明止血，严禁留存双轨契约或反向误导前提）及挂起在途资产（`E:/Dev/ownward-info-deletion-task/{worktree,isolated-env}`：隔离工作树仅作只读白名单取料源、黑名单清零旧审批表字段/接口/状态及跨代迁移脏分支；核验仓内 `dist/isolated-vector-bundle/` 普通文件完整可用并明确既有暂存项处置）。终点须在**仓外净提取正式发布包 + 隔离 `--data-dir`** 上同时通过三道终验：① 首发 `sqlite_format = 1` 格式硬门禁、干净备份与锁内即刻恢复、`derived_schema` 从零流式 `rebuild`、`20,000` 条存储与派生比、`product_resource` 内存/并发时延硬门禁；② **零背景标准 MCP 客户端智能体（隔离空白工作区，仅配 `<extracted-release>/bin/ownward mcp --data-dir <isolated>` 与内建 `ownward_rules`，零测试脚本代劳、零源码提示）真机实操走通“沉淀长短经验—换词检索与长文篇内语义定位—局部精准修订—更正防误导—可逆移出降噪与找回—敏感片段与历史残余彻底擦除—跨轮 `basis` 核验”全链路体验验收**；③ 全仓未发版跨代迁移与前朝兼容遗产、死代码、死表字段、废弃钩子/虚拟工具、退役旧词及 `E:/Dev/ownward-info-deletion-task/` 整目录与临时分支 100% 清零，且现行实现与工程文档（含 [overview.md](../architecture/overview.md)、`modules/`、[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md)、[engineering-backlog.md](../workbench/engineering-backlog.md)、[final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md)、[information-use-exploration.md](../engineering/information-use-exploration.md)、[docs/README.md](../README.md)、`acceptance-system.md`、根 [README.md](../../README.md) 及历史任务单归档状态）一次同步核销到位。
2. **红线与正向体验双标尺、交审前反例自纠内环与代码双签。** 审视、设计与验收须在**死锁[§1 范围](#一核心目标与产品架构边界)半步不扩、保留已验证稳固底座**的前提下，**同时对照[§1.2 核心功能交付边界](#12-核心功能交付边界)（四大功能闭环完整顺滑、真正做好做优）与[§1.3 硬底线](#13-架构与体验硬底线一票否决门槛)（四条一票否决门槛）**，既绝底线硬伤也不放过工具拼凑、组/检/导/用质量不高、交互别扭或结构累赘的真问题（双向严禁扩新功能堆重机制与局部打补丁留缝合感）。任何执行产出步送交外审或终审前，主责方须先独立完成源码/原文倒查与反例证伪自审自纠至零已知缺口。独立审查按[3.2 节](#32-角色分工与推进规则)物理拆步，且真机试跑（第 18 步）、主责方核验（第 19 步）与搭档冷验终签（第 20 步）严格分步并全数挂载对应左退 `┤` 轨；零背景冷读盲审仅输入上游标准与被审成品（禁附作者辩解），每轮用完即止；凡触及生产代码的批次，均须依次通过“协作搭档源码与契约复核 → `ownward-代码架构师` 独立把关”并在同一冻结源码 SHA-256 指纹上双签（末批兼审跨批全仓结构内聚与全仓零死代码/零垃圾清盘）。
3. **上游一次净源止血、全局方案一次通盘定透审透、代码按真实耦合域精干直推（增量复用零叠床架屋）。** 问题总账封账后，**一次性成批洗净上游源头 8 篇文档**——包括只定“要什么”的 `docs/product/` 全 5 篇、[engineering-backlog.md](../workbench/engineering-backlog.md)，以及对两份历史/挂起任务单（[information-deletion-optimization.md](information-deletion-optimization.md)、[core-memory-foundation-convergence.md](core-memory-foundation-convergence.md)）统一增补顶部归档止血声明（未变动且已双签的文档原样复用有效指纹，仅增量修订与复核受波及篇目；仅描述现行落地实现的下游文档留至全部代码双签后一次校准，杜绝反复二改）。紧接着于动码前将《全局终局产品与架构总方案》直接写入本任务文档第四节（长期随任务留档，不另立散落临时文件，且不在流程中预设局部补丁或固定批次名目），基于封账后的完整 `§2` 总账在 `§1` 锁定范围内对核心系统做整体通盘设计——一次性定透最简正交工具集与内建规则、存/组/检/导/用/护/重建恢复全链路核心机制与 `20,000` 条资源预算、首发 `sqlite_format = 1` 统一存储表结构与格式硬门禁、跨代迁移及旧工作树白/黑名单清退边界，以及按定案后真实代码与表耦合域排定的零返工代码分批与预展开实施子图（确保前批不留无消费者空置死表、后批零回改前批契约与表结构），经三路并行同版严审通过后交用户一次定案总授权。代码阶段在基于 `develop` 新建且承接第 1–12 步净源改动的干净功能分支上，直接按审定的拓扑批次推进统一精干代码闭环，不再在批内重复重写长篇设计文档；开发与多轮审查期仅跑最小定向快测，正式构建与重型门禁统一留至收口后集中执行一次。
4. **结果导向死锁闭环：唯独立显式签 `通过` 方准出环，连败升轨严禁降标。** 任何审查/把关节点**仅准凭该独立审查角色针对最新同一版本（或同一冻结源码 SHA-256）显式签发的 `通过 / PASS` 结论勾选 `[x]`**——只要修订文本，多路并行审查的全部成员均须针对最新同一版本重签 `通过`；纯举证反驳未改文时，原退回方仍须复核并显式签 `通过`，**不限轮次持续循环直至最新终稿拿到明确 `通过` 且零真实未决缺陷为止；严禁主责方代签、援引说明单方跳过审查签收或改一次即混过关**。审查严禁脱离 `§1` 边界做同义挑刺或扩新功能；同一回退轨连续触发 2 次未收敛或实测推翻上游假设时，强制沿对应左轨退回上游深查根因更换更优架构/实现解法，**严禁调低预期、放宽指标或缩水 `§1` 产品体验承诺来凑过关**（确遇客观物理硬限制须改边界的，必须停机标 `（待用户确认）` 如实上报事实证据）。
5. **单步落盘无损续跑与最小化人工关口。** 严格按[闭环推进](../../.agents/skills/closed-loop-execution/SKILL.md)在推进与打回时即时原位落盘复选框、顶部进度行、轮次与核验依据（全程不改动轨道线条），确保中断或压缩后可零猜测续跑；全图仅在**第 12 步（全局终局总方案定案、建分支动码与既有暂存处置/废单清理总授权）**、触及改变 `§1` 边界/需求空白、及**第 21 步（终态收口提交与 Git 合入授权）**显式标 `（待用户确认）`，其余全程自治闭环推进到底。

### 3.2 角色分工与推进规则

1. **常驻与按需角色边界：**
   - **主责方（`antigravity-ownward-worker`）**：对项目全局质量、架构与效率负全责，负责排雷核实、全局产品与架构总方案设计、代码/文档实现、反例自审与实证核验（第 19 步）、定向快测及集中验收统筹；交审协作搭档时遵循[主责方交接单](../../.agents/skills/partner-owner/SKILL.md)，但**在审查放行权上严格服从 `§3.1` 第 4 条（任何争议与修改均须由审查方复核并显式签 `通过` 方可勾 `[x]`，严禁单方“记明理由继续推进”跳过签收）**。
   - **协作搭档（`codex-ownward-worker`，`01a09993-f7ba-7970-8a4a-1d03b4781a10`）**：负责上游净源一致性、架构卓越性与零返工分批、每批源码/契约复核、下游实现文档对齐、以及第 20 步最终发布产物冷验终签；严格遵循[审查方交接单](../../.agents/skills/partner-reviewer/SKILL.md)，只读把关并按事实严审至零真缺陷后显式签 `通过`。
   - **零背景冷读盲审子智能体（按需全新只读 `research` 子会话）**：专职第 4、6.1、10.1、10.2、16.1 步冷读盲审，仅输入上游标准与被审成品，单次用完即止、不跨轮复用。
   - **零背景真机标准 MCP 实测智能体（第 18 步专用隔离标准 MCP 客户端会话）**：与只读盲审子会话物理分离——运行在仓外新建空白工作区（隔离日常 `~/.ownward` 与仓库源码，严禁读写源码或使用测试胶水脚本），通过隔离 MCP 客户端配置仅挂载仓外净提取 `<extracted-release>/bin/ownward mcp --data-dir <isolated-data-dir>`，按真实标准宿主形态独立走通全链路交互并留存完整调用与回复实录（若所在宿主运行时客观无法直接挂载仓外动态配置，如实上报受阻并交用户在隔离客户端触发实测，严禁以自编脚本冒充真机体验）。
   - **项目代码架构师（`ownward-代码架构师`，常驻会话 `93e96d21-ec56-41fe-acf2-b13a1fc2f660`）**：项目级独立代码架构把关人，仅按自身角色准则对生产代码结构内聚度、模块边界、并发/异常一致性与长期维护负担独立把关（只读不改码，不以内部交接单干预其准则；任务结束后常驻保留、不归档销毁）。
2. **项目代码架构师精准介入时机与双签闭环：**
   - **第 1–13 步静默保洁：** 排雷核实、上游净源、全局总方案设计及审图定案期间，**一律不唤醒 `ownward-代码架构师`**。
   - **第 14 步代码阶段双节点唤醒与强制双签（末批兼审全仓零垃圾）：** 各代码批次通过协作搭档源码复核（`B<k>.3`）后，主责方无须等待用户中转，必须按双节点接入 `ownward-代码架构师`：① **职责唤醒（`B<k>.4`）**：先单独发送职责唤醒消息 `“回顾并牢记你的身份与职责，明确你关注的问题与职责边界。接下来交付任务时，严格遵循你的职责独立完成工作，不要被具体问题、局部细节或思路牵引偏离职责。”`（严禁同信夹带具体问题、代码差异或拟定修法），收到对方回信后勾选（同批紧邻返修若其上下文职责锚定未变可记明复用；间隔多轮或出现偏移迹象时重新执行职责唤醒）；② **提交把关（`B<k>.5`）**：再附回信会话 ID、工作分支与任务文档路径、已锁定总方案、冻结源码指纹及定向快测证据交其独立把关（不以内部交接单干预其准则；**最后一个代码批次一并把关全仓跨批整体结构内聚度与全仓死代码/死字段/废弃配置彻底清零**；若审查偏离本职退化为局部捉虫而漏做架构结构判断，退回 `B<k>.4` 重新唤醒重置焦点后重审）。凡架构问题打回返修均回 `B<k>.1` 修复重跑轻量快测，并须由搭档与架构师在最新**同一冻结源码 SHA-256 指纹**上重新显式双签放行（`B<k>.6`）。

### 3.3 动态推进流程单

以下主流程单与统一代码批次模板遵循[闭环推进](../../.agents/skills/closed-loop-execution/SKILL.md)、[§3.1 审查标准](#31-审查标准)与[§3.2 角色分工与推进规则](#32-角色分工与推进规则)，推进与回退均在此单原位落盘状态及依据，严禁跳步、合并勾选或无审查签收放行。

```text
当前所在：第 14 步 · B1.5（第 5 轮 · B1.3 已获搭档 R5 显式签通过，B1.4 已完成代码架构师职责唤醒归位，正在等待 B1.5 代码架构独立把关结论）

┌────────► [x] 1. 纳管全量起点资产并划定核心系统四切面全貌审视边界
│           │     冻结挂起 information-deletion-optimization.md、历史重整单 core-memory-foundation-convergence.md 与仓外
│           │     E:/Dev/ownward-info-deletion-task/{worktree,isolated-env}；纳管既有全部待办（原暂存 16 条工作待办、first-three-modules-product-audit.md、
│           │     temp-information-deletion-ux-issues.md、engineering-backlog.md）、全仓现行文档索引、当前 Git 暂存基线与 §2 总账；划定全覆盖四切面：
│           │     ① 对外工具契约、参数回执体验与内建规则、② 沉淀与多维语义组织质量、③ 混合检索/关系导航/篇内定位/来源核验与信息使用体验、④ 存量动态维护、干净首发存储/重建恢复与旧文档误导源。
│           │     依据：第 6 轮升轨校准 §1 未发版零跨代迁移边界，完成全仓 50+ 篇现行/历史文档与源码穿透排查，锁定 core-memory-foundation-convergence.md 等 15 篇误导扩散链
│           ▼
│     ┌──► [x] 2. 按四切面开展核心系统全貌体检并做反例自纠（初筛入账）
│     │     │     死锁 §1 范围半步不扩、已验证稳固底座保留不动；同时对照 §1.2 四大闭环做好做优要求与 §1.3 四条硬底线，全面审视现行/旧任务文档、生产源码与
│     │     │     删除工作树中的断路死账、工具拼凑、组/检/导/用质量短板、未发版跨代迁移与前朝废案兼容包袱及旧文档误导源，反例自查后补入 §2（严禁同义挑刺、凭空假设或超界扩新功能）。
│     │     │     依据：第 7 轮按 R6 盲审反馈补全 #1/#18（缺 CLI stop 与在线委托漏验守护版本）、#3/#14（semantic_work 长文跳过向量候选召回与 1+12 篇无预算倾泻）、#10（写路径 v1 三遍哈希、control 层 frozen/retired 与 streaming_preview.go 死代码）
│     │     ▼
│     │ ┌► [x] 3. 逐条回查一手源码与原文二次核实并去伪存真
│     │ │   │     脱离初筛印象逐条核查一手源码与原文，合并表象重复、剔除伪问题，确认成立的标注 [已核实] 并完成同源反例倒查（统一区分 HEAD@dd1f0c8 基线与当前工作区前序草稿锚点）。
│     │ │   │     依据：第 7 轮逐行核验 #1–#19 全部源码与文档锚点 100% 精准有效、基线口径一致（零错行、零表象重复、零误伤现役评测模块），全量标注 [已核实]
│     │ │   ▼
│     │ │  [x] 4. 零诱导独立盲审全貌体检完备度与去伪  （全新零背景冷读子智能体 · 每轮单用）
│     │ │   │     仅输入 §1（1.1–1.3）与 §2 总账（严禁附作者辩解），按标准智能体从首日到高频长期连续调用及未发版干净首发基线推演；
│     │ │   │     判据：死守 §1 边界，对照 §1.2 与 §1.3 核查四切面全貌审视无漏项（含断路死账、质量体验短板、前朝兼容赘肉与旧文档误导源）、未误动稳固根基、无伪问题或扩功能噪音；
│     │ │   │     唯全新盲审员针对最新同一版显式签“通过”且零真实未决缺陷方准打勾放行（禁主责方自放行、禁同义挑刺）。
│     │ │   │     依据：R7 全新零背景盲审员（6786572c-49f4-4766-9dfb-e0c29c6ba5eb）冷读 L1–L155（整文 SHA-256: 774350A4...）穿透全仓核验显式签“结论：通过”，#1–#19 零漏项零伪问题，正式封账
│     │ └───┤  未过（局部失实或表象重复，修后发回全新盲审重检至通过）
│     └─────┤  未过（切面漏扫、质量/体验短板遗漏或新发现真问题，回查补漏重走 3→4）
├───────────┤  未过（同轨连退 2 次未收敛或切面边界偏差，重划边界，严禁降标）
│           │
│           ▼  通过（问题总账正式封账）
│       ┌► [x] 5. 一次性成批洗净全部上游与误导源头文档并完成反例自审
│       │   │     对照 §1 与封账 §2，原样复用未受波及的 3 篇已双签上游文档（future-capabilities.md、information-change.md、related-information.md），
│       │   │     成批清除 requirements.md、information-control.md、engineering-backlog.md、information-deletion-optimization.md 中残留的跨代迁移/冻结分叉表述，
│       │   │     并为历史已完成单 core-memory-foundation-convergence.md 增补顶部归档收束与非现行契约止血声明（共 8 篇上游/源头文档，不提前改留待第 15 步同步的下游实现文档）；自审零缺口后送审。
│       │   │     依据：R3 按 08-owner-sheet-r3.md 单步落盘完成受波及 5 篇洗净与归档止血、保持未变动 3 篇原 SHA-256，405 处本地链接与 4 组反例自审通过
│       │   ├───┐  并行同版独立盲审（零诱导）
│       │   │   ├─► [x] 6.1 冷读盲审读者视角、零噪音与防错删  （全新零背景冷读子智能体 · 每轮单用）
│       │   │   │           判据：前朝迁移/冻结/审批污染前提与历史任务单归档止血清净、无废话负担、一次看懂、未错删持久化/并发/防误导有效约束；
│       │   │   │           唯盲审员针对最新全 8 篇显式签“通过”方准勾选（禁主责方自放行、禁同义挑刺）。
│       │   │   │           依据：R3 全新零背景盲审员（7955f662-0689-41a9-a9c1-3835582de67c）通读全 8 篇显式签“结论：通过”（0 项真问题）
│       │   │   ├─► [x] 6.2 独立复核上游需求一致性、闭环顺滑度与防双轨  （协作搭档 · 按审查方交接单）
│       │   │   │           判据：对照 §1.2/1.3，100% 兑现智能体原生本位与首发干净基线、长期连续调用无断路且与愿景哲学一致、backlog 与两份旧任务单无双轨误导残留；
│       │   │   │           唯搭档针对最新全 8 篇显式签“通过”方准勾选（禁扩功能与同义挑刺，未变动 3 篇直接复用 R2 核验结论）。
│       │   │   │           依据：R3 协作搭档（10-from-codex-step6-2-r3.md）独立核验全 8 篇最新 SHA-256 与 133 处内联链接显式签“结论：通过”（附记 #15 L128 行号偏移归入后续校准）
│       │   ├───┘
│       │   ▼
│       │  [x] 7. 同版汇合确认：6.1 与 6.2 在同一版上游净源文档上均显式签“通过”
│       │   │     判据：凡修改文档，6.1 与 6.2 均须针对同一最新终稿重签“通过”；纯反驳未改文时原退回方仍须复核签“通过”（严禁单方放行）；依据：6.1 R3（7955f662）与 6.2 R3（10-from-codex-step6-2-r3.md）在同一组 8 篇 SHA-256 上均显式签通过
│       └───┤  任一未过（修改或反驳后擦勾重审至均显式通过）
└───────────┤  未过（连退 2 次未收敛或触及上游切面边界，退第 1 步严查边界，禁降标）
            │
            ▼  通过
┌────────► [x] 8. 确立（或升轨重核）全局终局设计前提、硬约束与零垃圾准则
│           │     汇总已净源上游 8 文、封账 §2 总账及单库/预算/不可丢资产不变量；若因同轨连退 2 次或实测推翻假设升轨至此，须先深查根因补核影响面
│           │     并复用未变动有效证据后再更换更优架构/实现解法（严禁调低 §1.2/1.3 预期或缩水体验指标凑过关；遇客观物理硬限制须改边界的停机标（待用户确认））。
│           │     依据：B1.3 R4 升轨重核通过——保留 R1–R4 已验证有效成果，针对 R4-1..R4-3 将最后三处局部近似彻底更换为根因解法：① 删除 collectAssetPayloadsTx 与 collectRedactScrubPayloadsTx 内存切片及动态 IN (?,...) 拼参，asset/history/span_redact 三种擦除与 Curate 级联及 scrub_payloads 入队全部改为固定参数纯 SQLite 集合子查询（零 Go 切片、零 SQL 变量膨胀）；② 保留关系优先核验并原样保留仍唯一命中新正文的已接受 (prefix, exact, suffix)，邻文被编辑或直接调用 ExtractMinimalSelector 时改用按 UTF-8 字符边界对齐的指数倍增字节窗（0→16B→64B→…→全文首尾）流式消歧，彻底消除固定 256 字符上限；③ 对 writeDurableJSON 首份持久日志（restore.json 与 .init.json）建立基于严格结构+身份校验（DisallowUnknownFields + Archive==meta / validStoreID）的未发布临时日志核验晋升与清理闭环，贯穿 RestoreArchiveWithOptions、OpenDeployment 与 InspectDeployment，严禁按前缀盲删未知文件
│           ▼
│       ┌► [x] 9. 在本任务文档新增第四节一次性通盘定透《全局终局产品与架构总方案》、零返工分批与展开子图并自纠
│       │   │     在 §1 锁定范围内基于封账后完整 §2 做整体通盘设计（落盘本文第四节长期留档，不预锁局部补丁或固定批次名目，代码期不重写模块长篇设计）：
│       │   │     ① 整体收敛最简正交 MCP（12 工具）/ CLI（8 运维命令）工具集与内建协作规则（清退私有钩子/底层租约/虚拟评测工具与 migrate/export-drafts 噪音）；
│       │   │     ② 通盘理顺存/组/检/导/用/护/从零重建与干净备份恢复全链路核心机制及 20,000 条预算可行性（一次性根治 §2 全部入账问题与 R2 审查发现边界缺口）；
│       │   │     ③ 一次定型首发 sqlite_format = 1 统一存储表结构与格式硬门禁，列清旧 worktree 67+6 改动“白名单净取底座 / 黑名单清零旧审批与跨代迁移”及主仓前朝兼容清退清单；
│       │   │     ④ 按定案后的真实代码与表耦合域排定零返工代码分批（确保无前批空置死表且后批零回改前批契约/表结构）及套用下方模板预展开的批 1..N 子图；
│       │   │     送审前主责方须先拿高频连续调用与并发异常反例自审自纠至零已知缺口。
│       │   │     依据：第四节总方案（§4.2.4 已明确要求三类擦除有界物理清零、已接受记录与关系完整维护、空白或同备份未完结恢复归属续接）与分批子图零字节变动（相对 8eb7551 第四节 0 行差异），原样复用 R8 定稿
│       │   ├───┐  三路并行同版严审（零诱导 + 做好做优 + 零垃圾）
│       │   │   ├─► [x] 10.1 盲审核心闭环做好做优、连续高频体验与硬底线  （全新零背景冷读子智能体 · 每轮单用）
│       │   │   │            判据：死守 §1 范围，对照 §1.2/1.3 按首日到高频长期全链路推演——产品逻辑通透、工具极简正交、功能精准顺滑、无拼凑缝合感与死账/断路/宿主绑定；
│       │   │   │            唯盲审员针对最新版显式签“通过”方准勾选（禁主责方自放行、禁同义挑刺与扩功能）。
│       │   │   │            依据：R8 全新零背景盲审员（ffb6d622-efed-4760-9c9b-ee1a4ed179b6）冷读冻结终稿（SHA-256: 7604d33f...）显式签“结论：通过”（0 项未决问题）
│       │   │   ├─► [x] 10.2 盲审源头初衷、全量问题根除、零垃圾与防错删  （全新零背景冷读子智能体 · 每轮单用）
│       │   │   │            判据：100% 根除封账 §2 与删除/待办全部真问题、跨代迁移与工作树黑白名单彻底清净旧审批及前朝兼容死账、既有稳固底座与防复活/长尾能力零损伤；
│       │   │   │            唯盲审员针对最新版显式签“通过”方准勾选（禁同义挑刺）。
│       │   │   │            依据：R8 全新零背景盲审员（0842b333-275b-4cc4-bdd8-0f9fd4a38aac）穿透全仓源码与工作树核验冻结终稿（SHA-256: 7604d33f...）显式签“结论：通过”（0 项未决问题）
│       │   │   ├─► [x] 10.3 独立复核架构卓越性、预算可行性与零返工分批展开图  （协作搭档 · 按审查方交接单）
│       │   │   │            判据：架构极简内聚无冗余表/跨代迁移状态机、20,000 条预算可兑现、分批契合真实耦合域（无前批空置死表且后批零回改前批契约/表）、第 14 步展开子图闭合双签无碰撞；
│       │   │   │            唯搭档针对最新版显式签“通过”方准勾选（禁超界扩功能与同义挑刺）。
│       │   │   │            依据：R8 协作搭档（26-from-codex-step10-3-r8.md）独立核验冻结终稿（SHA-256: 7604d33f...）与 96 行拼轨显式签“结论：通过”
│       │   ├───┘
│       │   ▼
│       │  [x] 11. 同版汇合确认：10.1、10.2 与 10.3 在同一版第四节总方案上均显式签“通过”
│       │   │     判据：凡修订总方案，10.1/10.2/10.3 均须针对同一最新终稿重签“通过”；纯反驳未改文时原退回方仍须复核签“通过”（严禁单方放行）；依据：10.1 R8（ffb6d622）、10.2 R8（0842b333）与 10.3 R8（26-from-codex-step10-3-r8.md）在同一冻结指纹 7604d33f94808a10b5260e99b143e0da25117520ff0f4058a7124316be9befed 上全部显式签“结论：通过”
│       ├───┤  任一未过（修改或反驳后擦勾重审，不限轮次直至三路针对最新版均显式通过）
├───────────┤  未过（连退 2 次未收敛或暴露前提偏差，沿外轨升轨第 8 步更换更优解法，禁降标）
│       │   │
│       │   ▼  通过
│       │  [x] 12. 第四节总方案定案及建分支动码、既有暂存处置与废单清理总授权
│       │   │     向用户呈交过审第四节总方案、工作树黑白名单与代码分批，请示确认：总方案定案、基于 develop 建校准功能分支动码、既有暂存基线
│       │   │     （AGENTS.md/.agents/skills/docs）去留与旧暂存临时单取消暂存/清理授权（未获准前严禁动代码）。
│       │   │     依据：第四节总方案与分批边界零改动，复用用户“我同意；”总授权（无需二次打扰用户中转）
│       ├───┤  未过（用户要求调整第四节方案或分批，退第 9 步修订并重走第 10–11 步）
├───────────┤  未过（用户调整设计前提或边界，退第 8 步重核并重走第 9–11 步）
│       │   │
│       │   ▼  获用户定案与授权
│       │  [x] 13. 按授权清理暂存旧临时单及仓外废规约/旧迁移样本、备好向量包与干净编码分支并拼入第 14 步子图
│       │   │     依授权取消暂存并删除 first-three-modules-product-audit.md、temp-information-deletion-ux-issues.md，按授权处理既有暂存并清理仓外
│       │   │     isolated-env 中绑定旧审批的废规约与 baseline-v2 跨代迁移废样本；基于 develop 就地新建并切至校准功能分支（完整承接第 1–12 步净源改文与
│       │   │     既有 dist/isolated-vector-bundle/，仅在向量包缺失或拟变更模型/运行时时通过 cmd/ownward-bundle --model --runtime-archive 物化补齐），
│       │   │     跑通基线 ownward-composition verify 并保留旧 worktree 仅作第 1 批只读净取源；将第 11 步已过审的批 1..N 子图（空格开头行首 0–3 列替换为
│       │   │     `│ │ `，`├` 升轨行原样保留）拼入第 14 步末行 ▼ 下方。
│       │   │     依据：继续复用 feature/core-product-and-architecture-alignment 分支、完备向量包与展开的 B1..B4 子图
│       └───┤  未过（实化发现须调整批次划分，退第 9 步修订并重走第 10–12 步）
│           │
│           ▼
│ ┌──────► [ ] 14. 【动态展开区】按审定拓扑顺序推进各正交代码批次并完成同一冻结 SHA-256 双签
│ │         │     严格按第四节审定的批次顺序单步落盘推进（涉旧 worktree 复用批仅只读按白名单净取有效骨架、按黑名单彻底清零旧审批与跨代迁移死账）；
│ │         │     开发与多轮审查期仅跑最小定向快测（打回复用未变动有效证据）；每批经搭档源码复核后按双节点先单发职责唤醒消息待回信、再移交 ownward-代码架构师把关（末批兼审全仓内聚与全仓零垃圾），
│ │         │     直至双方在同一冻结源码 SHA-256 显式双签放行（前序第 1–13 步严禁唤醒代码架构师；待末批 BN.6 完成后一并回勾本顶层 14. 再入第 15 步）；
│ │         │     依据：已按第 11 步过审子图原位展开 B1..B4（待 B4.6 完成后回勾本顶层 14.）
│ │         ▼
│ │   ┌──► [x] B1.1 摸清批 1 受影响全链路、跨代迁移/死服务前置清退与 worktree 黑白名单边界（禁改坏正常链路）
│ │   │     │     核清删 migrate.go/forget.go/LegacyDigests/非流式 Server/hostmaterials（拆留 TestHostCheckBatchWaitingCost 并刷新全仓 LocalPrincipalV2）与拆留 D1/D2/D3 单测、contract 存储/控制/维护切片定型、首发 sqlite_format=1 全表与 boundedstore 全包存活 .go/*_test.go searchable_assets 可见性、update 结转关系豁免、o.state<>'retired' AND ==old_source_epoch 纪元结转、原件唯一锚点+裸串零残留门禁、两层剥离保墓碑 backup、无条件 15s 观测窗交付租约〔兼容空 action〕、离线跨派生 backup 与从零 rebuild、8 命令 CLI 及全包 Forget 单测同步清单；依据：R5 按第 8 步升轨结论与冷读倒查补齐 R4-1..R4-3、全态暂存擦除/禁发、writeDurableJSON 全切点核验清理及在线 rebuild 并发擦除快照中断全量 10 个代码/清单文件清单（lifecycle.go、assets.go、deployment_archive.go、deployment.go、compat.go、b1_counterexamples_test.go、streaming_product.go、streaming_rebuild.go、host_connector_test.go、current-collaborative.json，详见 collab/threads/20261207-core-alignment-b1-v2/13-owner-sheet-r5.md 第 3 步）
│ │   │     ▼
│ │   │ ┌► [x] B1.2 严格按清单成批完成批 1 改码、做透反例自纠与最小定向快测
│ │   │ │   │     一次性删净跨代迁移/非流式死服务并落地首发 sqlite_format=1 全包可见性与控制面；以无控制密钥首连验真、同批 A/B 重放防复活、远端已归档/已擦除下 update 结转关系零阻断、归档资产经 maintain/rebuild 保词法与向量且过交付门禁、先加外部更正暂停退役再 purge(history) 不复活已失效旧组织且不刷改已退役 o.state='retired' 行而正常有效 C/D 即刻过交付核验、邻文漂移下原件仍含裸串 S 拒止防漏清、Go 存储单测断言备份两层剥离无孤儿词法/关系、跨派生离线 backup 反例自纠至零缺口，跑通全仓 go build/test ./... 与 ownward-composition seal/verify；依据：R5 在保留 R1–R4 有效成果基础上，成批落地固定参数 SQLite 集合子查询擦除与级联（全态覆盖 payloads+reclaim_jobs 并在 Publish 禁发已入 scrub_payloads 暂存）、已接受 selector 原样流式保留+UTF-8 字符对齐指数字节窗无上限消歧、严格内容身份核验的首份未发布 restore.json/.init.json 与中途临时文件接续清理、以及在线 rebuild 并发擦除快照中断安全重试，跑通整包与搭档 overlay-r4.json 及 R5 全套反例，ownward-composition verify（27df560a48d0da3409a269bb638e913d56a4f7908f3324dd8f3f4a520431da45）通过
│ │   │ │   ▼
│ │   │ │  [x] B1.3 独立复核批 1 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
│ │   │ │   │     判据：对照第四节总方案与 §1.2/1.3，首发 sqlite_format=1 表列全有消费者无死列、跨代迁移与旧审批遗产 100% 清零、单批编译及备份恢复/从零重建/擦除屏障严密无回归；唯搭档针对同一冻结 SHA-256 显式签通过方可放行（禁同义挑刺与主责方自放行）
│ │   │ │   │     依据：R5（15-from-codex-b1-r5.md、review-evidence-r5.md）针对冻结提交 a35c649854cf1c0e22ceb07de488e95a76d74f25 与 316 文件源码 SHA-256 64bcd6b0da4c0af8c3da8c82d8c9759147b57bb0d6e3ff8cfa994eef1959f039（0 差异）及组合 27df560a48d0da3409a269bb638e913d56a4f7908f3324dd8f3f4a520431da45 独立跑通 17 项定向与回归实测（0 失败），显式签发“通过”
│ │   │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
│ │   ├─────┤  未过（漏查影响面或须改清单外位置；回 B1.1 补清单再重走）
├───────────┤  未过（B1.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │   │     │
│ │   │     ▼  通过
│ │   │ ┌► [x] B1.4 单发职责唤醒消息并待回信  （ownward-代码架构师）
│ │   │ │   │     仅发 §3.2 职责唤醒消息（禁附具体问题与改动细节），收到对方回信后勾选（同批紧邻返修且锚定未变可记明复用）
│ │   │ │   │     依据：首轮已由用户直接中断唤醒并确认职责归位（93e96d21 L264–266）；后续返修重审及 B2–B4 均由主责方先单发唤醒消息待回信
│ │   │ │   ▼  已获回信（再发回信会话 ID、工作分支与任务文档路径、锁定契约、冻结源码指纹及验证证据；不以内部交接单干预其准则）
│ │   │ │  [ ] B1.5 独立把关批 1 代码架构、并发边界与内聚度  （ownward-代码架构师）  ← 正在做
│ │   │ │   │     判据：按代码架构师准则把关首发纯净权威存储、直通维护级联屏障、从零派生重建与守护分权控制面的结构内聚、锁序与异常一致性；唯架构师针对同一冻结 SHA-256 显式签通过方可出环
│ │   │ │   │     依据：已投递 17-to-architect-b1-review-r1.md（冻结提交 a35c6498 / 316 文件源码 SHA-256 64bcd6b0...），待按本职回传架构把关结论
│ │   │ └───┤  审查偏离本职层级（如退化为局部捉虫而漏做本职架构结构判断）：回 B1.4 重新唤醒重置焦点后重审
│ │   └─────┤  未过（架构或影响面偏差；回 B1.1 从根源修复后重走 B1.2→B1.3→B1.4→B1.5 重签同一最新冻结 SHA-256）
├───────────┤  未过（B1.5 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │         │
│ │         ▼  双签通过
│ │        [ ] B1.6 登记批 1 冻结源码 SHA-256 双签指纹并交接批 2
│ │         │     判据：搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
│ │         ▼
│ │   ┌──► [ ] B2.1 摸清批 2 <=320B 流式保底向量、连续前缀语义契约内化、守护内组织执行器挂载与外置库退场清单
│ │   │     │     核清适配 llama-server 512 token 的 UTF-8 边界 <=320B 流式累加保底向量（<=40,960 B 无跳段扫描、按 searchable_assets 独立补向量、512 KiB 子预算与单组织单向量）、OrganizationState 三态状态（含 SubmissionUncertain 落 local_vector_ready+error 出队）去刷屏、连续前缀 covered_end_rune（跳页不推进、换 token 重置前缀保额度）+inferred_contexts 内化、shared_mcp/host_connector 挂载守护内执行器并删 journal（适配 runtime_test）/organization* 全 11 文件（拆留 L62-108）/codexplugin/openai+assembly.Organized 及 core（含 streaming_rebuild_test）/assembly/mcpserver（含 server.go）/ownward-frontier 整包单测同步清单；依据：待启动
│ │   │     ▼
│ │   │ ┌► [ ] B2.2 严格按清单成批完成批 2 改码、做透反例自纠与最小定向快测
│ │   │ │   │     一次性成批落地批 2 代码并清退外置 execution.sqlite/codexplugin/assembly.Organized；以 40,848 B 全中文长文不拆字符不超 512 token、空派生恢复无外部组织器自动补全存量与新写保底向量、丢包同 request_id 重领保前缀不扣额、三页目标跳取首尾或换新 token 接管未补齐中间页拒收 complete、SubmissionUncertain 落 local_vector_ready 出队反例自纠至零缺口，跑通全仓 go build/test ./...（覆盖 core、organization、assembly、mcpserver、cmd/ownward、ownward-frontier 与 releasebundle 全部单测）与 ownward-composition seal/verify；依据：待启动
│ │   │ │   ▼
│ │   │ │  [ ] B2.3 独立复核批 2 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
│ │   │ │   │     判据：对照第四节总方案与 §1.2/1.3，<=320B 分窗严守 512 token 与 512 KiB/20,000 条预算、崩溃重领持久限额严密、无外部组织器零刷屏、公开语义契约自足且零宿主私绑；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
│ │   │ │   │     依据：待启动
│ │   │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
│ │   ├─────┤  未过（漏查影响面或须改清单外位置；回 B2.1 补清单再重走）
├───────────┤  未过（B2.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │   │     │
│ │   │     ▼  通过
│ │   │ ┌► [ ] B2.4 单发职责唤醒消息并待回信  （ownward-代码架构师）
│ │   │ │   │     仅发 §3.2 职责唤醒消息（禁附具体问题与改动细节），收到对方回信后勾选（同批紧邻返修且锚定未变可记明复用）；依据：待启动
│ │   │ │   ▼  已获回信（再发回信会话 ID、工作分支与任务文档路径、锁定契约、冻结源码指纹及验证证据；不以内部交接单干预其准则）
│ │   │ │  [ ] B2.5 独立把关批 2 代码架构、预算边界与内聚度  （ownward-代码架构师）
│ │   │ │   │     判据：按代码架构师准则把关流式分窗保底向量、公开语义契约与守护内组织执行器的策略解耦、内存/调用预算边界与并发一致性；唯架构师针对同一冻结 SHA-256 显式签通过方可出环
│ │   │ │   │     依据：待启动
│ │   │ └───┤  审查偏离本职层级（如退化为局部捉虫而漏做本职架构结构判断）：回 B2.4 重新唤醒重置焦点后重审
│ │   └─────┤  未过（架构或影响面偏差；回 B2.1 从根源修复后重走 B2.2→B2.3→B2.4→B2.5 重签同一最新冻结 SHA-256）
├───────────┤  未过（B2.5 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │         │
│ │         ▼  双签通过
│ │        [ ] B2.6 登记批 2 冻结源码 SHA-256 双签指纹并交接批 3
│ │         │     判据：搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
│ │         ▼
│ │   ┌──► [ ] B3.1 摸清批 3 写改回执/局部修订、统一场景与三态检索、逐边续页导航、同窗续扫定位与有界扩读清单
│ │   │     │     核清同批定型 contract/{product,information_change}.go 终态读写检导 DTO、写改紧凑回执（含可选 clarifications/has_unshown_clarifications 严格闭环 basis）、update.patches 流式修订与 part=1 选择器重提/保 part=0、全 5 路有效场景+三态 scope（archived 禁直用/禁签 basis/空查询 srch2: 键集连续翻页）+空派生一跳扩展、navigate 单条封顶保每页>=1 边与 nav3: 48k 切页+共享缓存、evidence_search [cursor,scanned_end_byte) 同窗 600 ms 续扫 RRF、evidence_read clarifications<=16k+首项超限截断前进+错误隔离、read 原件独立分页、informationcontrol/core/mcpserver（含 server.go 与 streaming_schema_test）/assembly/cmd/ownward（含 main_test）/ownward-frontier 整包同步及 rules v6；依据：待启动
│ │   │     ▼
│ │   │ ┌► [ ] B3.2 严格按清单成批完成批 3 改码、做透反例自纠与最小定向快测
│ │   │ │   │     一次性成批落地批 3 终态读写检导 DTO 与流式实现；以跨会话并发挂入外部更正后执行 patches 更新必在回执显式返回 clarifications 绝不被后续 check 静默吞没、冲突场景防饿死、逾百条归档空查询 srch2: 翻页到底且禁签 basis、patches 改邻文后元数据更新零锁死、首项超 48k 导航与证据读取前进零死循环、200 KiB 长文文首高频词法噪声下文末同义段经同窗 RRF 续扫精准命中、批量证据单条失效隔离与已归档分段/原件读取反例自纠至零缺口，跑通全仓 go build/test ./...（含 informationcontrol、core、mcpserver、assembly、cmd/ownward、ownward-frontier）与 ownward-composition seal/verify；依据：待启动
│ │   │ │   ▼
│ │   │ │  [ ] B3.3 独立复核批 3 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
│ │   │ │   │     判据：对照第四节总方案与 §1.2/1.3，写改检导用核全链路精准顺滑、Schema DTO 对齐、分页续扫与错误隔离严密、未回改 B1–B2 表结构及控制/维护/语义底层契约；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
│ │   │ │   │     依据：待启动
│ │   │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
│ │   ├─────┤  未过（漏查影响面或须改清单外位置；回 B3.1 补清单再重走）
├───────────┤  未过（B3.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │   │     │
│ │   │     ▼  通过
│ │   │ ┌► [ ] B3.4 单发职责唤醒消息并待回信  （ownward-代码架构师）
│ │   │ │   │     仅发 §3.2 职责唤醒消息（禁附具体问题与改动细节），收到对方回信后勾选（同批紧邻返修且锚定未变可记明复用）；依据：待启动
│ │   │ │   ▼  已获回信（再发回信会话 ID、工作分支与任务文档路径、锁定契约、冻结源码指纹及验证证据；不以内部交接单干预其准则）
│ │   │ │  [ ] B3.5 独立把关批 3 代码架构、流式内存边界与内聚度  （ownward-代码架构师）
│ │   │ │   │     判据：按代码架构师准则把关流式读写改、多路场景/生命周期过滤、逐边有界导航与可续扫篇内定位的模块正交性、有界内存与错误语义；唯架构师针对同一冻结 SHA-256 显式签通过方可出环
│ │   │ │   │     依据：待启动
│ │   │ └───┤  审查偏离本职层级（如退化为局部捉虫而漏做本职架构结构判断）：回 B3.4 重新唤醒重置焦点后重审
│ │   └─────┤  未过（架构或影响面偏差；回 B3.1 从根源修复后重走 B3.2→B3.3→B3.4→B3.5 重签同一最新冻结 SHA-256）
├───────────┤  未过（B3.5 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │         │
│ │         ▼  双签通过
│ │        [ ] B3.6 登记批 3 冻结源码 SHA-256 双签指纹并交接批 4
│ │         │     判据：搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
│ │         ▼
│ │   ┌──► [ ] B4.1 摸清批 4 默认 12 工具分轨、跨进程连续交付租约与双桥排队传输、Python/Go 残余清盘与套件同轨清单
│ │   │     │     核清 /mcp（12 工具）与 /mcp/semantic（4 工具）分轨、双 HTTPBridge 排队（计入 streamjson 128 KiB 缓冲与 foregroundWaiters 礼让）、连接器按传输断连重连与引用计数退役、rpcstream/{http,client,scope,io}.go 接线 B1 四动作连续租约（消除 runtime/stream-* 明文空窗、5s 心跳与无条件 15s 观测窗）、清退 systemmetrics/RunIO/Python 死脚本单测、更新 support/ownward_mcp.py（semantic_client+curate/purge）、封存 fixtures/kernel_iteration_v2 并收齐全部 kernel_iteration*/longmemeval_s/acceptance/suite（含 adapters/{core,product,product_resource}/{verify,test_verify}、test_product_replay、test_ownward_mcp_transport）清单；依据：待启动
│ │   │     ▼
│ │   │ ┌► [ ] B4.2 严格按清单成批完成批 4 改码与清盘、做透反例自纠与最小定向快测
│ │   │ │   │     一次性成批落地批 4 传输分轨、连续交付租约接线、残余死代码/Python 外挂净除、ownward_mcp.py 双端点客户端、历史 V2 夹具解耦与全套件同轨对齐；以高并发排队叠加后台满载零 503 零误断、阻塞写下“先无清理重启守护→首次 5s 心跳前提交新 purge”不早报 completed、reverify 前撤回删暂存返 isError:true 帧且 reverify 后写完帧再结案、全仓 go build/test ./... 及 benchmarks/{support,longmemeval_s,acceptance/suite}（含全部 kernel_iteration* 与 adapters/{core,product,product_resource}）Python unittest 全绿反例核验至零缺口；依据：待启动
│ │   │ │   ▼
│ │   │ │  [ ] B4.3 独立复核批 4 源码、全仓零垃圾清盘与评测同轨对齐  （协作搭档 · 按审查方交接单）
│ │   │ │   │     判据：对照第四节总方案与 §1.2/1.3，默认 12 工具面板纯净正交、跨进程交付租约与帧分界严密、跨代迁移/死代码/外置库/私有钩子/评测虚拟工具 100% 清零且跨批零冲突；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
│ │   │ │   │     依据：待启动
│ │   │ └───┤  未过（局部代码/清盘遗漏或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
│ │   ├─────┤  未过（漏查影响面或须改清单外位置；回 B4.1 补清单再重走）
├───────────┤  未过（B4.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │   │     │
│ │   │     ▼  通过
│ │   │ ┌► [ ] B4.4 单发职责唤醒消息并待回信  （ownward-代码架构师）
│ │   │ │   │     仅发 §3.2 职责唤醒消息（禁附具体问题与改动细节），收到对方回信后勾选（同批紧邻返修且锚定未变可记明复用）；依据：待启动
│ │   │ │   ▼  已获回信（再发回信会话 ID、工作分支与任务文档路径、锁定契约、冻结源码指纹及验证证据；不以内部交接单干预其准则）
│ │   │ │  [ ] B4.5 独立把关批 4 及跨批全仓整体架构内聚度与零垃圾收口  （ownward-代码架构师 · 末批兼审全仓零垃圾）
│ │   │ │   │     判据：按代码架构师准则把关传输/接入层并发与帧完整性，并通盘审查 B1–B4 跨批全仓模块边界内聚度及跨代迁移/死代码/死字段/外置状态库/垃圾配置彻底清零；唯架构师针对同一冻结 SHA-256 显式签通过方可出环
│ │   │ │   │     依据：待启动
│ │   │ └───┤  审查偏离本职层级（如退化为局部捉虫而漏做本职架构结构判断）：回 B4.4 重新唤醒重置焦点后重审
│ │   └─────┤  未过（架构、跨批内聚或清盘偏差；回 B4.1 或对应上游从根源修复后重签同一最新冻结 SHA-256）
├───────────┤  未过（B4.5 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
│ │         │
│ │         ▼  双签通过
│ │        [ ] B4.6 登记末批冻结源码 SHA-256 双签指纹并回勾顶层第 14 步转入第 15 步
│ │         │     判据：搭档与 ownward-代码架构师均在末批最新同一冻结源码 SHA-256 上显式双签通过，全仓代码定型冻结；依据：待启动
│ │         ▼  交接第 15 步（同步回勾顶层 [x] 14.）
│ │ ┌────► [ ] 15. 一次性同步校准下游现行实现与工程文档、刷新文档总入口并完成未发版废词零残留自纠
│ │ │       │     对照末批双签冻结源码，一次性同步更新 overview.md、docs/modules/*、first-version-delivery-definition.md、engineering-backlog.md（核销已完成项与刷新基线）、
│ │ │       │     final-test-preparation-reuse.md（移除旧平文件日志转 SQLite 说明）、information-use-exploration.md、docs/README.md（将本单列为活跃任务并将两份历史单归入已收束阶段档案）、
│ │ │       │     受波及的 acceptance-system.md 与根 README.md；校验全仓链接 100% 有效、已清退跨代迁移/草稿导出/冻结分叉/桌面壳/审批/评测虚拟工具旧词在现行文档零残留，完成自查纠错。
│ │ │       │     依据：待启动
│ │ │       ├───┐  并行同版独立审查
│ │ │       │   ├─► [ ] 16.1 冷读盲审读者视角、零噪音与防错删  （全新零背景冷读子智能体 · 每轮单用）
│ │ │       │   │            判据：清晰自足无废话负担、未错删系统不变量与接口契约细节；唯盲审员针对最新版显式签“通过”方准勾选（禁同义挑刺与主责方放行）。
│ │ │       │   │            依据：待启动
│ │ │       │   ├─► [ ] 16.2 独立核对文档与双签冻结源码 100% 一致  （协作搭档 · 按审查方交接单）
│ │ │       │   │            判据：对照冻结源码反查工具、首发 sqlite_format=1 表结构、从零 rebuild 边界、8 命令 CLI、验收与索引 100% 一致且零前朝过时词残留；唯搭档针对最新版显式签“通过”方准勾选。
│ │ │       │   │            依据：待启动
│ │ │       ├───┘
│ │ │       ▼
│ │ │      [ ] 17. 同版汇合确认：16.1 与 16.2 在同一版下游文档上均显式签“通过”
│ │ │       │     判据：凡修订文档，16.1 与 16.2 均须针对同一最新终稿重签“通过”；纯反驳未改文时原退回方仍须复核签“通过”（严禁单方放行）；依据：待启动
│ │ ├───────┤  任一未过（仅文档/索引或反驳；修改后擦勾重审至均显式通过）
│ ├─────────┤  未过（16.2 查出冻结源码违反契约无法绕过，退第 14 步修码双签后同步重走第 15–17 步）
├───────────┤  未过（文档至代码链连退 2 次未收敛，沿外轨升轨第 8 步，禁降标）
│ │ │       │
│ │ │       ▼  通过
│ │ │      [ ] 18. 单次集中构建正式发布包、全量隔离门禁与隔离配置真机标准 MCP 全链路试跑
│ │ │       │     先做受限资源小样本测算并设硬超时，在同一冻结源码+文档上集中运行：gofmt、go mod verify、go vet/test/build、ownward-composition verify、
│ │ │       │     Python 套件自检（若修改嵌入/运行时再按 --model --runtime-archive 运行 cmd/ownward-bundle，否则复用已验证向量包）并执行 cmd/ownward-release --build；
│ │ │       │     在仓外净提取发布包 + 隔离 --data-dir 跑通首发 sqlite_format=1 格式门禁与干净备份/恢复、derived_schema 从零 rebuild、cmd/ownward-production-storage（20,000 条）、product_resource/verify.py（external_api_calls=0）；
│ │ │       │     并在隔离空白工作区配置仅挂载 <extracted-release>/bin/ownward mcp --data-dir <isolated> 的标准 MCP 客户端（零源码、零测试脚本），由零背景智能体走通全链路体验并留存完整实录。
│ │ │       │     依据：待启动
│ │ │       ▼
│ │ │      [ ] 19. 主责方诚实核验第 18 步全量门禁回执与真机 MCP 体验实录
│ │ │       │     判据：对照 §1.2/1.3 逐项核对编译、首发格式门禁与备份恢复/从零重建、20,000 条/内存门禁与零背景标准智能体真机全链路实录（选工具直观、零断路、换词/定位/局部改写/更正/移出找回/彻底擦除/核验全通），
│ │ │       │     存在任何真缺陷、脚本替代或实录未达标严禁流转第 20 步，必须先沿左轨退第 14/15 步改透重签再集中复验；依据：待启动
│ │ ├───────┤  未过（仅下游文档或内建规则表述瑕疵；回第 15 步重修审查后集中复验）
│ ├─────────┤  未过（代码、工具契约或真机体验未达标；回第 14 步修码重签后同步再集中复验）
├───────────┤  未过（实测推翻契约/容量假设或同轨连退 2 次；沿外轨升轨第 8 步更换解法，禁降标）
│ │ │       │
│ │ │       ▼  通过（实证齐备且自审无瑕）
│ │ │      [ ] 20. 协作搭档独立冷验终签与全局零垃圾合龙裁决  （协作搭档 · 按审查方交接单）
│ │ │       │     判据：在同一冻结正式发布包、门禁回执与零背景智能体真机实录上独立冷验，对照 §1.2/1.3 实证核心功能好用做优、零回归、零文档偏差、
│ │ │       │     全仓死代码/死字段/垃圾配置彻底清零且达标预算门禁；唯搭档显式签“通过 / PASS”方准出环（禁同义挑刺，严禁主责方自放行或降标过关）。
│ │ │       │     依据：待启动
│ │ └───────┤  未过（仅文档或索引瑕疵；修后重走第 15–19 步集中复验至显式通过）
│ └─────────┤  未过（局部代码或真机体验瑕疵；回第 14 步修码重签并经第 15–19 步集中复验至显式通过）
└───────────┤  未过（实测推翻上游契约、容量或架构假设或连退 2 次；沿外轨退第 8 步深查根因更换更优解法，禁降标）
            │
            ▼  通过（合龙双签终验放行）
           [ ] 21. 核销 §2 总账与演进待办、呈交终验实证并请示文档收口与 Git 合入授权  （待用户确认）
            │     逐条核销 §2 与 engineering-backlog.md 对应待办全闭环；向用户呈交冻结 SHA-256 与全部实测（含零背景智能体真机实录），请示授权：清空 work-todos.md
            │     分割线下方并复原空置提示、勾选终态后提交并以 --ff-only 合入本地 develop、彻底清理 E:/Dev/ownward-info-deletion-task/ 全目录与临时分支。
            │     依据：待启动
            ▼  获用户 Git 授权
           [ ] 22. 清空待办下方并提交收口、--ff-only 合入主线、主工作区构建冒烟与全资源彻底收尾
                  判据：先依授权复原 work-todos.md 分割线下方空置提示（严禁改第 1–10 行）及勾选本单终态后提交，再切回并 --ff-only 合入本地 develop（未经单独 push 授权绝不推送远端）；
                  按 README.md 在主工作区构建最新正式产物并在隔离 --data-dir 冒烟确认可用；停净守护与子进程，按 temporary-resource-cleanup.md 彻底删除 E:/Dev/ownward-info-deletion-task/
                  整目录（含旧 worktree 与 isolated-env）、仓外提取/临时构建目录及临时功能分支（保留常驻 ownward-代码架构师），核实主工作区与 git status 洁净零垃圾残留。
                  依据：待启动
```

**统一代码批次执行模板（第 9 步按耦合拓扑预展开并过审，第 13 步按批次顺序依次拼入第 14 步末行 `▼` 下方；拼入时将模板空格开头行的行首第 `0–3` 列空格**替换为**主单贯穿轨 `│ │ `〔严禁额外前插〕，以 `├` 开头的第 0 列升轨行原样保留直连主单第 8 步外轨，模板第 6/8 列回退轨与第 12 列主干即与第 14–15 步原位零碰撞贯通）：**

```text
      ┌──► [ ] B<k>.1 摸清本批受影响全链路、黑白名单边界与回归清单（禁改坏正常链路）
      │     │     对照已定稿第四节总方案核清本批读写/接口/表与测试影响面（涉旧 worktree 复用批严格核对只读白/黑名单净取与清零边界）；依据：待展开
      │     ▼
      │ ┌► [ ] B<k>.2 严格按清单成批改码、做透反例自纠与最小定向快测
      │ │   │     先通读高效工作方法并一次性成批改码；随后主责方须先以并发/边界/异常反例独立自审自纠至零已知缺口，跑通受影响定向快测与静态/组合校验后再送外审；依据：待展开
      │ │   ▼
      │ │  [ ] B<k>.3 独立复核源码、契约与反例快测  （协作搭档 · 按审查方交接单）
      │ │   │     判据：对照第四节总方案与 §1.2/1.3，修复完备零残留死代码/旧审批死字段、未改坏正常链路且反例快测成立；唯搭档针对同一冻结 SHA-256 显式签通过方可放行（禁同义挑刺与主责方自放行）
      │ │   │     依据：待展开
      │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
      ├─────┤  未过（漏查影响面或须改清单外位置；回 B<k>.1 补清单再重走）
├───────────┤  未过（B<k>.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
      │     │
      │     ▼  通过
      │ ┌► [ ] B<k>.4 单发职责唤醒消息并待回信  （ownward-代码架构师）
      │ │   │     仅发 §3.2 职责唤醒消息（禁附具体问题与改动细节），收到对方回信后勾选（同批紧邻返修且锚定未变可记明复用）；依据：待展开
      │ │   ▼  已获回信（再发回信会话 ID、工作分支与任务文档路径、锁定契约、冻结源码指纹及验证证据；不以内部交接单干预其准则）
      │ │  [ ] B<k>.5 独立把关代码架构、并发边界与内聚度  （ownward-代码架构师 · 末批兼审全仓零垃圾）
      │ │   │     判据：按代码架构师准则把关结构内聚、模块边界、并发/异常一致性与长期维护性（末批一并把关全仓跨批整体内聚度及死代码/死字段/垃圾配置彻底清零）；唯架构师针对同一冻结 SHA-256 显式签通过方可出环
      │ │   │     依据：待展开
      │ └───┤  审查偏离本职层级（如退化为局部捉虫而漏做本职架构结构判断）：回 B<k>.4 重新唤醒重置焦点后重审
      └─────┤  未过（架构或影响面偏差；回 B<k>.1 从根源修复后重走 B<k>.2→B<k>.3→B<k>.4→B<k>.5 重签同一最新冻结 SHA-256）
├───────────┤  未过（B<k>.5 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
            │
            ▼  双签通过
           [ ] B<k>.6 登记本批冻结源码 SHA-256 双签指纹并交接下游
            │     判据：搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待展开
            ▼  交接下一批（末批完成后回勾顶层 14. 并直通第 15 步）
```

---

## 四、全局终局产品与架构总方案与拓扑分批

本节在[第一节边界与硬底线](#一核心目标与产品架构边界)锁定范围内，对照上游与源头止血 8 篇文档及[第二节 19 项问题总账](#二全系统问题清单)，一次性定透核心系统的对外契约、全链路核心机制、首发 `sqlite_format = 1` 统一存储表结构与从零重建边界、挂起工作树黑白名单及零返工拓扑分批，作为第 13–20 步编码、双签与终验的唯一工程基准。

### 4.1 极简正交对外契约与内建协作规则（根治 `#1, #2, #5, #6, #7, #10, #11, #13`）

#### 4.1.1 默认产品工具面（`/mcp` 与默认 `ownward mcp`：12 个静态注解正交工具）

彻底清除侵入常规智能体面板的宿主私有钩子（`ownward_host_event`）、按需触发包装（`ownward_organize`）、底层语义租约四工具、两阶段人工确认（`ownward_forget_*`）、在途 5 工具维护碎片、与读取能力重叠的独立 `ownward_status`、以及退役输入/输出废字段（MCP 侧 `organization_mode` 与 `kind`）。默认 `/mcp`（含 `/mcp/stream`）与 `ownward mcp` stdio 连接器仅暴露以下 **12 个职责互斥、静态注解准确的核心工具**：

| 序号 | 工具名 | 静态注解（`RO / Destructive / Idempotent`） | 核心入参契约 | 核心输出回执契约 | 根治问题 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | `ownward_rules` | `true / false / true` | 无参数 | 返回 `version: "ownward.product-rules/v6"` 与精炼内建协作规则全文（统一覆盖查用、检索取证、跨轮核对、主动沉淀与动态维护） | `#2, #5, #6` |
| 2 | `ownward_create` | `false / false / false` | `content`（必填非空）、`contexts?`、`explicit_relations?`、`source?`、`client_operation_id?`（移除 `organization_mode`、`kind`） | 紧凑回执：`{id, revision, created_at, contexts?, organization: {status}, clarifications?, has_unshown_clarifications?, basis?}`（**零正文回显，含 JSON 元数据整包 ≤48,000 字符，优先 ID、修订与状态；超预算的可选语境从 `read` 补取**；无更正时 `clarifications` 省略零开销，含自指 `$self` `qualifies` 时内联 `<= 16,000` 字符并在未截断时签发全文 `[0, total_runes]` `basis`） | `#2, #6, #11` |
| 3 | `ownward_create_batch` | `false / false / false` | `items`（`1..20` 条，单条结构同 `ownward_create`）、`client_operation_id?` | `results: [{result?: {id, revision, created_at, contexts?, organization: {status}, clarifications?, has_unshown_clarifications?, basis?}, error?}]`（零原文回显，先为 1–20 个结果各保留身份、修订、状态或有界错误。全包 ≤48,000 字符，依剩余空间内联可选语境/更正，省略更正的项独立标记并扣住 `basis`，按 §4.2.3 续读） | `#2, #6, #11` |
| 4 | `ownward_update` | `false / false / false` | `id`、`expected_revision`、互斥正文变更（整篇覆盖 `content?: string` **或** 局部精准修订 `patches?: [{selector?: {exact, prefix?, suffix?}, start_rune?: int, end_rune?: int, replacement: string}]`，`1..16` 处不重叠区间；二者均省略时仅改元数据并完整流式结转原 `part=0` 正文分块）、`keep_original?: bool`、`contexts?`、`explicit_relations?`、`source?`、`client_operation_id?` | 紧凑回执：`{id, revision, updated_at, contexts?, organization: {status}, clarifications?, has_unshown_clarifications?, basis?}`（含全部可选字段整包 ≤48,000 字符，优先 ID、修订与状态；超预算语境从 `read` 补取，零原文回显；无更正时 `clarifications` `omitempty` 零开销，存在并发/既有外部或自身 `qualifies` 时同步暴露 `<= 16,000` 字符更正且仅在未截断时签发 `basis`，杜绝并发更正被 `ownward_check` 静默吞没；`destructiveHint=false`） | `#2, #6, #7, #11` |
| 5 | `ownward_curate` | `false / false / false` | `action: "quiet" \| "normal" \| "remove" \| "restore"`；`quiet/normal/remove` 传 `targets: [{id, expected_revision}]`（`1..64` 条）；`restore` **必须核验移出批次归属**——传整批 `archive_op: string` **或** 逐条传必填 `expected_archive_op` 的 `targets: [{id, expected_revision, expected_archive_op}]`（`1..64` 条，防止 `移出→恢复→再移出` 同版本错批重放）；`reason?`；`client_operation_id?` | 单事务直接原子生效回执：`{archive_op?, results: [{id, revision, lifecycle_state: "active"\|"archived", retrieval_tier: "normal"\|"quiet", archived_at?, archive_op?}]}`（零人工确认、零 20 条未核阅上限） | `#1, #2` |
| 6 | `ownward_purge` | `false / true / false` | `action: "execute" \| "status"`；`execute` 面向 `searchable_assets`（覆盖活跃与已归档资产）传 `scope: "asset" \| "history" \| "span_redact"`、`targets`（`1..64` 条：`asset/history` 传 `{id, expected_revision}`；`span_redact` 传 `{id, expected_revision, spans: [{selector \| {start_rune, end_rune}, replacement?: "" \| "[REDACTED...]" }]}`）、target 可带 `original_ref`；每个 span 可选 `anchor_version: "current" \| "original"` 及 `counterpart_matches: [{selector \| {start_rune, end_rune, exact}, disposition}]`，按 §4.2.4 从任一版定位并逐处核对另一版。三种 scope 的 target 均支持以 `expected_archive_op` 限定仍属指定归档批次，或以 `expected_lifecycle_state`、`expected_retrieval_tier` 限定授权时的状态；`client_operation_id?`；`status` 传 `operation_id` | 直接原子立起 `cleaning` 屏障并启动零模型物理清零：`{operation_id, scope, state: "cleaning" \| "completed", barrier_deletion_epoch, targets: [{id, revision?, status, affected_versions?}]}`（仅同一显式幂等键或同次传输重试保证重放原回执；标准 `destructiveHint=true` 供宿主按自身策略处理，Ownward 绝不索要带外人工确认） | `#1, #2, #8` |
| 7 | `ownward_search` | `true / false / true` | `query`（`scope="archived"` 或非空 `contexts` 下允许传空串 `""` 走 `assets_browse_order` 复合索引按 `archived_at DESC, updated DESC, id ASC` 确定性列出并经键集锚点跨 `limit` 连续翻页到底）、`contexts?`、`scope?: "active" \| "archived" \| "all"`（默认 `"active"` 仅查 `lifecycle_state=0`；`"archived"` 严格仅查 `lifecycle_state=1` 绝不混入活跃项；`"all"` 查二者并集）、`limit?`、`cursor?`（`srch2:` 绑定实例、权限、查询参数、模式和锚点。非空相关性查询另绑有界排名结果指纹，空查询按 §4.2.2 浏览规则续页）、`disable_relation_expansion?`（移除 `organization_offset`） | `{results, vector_degraded, incomplete?, returned_count, next_cursor?}`；每条命中显式含 `lifecycle_state`、`retrieval_tier` 及已归档项的 `archived_at / archive_op`；仅 `lifecycle_state=="active"` 满足直取条件时置 `usable_directly=true` 并返 `content` 与 `basis`（**`archived` 命中强制 `usable_directly=false` 且严禁签发 `basis`**；彻底移除 `pending_organization` 尾部刷屏） | `#1, #2, #6, #9, #16` |
| 8 | `ownward_navigate` | `true / false / true` | `ids?: string[]`（`1..16`，首包必填；传 `continuation` 常规续页免填，只有 `resume_requires` 指名时才重传原值）、`relation_types?`、`depth?`（`1..2`）、`limit?`（`1..100`）、`continuation?`（无状态 HMAC `nav3:`） | 整包受 `<= 48,000` 字符预算保护，按 **`{edges, nodes, incomplete?, resume_requires?, continuation?}`** 顺序流式输出；节点摘要和场景有界，关系说明完整或分段读尽。普通边整条交付，单边独占一页仍超限时以 `part: {id, index, complete}` 标明分段，同一 `nav3:` 游标按 §4.2.2 读全引用后再走下一条边；派生为空时返回显式关系或空数组 | `#9, #10, #17` |
| 9 | `ownward_evidence_search` | `true / false / true` | `source_id`（仅活跃资产）、完整非空 `query`、`limit?`（1..20，默认 8）、`cursor?`（同一查询、范围及来源版本的 `evsrch1:`） | `{evidence, vector_degraded, incomplete?, next_cursor?}`。优先从已有来源结构和可复用表示定位候选，再核对原文区间。仅精核候选时保留 `incomplete:true`，按 §4.2.2 接续实际未查范围；无命中返回空数组。 | `#4` |
| 10 | `ownward_evidence_read` | `true / false / true` | 仅对 `live_assets` 生效；支持批量 `ids?: string[]`（`1..16` 条）与单条简写 `id?: string`（上限 `16`）、可选邻域扩读 `context_runes?: int`（默认 `0`，范围 `0..2000`） | 整包受 `<= 48,000` 字符流式预算保护：`{items: [{id, source_id?, source_revision?, start_rune?, end_rune?, truncated?, source_prelude?, clarifications?, has_unshown_clarifications?, basis?, text?, error?}], incomplete?: bool, omitted_ids?: string[]}`（每条内联 `clarifications <= 16,000` 字符封顶并**前置输出 `clarifications` 与 `basis` 再写 `text`**；首条 `text` 若仍超预算按确定性字符窗口截断置 `truncated: true` 保每呼前进；单条失效独立写 `error`；其余超限项入 `omitted_ids`） | `#5, #6, #13` |
| 11 | `ownward_read` | `true / false / true` | `id`、`continuation?`（接续时沿用起始查询，详见 §4.2.3）、`offset_runes?: int`（默认 `0`）、`max_runes?: int`（默认 `32000`，范围 `0..64000`；传 `0` 仅取前置元数据与更正说明而不读正文块）、`version_target?: "current" \| "original"`（默认 `"current"`，替代双正文倾泻的旧 `include_original`）、`include_archived?: bool`（默认 `false`，传 `true` 时正文 `OpenRange` 与留存原件 `OriginalRevision/OpenOriginal` 均支持按 `searchable_assets` 读取） | **按包预算前置交付** `{id, revision, created_at, updated_at, lifecycle_state, retrieval_tier, archived_at?, archive_op?, original?: {revision, original_ref}, contexts?, explicit_relations?, source?, organization: {status, revision?, error?}, clarifications, basis?, version_target, total_runes, offset_runes, returned_runes, has_more, next_offset_runes?, continuation?}`，最后流式输出单一目标版本的有界 `content`：只要留存原件存在即常驻返回 `original: {revision}` 供发现，传 `version_target="original"` 则按独立 `total_runes/has_more` 分页读取原件；**仅当 `version_target=="current" && lifecycle_state=="active" && returned_runes > 0` 时签发区间 `basis`**（读取 `archived` 或 `original`、`max_runes==0` 或越界空读均不签发活跃 `basis`） | `#2, #6, #13` |
| 12 | `ownward_check` | `true / false / true` | `bases: string[]`（1–64 项） | `{results: [{index, status, source_id?}], details?: [{index, clarifications?, has_unshown_clarifications?}]}`。`results` 按输入顺序完整列出每项的 `unchanged`、`changed`、`unavailable` 或 `unverifiable`，通过 `index` 对应输入。归档/擦除判 `unavailable`。整包 ≤48,000 字符，优先全部状态，额外更正按剩余空间附加，未读尽者以 `source_id` 经 `read` 有界续读。 | `#6, #11, #13` |

#### 4.1.2 受管语义作业通道隔离、单目录组织执行与本机运维 CLI 收敛

1. **语义作业协议物理分轨与单目录内聚执行（`/mcp/semantic` 与守护内置 `OrganizationExecutor`）：** `ownward_semantic_jobs`、`ownward_semantic_work`、`ownward_semantic_submit`、`ownward_semantic_submit_batch` 从默认 `/mcp` 彻底剥离，挂载至同一 `mcp-http` 守护的独立回环端点 `/mcp/semantic`（启动回执同步发布 `endpoint` 与 `semantic_endpoint`，另支持 `ownward mcp --role semantic-worker` 供外部工作进程或评测语义阶段同轨接入）。**在 `B2` 直接废除并删除在 `<data-dir>` 之外创建的 `os.UserCacheDir()/Ownward/organization/execution.sqlite` 与全局 `machine.lock`**（`B2` 同步删除 `internal/organization/journal.go` 与 `cmd/ownward/organization_{host,state,status,connector}*.go`，并在 `cmd/ownward/shared_mcp.go` 挂载守护内置跨平台 `OrganizationExecutor`），在主库 `ownward.sqlite` 的 `organization_execution` 表中**完整保留现役租约幂等、控制代次失效与后台单并发限流列（`request_id, token, system, principal, principal_revision, deletion_epoch, background` 及 `organization_execution_attempt` 索引）**，并扩展持久化外部调用额度、消耗与当前租约已交付连续前缀进度（`attempts, max_attempts, tokens_used, max_tokens, uncertain_state, last_block_reason, covered_end_rune`，外键关联 `assets(id) ON DELETE CASCADE`）：`claim(request_id)` 丢包重领直接命中原租约（保留 `covered_end_rune` 且不扣额度）；原租约过期后换新 `token` 接管同一 `(revision, generation)` 时，**重置 `covered_end_rune = 0`（要求新执行者从头连续覆盖原文）但严格保留并接续已耗额度（`attempts / tokens_used / uncertain_state / last_block_reason`）**；仅在资产升级新 `revision`、同版本收到新 `qualifies`/依赖失效重排 `semantic_jobs`（`assets.go:177`、`invalidation.go:67`）或切换新派生世代时重置额度，实现单目录 100% 物理自包含且 `ownward_purge` 零目录外残留。
2. **本机 CLI 命令收敛与在线委托版本强校验（精简至 8 个纯接入与运维子命令，彻底清退跨代迁移与草稿导出）：** 本机 CLI 精确收敛为 **8 个接入与运维子命令**：`ownward mcp`、`ownward mcp-http`、`ownward stop`（读取本机 `0600`/ACL `mcp-control.json` 核对 `DataIdentity + PID + Endpoint` 后持 `X-Ownward-Control-Token` 调 `/__ownward/shutdown` 优雅停服，支持正常关停旧版本守护；遇在途 `cleaning` 返 `409` 并清晰提示等待物理清零完成）、`ownward backup`（在线委托 `/__ownward/control/backup` 或离线持锁导出）、`ownward restore`（**强制要求目标 `<data-dir>` 为空白目录或同一备份未完结 `restore.json` 续接，且无在线守护**，绝不自动关停非空活动库守护）、`ownward maintain`（在线委托 `/__ownward/control/maintain` 或离线执行 `Maintain(ctx, false)` 增量排空封块与后台回收，不销毁现有分代不重嵌入）、`ownward rebuild`（在线委托 `/__ownward/control/rebuild` 或离线执行 `Maintain(ctx, true)` 派生全量从零重建，含 `--status / --cancel`）、`ownward version`。**修复 `discoverMatchingLiveService` 版本盲区：** `backup / maintain / rebuild` 在线委托时除校验 `DataIdentity` 外，**强制校验活动守护 `ServiceIdentity` 与 `CompositionIdentity` 均与当前 CLI 二进制匹配**——若检测到旧版本活动守护在线，立即拒绝静默跨版本委托并明确提示先运行 `ownward stop` 停止旧服务。**彻底删除** `migrate`（及 `--abort`）、`export-drafts`、`--drop-drafts`、`--draft-export`、`--new-system-id`、`codex-configure`、`codex-connect`、`forget`（含 `--approve`）、工作树 `lifecycle`（`--ack-archived`）及介入日常业务读写的旧 CLI 子命令（`create / update / read / evidence-read / check / search / navigate / rules / status`，同步更新 `cmd/ownward/main_test.go`）。
3. **内建协作规则统一（`ownward.product-rules/v6`）：** 废止 Codex 私有环境变量 `OWNWARD_INFORMATION_USE_PATHS=v1`、`information_use.txt` 与外围 `ownward_information_use.py` 编排；将以下核心契约浓缩入 `internal/productrules/rules.go`（同步注入 MCP `InitializeResult.Instructions` 与 `ownward_rules`）：
   - **取证与扩读。** 活跃命中 `usable_directly=true` 时可直接取用并保留 `basis`。长文的篇内定位先返回候选，优先用 `ownward_evidence_read` 批量读回原文、条件与更正；证据足够即结束，即使仍有未查范围。`incomplete=true` 表示覆盖尚未穷尽。确有未决问题且仍在本轮等待预算内才用 `cursor` 续查。到期停止自动接续，报告已核实证据与缺口。更正被截断或依据尚未签发时，保留原证据的来源、修订及所需区间，对该来源用正窗口 `ownward_read` 并沿其 `continuation` 扩读。每页返回后将来源、修订与原证据比对，按实收的非空区间累计覆盖。修订改变即舍弃旧偏移，在新版本重新定位和读证；同版所需区间与更正读齐后再使用对应依据。各次调用均计入必要取证总等待。超长全文或留存原件按其版本有界读取；默认角色用本地召回引导原文核验，显式关系表达明确采纳的含义。
   - **跨轮四态核对：** 接续或重用旧依据前调 `ownward_check(bases)`——`unchanged` 可继续沿用（仍须核对时效与适用条件），`changed` 按最新更正或正文补读，`unavailable`（已移出或已擦除）立即停用，`unverifiable`（错库或残损凭据）立即停用且不臆断已删除；归档记录仅作恢复或擦除核对对象，绝不直接充当活跃依据。
   - **修订与维护分工：** 局部改写优先用 `ownward_update(patches)` 免全文重传；保留历史并附加限定用 `qualifies`；日常降噪、可逆移出与核对 `archive_op` 恢复用 `ownward_curate`；仅当用户明确要求物理彻底抹除整项、历史残余或局部敏感片段时调 `ownward_purge`（一旦擦除完成严禁将已抹除敏感词反向复述写回）。

---

### 4.2 全链路核心机制与 `20,000` 条资源预算可行性证明

#### 4.2.1 瞬时沉淀、`<= 320B` 流式分窗保底向量与精确资源预算账本（`#2, #3, #14`）

1. **三态干净组织状态模型（含 `SubmissionUncertain` 确定性落点）：** 将对外 `organization.status` 收敛为确定性三态——`"indexing"`（刚提交词法已可查、本地嵌入排队中）、`"local_vector_ready"`（自带本地 `EmbeddingGemma` 已发布 `512` 维保底向量，混合语义+词法召回已完备可用）、`"organized"`（已完成深度语义单元切分、跨源关联与场景推导）；当 `ownward_semantic_submit(_batch)` 提交 `status: "uncertain"`（或后台执行器遇模型错误/触顶预算阻断）时，**绝不伪标 `"organized"` 亦不扩第四态**——保持或落入 `"local_vector_ready"`（若本地保底向量尚在排队计算中则为 `"indexing"`，保底向量完成后升为 `"local_vector_ready"`），将说明写入 `organization_execution(uncertain_state=1, last_block_reason=uncertainty)` 并在对外 `organization.error` 暴露简短原因，同时从 `semantic_jobs` 出队避免死循环重跑（待新 `revision`、新 `qualifies`/依赖失效或 `rebuild` 时自动重排重置）；**彻底废止无条件 `"pending"`、`RequiredAction: "ownward_semantic_jobs"` 与 `ownward_search` 尾部 `16,000` 字符 `pending_organization` 刷屏**。
2. **适配 `512` Token 窗口的全长度流式分窗保底向量与精确预算算式：**
   - **严格契合 `llama-server` 上下文上限的流式累加与空派生自动就绪：** 捆绑 `llama-server` 固定运行于 `--ctx-size 512 --batch-size 512 --ubatch-size 512 --parallel 1`（`embedding/llama.go:382`），`semanticEmbeddingChunkBytes = 320` UTF-8 字节是保证字节回退分词下绝不越界 `512` token 的确定性硬上界。本次移除的是跳过长文的 `MaxRawEmbeddingBytes = 320` 门禁（`types.go:36`、`streaming_short_vectors.go`、`streaming_rebuild.go`），**保留单窗 `<= 320` UTF-8 字节不变量**：当 `OpenDeployment` 携带有效 `VectorSpace` 打开合法空派生库（如刚完成 `ownward restore`）或后台本地向量工作者检测到 `derived_state` 为空时，**自动幂等调用 `InitializeGeneration(space)` 初始化活动世代**；本地向量工作者在既有 `512 KiB` 工作子预算（隶属全后台共享上限 `3,840 KiB`）内，**独立于 `semantic_jobs` 直接扫描 `searchable_assets`（按 `lifecycle_state ASC, id ASC` 优先 `live_assets`、覆盖 `archived` 资产）**中尚未具备活动向量的记录，按不拆 UTF-8 字符边界流式切出 `<= 320` 字节窗口——全文 `<= 40,960` 字节（覆盖 `ProfileRealistic` 最大样本 `40,848 B` 在内的全部常规长文，三字节中文约 `129～130` 窗）**按实际 UTF-8 边界 `100%` 顺序无跳段扫描至该字节范围末尾**，超 `40,960 B` 的巨型数 MiB 资产按文首+文尾+全文均匀步长采满 `130` 窗——经 `boundedEmbeddingBatchEnd`（单次请求输入总字节 `<= 320 B`）逐微批调用 `s.Embedder`，在 Go 侧仅用固定 `float64[512]`（`4 KiB`）在线累加并归一化生成**该资产在 `vectors(organization)` 中的唯一一条 `512` 维向量**（单次 JSON 解码与切片峰值 `< 24 KiB`，稳居 `512 KiB` 子预算之内），原子发布 `organizations.status = 'local_vector_ready'`。当 `ownward_update` 未改动正文（`content` SHA-256 不变）时，存储层直接将上一版本已算好的基础保底向量结转至新版本基础组织行，免除重复推理。
   - **`20,000` 条存储派生比与 `20,480 KiB / 270 MiB` 内存并发精确账本：**
     - 对照 `production_storage.go:345-351, 973-984` 真实公式 $\text{derived\_storage\_ratio} = (\text{compacted\_full\_sqlite\_bytes} - \text{authority\_backup\_sqlite\_bytes}) / (\text{raw\_asset\_bytes} + \text{vector\_bytes}) \le 0.80$：`ProfileRealistic` `20,000` 条下 `raw_asset_bytes = 216,940,560 B`、`vector_bytes = 20,000 \times 512 \times 4 = 40,960,000 B`，分母为 `257,900,560 B`，`0.80` 门禁对应派生净额上限 `206,320,448 B`。本版易失定位方案沿用一资产一持久向量，`vecCount == memberCount == 20,000`、`blockCount == 21`、`filterPageCount == 646` 零变化；首发 `sqlite_format = 1` 权威表列（如 `explicit_links.rel_type`、`lifecycle_state`）同时存在于压实全库与权威备份中，在差值分子 `compacted_full - authority_backup` 中精确相消，`ownward.information/v1` 与 `ownward.derived/v5` 逻辑/导入摘要 `100%` 连续。若后续改选持久派生，须先按 §4.4.1 的例外回路重算本账及签收。真实 `llama-server` 推理下的 `<= 270 MiB` 进程树峰值工作集由第 18 步 `product_resource/verify.py` 实测把关（不以 `production_storage.go` 合成向量冒充推理内存证明）。
     - 进程内 `20,480 KiB`（`20 MiB`）共享预算（`assembly/bounded.go:53`、`store.go:503`、`resourcebudget/budget.go:62-145`）精确由四块构成：`4,096 KiB` 控制保留池 + `4,224 KiB` 开库常驻 SQLite 页缓存（`store.go:503` 以 `control=false` 占用普通池，剩余普通动态池 `12,160 KiB`）+ `<= 3,840 KiB` 全后台动态硬子上限（按实际占用计入普通池，含本地向量工作者 `512 KiB`）。`HTTPBridge` 的有界等待队列置于 `s.Project` 解析输入之前（排队挂起请求占 `0 B` 预算）；每笔准入解析的请求先占 `2 × 64 KiB = 128 KiB` `streamjson` 数据/索引缓冲（`document.go:40-66`），进入内核 `ExecuteStream` 再申请 `4,096 KiB`（单笔合计峰值 `4,224 KiB`）：后台空闲或常规负载（`<= 3,712 KiB`）时，普通池 `12,160 KiB` 可同时零等待准入 `2` 笔完整前台请求（`2 × 4,224 = 8,448 KiB`，空闲时余 `3,712 KiB`）；仅在后台瞬时跑满 `3,840 KiB` 上限（余 `8,320 KiB`）的毫秒级重叠点，`1` 笔前台请求（`4,224 KiB`）立即零等待获批，同时到达的第 `2` 笔请求置 `foregroundWaiters > 0`（`budget.go:95`）立即阻断新后台 `AcquireBackground`（`budget.go:142`），待在途微批释放后毫秒级接续获批、全程零 `503`。
   - **交付范围预算。** 心跳大小与来源数无关。16 KiB 页的合成 SQLite 样例中，20,000 个标准 ID 以每批 256 行登记，含反向索引较空表增加 1,982,464 B；重开后按索引区分相关与无关目标。生产验收覆盖小范围日常交付及 6,800/20,000 来源的登记、真实重启、按 ID 续租和定向结案。多租约按实际临时空间、数据库与 WAL 容量准入，资源不足在发出材料前让渡或显式报忙，保留已授予的完整范围。到期和中断后回收，重测前台时延、20 MiB 预算、整树 RSS 与压实后占用，沿用 §3.1 既有硬门槛。
3. **公开语义组织契约内化、长文向量候选召回与有界可续取 `ownward_semantic_work`、及守护内 `OrganizationExecutor`：**
   - **补齐长文语义候选向量召回、有界 `ownward_semantic_work` 连续前缀续取与整篇覆盖门禁（根治 `#3, #14`）：** ① `streaming_semantic_work.go` 与 `streaming_embedding_batch.go` 移除 `m.ContentBytes <= 320` 候选嵌入限制——对任意长度目标资产，优先直接读取已发布的 `local_vector_ready` `512` 维向量（尚未生成时按同套 `<= 320 B` UTF-8 分窗流式累加器即时生成），完整执行 `s.Store.VectorSearch` 召回跨时期同义候选；② 为 `ownward_semantic_work` 施加 **`<= 64,000` 字符单包预算保护并增设可选 `passage_offset?: int`（默认 `0`）目标续取**：候选列表（最多 `12` 条，仅在 `passage_offset == 0` 首包携带）对已有有效 `OrganizationSnapshot` 的候选仅输出紧凑 `organization` 盘点（**不再重复 `OpenContent` 倾泻整篇候选全文**），对未组织候选流式截取 `<= 1,500` 字符代表片段；单篇超长目标从 `passage_offset` 起输出预算内编号 `passages` `[page_start_rune, page_end_rune)`——**`organization_execution.covered_end_rune` 严格定义为当前租约 `token` 下已连续交付的原文前缀上界：仅当 `page_start_rune <= covered_end_rune`（无中间跳页缺口）时才推进为 `max(covered_end_rune, page_end_rune)`（跳页取尾页绝不推进前缀，重读旧页绝不倒退；仅当 `covered_end_rune == total_runes` 时置 `target_complete: true`）**，并显式返回 `total_passages, covered_end_rune, target_complete, next_passage_offset?`（批量拉取多条 `work` 时若下一条超预算则在首条后截断剩余批次）；③ **未连续覆全超长目标严禁伪标整篇完成：** 凡当前有效租约 `covered_end_rune < total_runes`（含跳页未取中间页或换新 `token` 接管后未从头续取齐前缀），`ownward_semantic_submit(_batch)` **一律拒绝接受 `status: "complete"`**（提示按连续偏移补齐缺页或提交 `status: "uncertain"`；守护内 `OrganizationExecutor` 顺序取齐 `[0, total_runes)` 全篇后再综合提交 `complete`，超 `max_tokens` 预算则提交 `uncertain`），彻底杜绝盲截前文或跳页漏看中间限定冒充整篇 `"organized"`。
   - 每篇非空目标按确定性段落编号，过长单段以不拆字符的固定上限分成子段（每段至多 2,048 rune，绝对编号不随分页或候选改变）。`passage_offset` 表示下一段编号；编号映射的正文区间使用 rune 坐标，段落范围提交与同一编号表对应。构造 64,000 字符工作包时先为第一项的固定身份、覆盖状态、续页字段及至少一个完整目标子段保留序列化空间。候选盘点、`units`、摘要和先前分析只占剩余预算，省略时明确标出并给出正常资料定位能力。多目标超限从下一项接续。首包候选数量和内容均不得造成非空目标零前进；尾页和换租约的连续覆盖门禁沿用上条。
   - 在 `internal/semantics`（`work.go`、`organization_contract.json`、`internal/semanticstream`）公开契约内原生提供：① 确定性编号段落视图 `passages: [{index, start_rune, end_rune, text}]`；② 提交侧同时兼容整数段落区间（`passage_start / passage_end`，由内核确定性反算唯一 `TextSelector`）与 `{exact, prefix, suffix}` 子串定位；③ Schema 与指令显式纳入 `inferred_contexts`（仅对确属特定项目/环境/工具/时期限定的信息推导键值，通用事实留空 `[]`）；④ 定位或结构不合法时返回带精确 JSON Pointer 与候选段落提示的结构化校验错误供执行器单次修正。
   - 在 `internal/organization` 实现运行于 `mcp-http` 守护内的跨平台 `OrganizationExecutor`（`B2` 直接挂载入 `cmd/ownward/shared_mcp.go`），支持可选配置的 OpenAI 兼容 HTTP 结构化输出端点或外部命令工作进程（未配置时静默关闭后台外部调用，仅运行本地保底向量，彻底拔除 Windows Codex `app-server` 私有绑定）；`benchmarks/longmemeval_s/{run,prepare_materials,test_prepare_materials,test_run}.py` 及 `benchmarks/acceptance/suite/{binding,community,execution_community,preflight,test_binding,test_community,test_preflight}.py` 直接对接该公开原生契约，彻底剥离私搭外挂转换、修复与 `FRAME` 编排层（将历史 V2 `semantic_representation.py` 及最小 V2 `run/protocol` 兼容夹具封存至 `benchmarks/acceptance/suite/fixtures/kernel_iteration_v2/` 并将 `kernel_iteration*` / `test_kernel_iteration*` 改绑至该静态历史夹具，彻底解除对现役 `longmemeval_s` 的反向耦合，删净 `organization_repair.py` 及 `longmemeval_s` 旧转换单测）。

#### 4.2.2 统一有效场景与归档隔离、逐边续页导航与全覆盖篇内混合定位（`#4, #9, #16, #17`）

1. **候选准入前统一有效场景与三态 `scope` 过滤（根治 `#16`）：**
   - 在 `internal/boundedstore/context_filter.go` 建立统一有效场景判定语义：**同一资产上显式 `lexical_contexts` 覆盖同 `lower_key` 的推导 `organization_contexts`；查询未声明键视为兼容；查询声明键在有效场景中存在且无匹配值则判冲突剔除（若资产有效场景未声明该键，按既有开放兼容语义放行）**。
   - 将完整有效场景判定与精确 `scope` 过滤（`"active"` 仅 `lifecycle_state=0`、`"archived"` 仅 `lifecycle_state=1`、`"all"` 为 `IN (0,1)`）前置推入全部 5 条路径的候选截断之前（**`B1` 即在 `boundedstore` 全包完成旧 `deleted / forget_*` SQL 清退并一次性收口 `organization, vectors, maintenance_vectors(PackAllVectors/countPackableDelta/枯竭判定), lexical(pruneOrphanLexicalDataMode), lexical_rebuild(LexicalRebuildSession), range_reader(OpenRange includeArchived), effective_contexts, name_source, rebuild` 的 `searchable_assets` 可见性，确保 `maintain/rebuild` 绝不误删归档词法或归档向量**）：① `LexicalSource`；② `VectorSearch`（资产自身基础组织/向量封块与查询关联 `searchable_assets` 并按 `scope` 精确核对 `lifecycle_state`，而跨资产 `dependencies` 有效性、`semantic_jobs` 待办领取与 `VisitQualifiers` 仍严格限定 `live_assets`；`DeliveryBasis` 同步携带 `AllowArchived` 位——仅在 `scope IN ("archived","all")` 或 `ownward_read(include_archived=true)` 时允许 `AuthorizeDeliveryBasis` 对根 `UsedOrgIDs` 的归属资产关联 `searchable_assets`，递归跨资产 `dependencies` 仍强制关联 `live_assets`）；③ `NameSource` 对象线索召回；④ `streaming_search.go` 精确资产 ID 快径；⑤ 一跳关系扩展（**仅在 `scope != "archived"` 时从已通过有效场景过滤的 `live_assets` 命中选前 4 种子，扩展出的邻居节点与 `RelationEvidence` 目标亦严格限定为 `live_assets` 及有效场景兼容**）。`scope="archived"`（或带显式 `contexts`）传空 `query=""` 时走 `assets_browse_order` 复合索引（按 `archived_at DESC, updated DESC, id ASC` 前置过滤有效 `contexts`），并在仍有后续匹配记录时签发编码 `(last_archived_at, last_updated, last_id)` 键集锚点的 `srch2:` `next_cursor` 支持任意规模连续翻页到底。`retrieval_tier = quiet` 资产在宽泛召回与一跳扩展中乘降权系数（`0.35`）。
   - 空查询采用实时浏览语义。签名游标绑定实例、主体、`scope`、`contexts`、排序方式和最后一条返回项的键，下一页重新核验当前可见性及场景。无关写入与后台组织继续时，排序键和过滤条件未变的项仍能翻到。浏览期间另行移出、恢复或修改排序键的项按其实时位置处理；实际恢复仍核验修订及 `expected_archive_op`。非空词法/向量查询保持同一排名结果续页。首包在同一读快照中，对本次已限定数量的完整有序候选流式计算指纹，绑定查询及筛选参数、关系扩展开关、实例、权限、活动世代、向量空间、查询向量身份及排序模式，并涵盖命中身份、来源修订和纪元、排序分值与次序，以及实际参与的关系和组织版本。续页在现行权限和场景过滤下复核；库级纪元变化时重新计算同一有界排名。实际结果指纹及模式均一致时从原偏移继续；候选、排序或依据改变时明确从首包重新检索。交付时照常复核实际来源、更正、可见性与擦除屏障。签名游标只带指纹和位置。验收覆盖两页之间重复写入无关项目资料仍能取得第二页，以及相关命中变更、排序模式改变或撤权时拒绝接续。
   - **消除空派生库检索短路：** 移除 `streaming_search.go:907, 1173` 中 `generation == ""` 跳过后处理的短路分支——即使刚 `restore` 完 `derived_state` 为空，检索依然完整执行 `MatchesEffectiveContexts` 核验、基于权威 `explicit_links` 的一跳关联扩展以及长文命中 `completeSearchEvidenceWithPrefix` 词法证据片段提取。
2. **权威显式关系直通与逐边精确续页导航（根治 `#9, #17`）：**
   - `explicit_links` 表持久化完整 `rel_type TEXT NOT NULL`（随 `Publish` 事务同步写入）。`NavigatePage` 直接合并“当前 `live_assets` 载荷上的权威 `explicit_links`（双向，两端均须属 `live_assets`）”与“活动派生世代匹配的 `graph_links`”；当 `derived_state` 为空时视派生世代为空串正常返回显式关系或空结果，绝不因 `sql.ErrNoRows` 报错。
   - `ownward_navigate` 每包最多 48,000 个宿主可见字符，计入 JSON 转义、节点和完整的 `nav3:` 游标。先输出 `edges`，再输出本页所需的 `nodes`。单节点摘要最多 600 字符、序列化场景最多 2,000 字符；节点省去 `cues`，有据边的说明只在 `grounded.meaning` 表达。整边装得下一页时保留完整说明，包括其尾句的适用条件；装不下时按下条读尽说明及全部证据。同次请求按资产和修订共用流式正文缓存，LRU 至多 8 篇。
   - 普通边整条交付。若下一条边连同新增节点和游标装不下剩余空间，保留接纳前的 DFS 位置，下一页从这条边开始。只有一条边独占一页仍放不下时，才按同一关系分段。每个分段带 `part: {id, index, complete}`；`id` 绑定该关系的归属、版本及稳定边身份，`index` 从 0 连续递增，最后一段置 `complete: true`。分段首部只需可辨认的稳定身份。说明按字段位置完整交付一次，续段直接从已签位置开始；按源、目标、条件及补充上下文的固定顺序交付原文引用，保留各引用的字段归属和数组次序，每个位置仅交付一次；若单个字段本身也超限，沿用 §4.2.3 的字段名、条目键、字符偏移和有界片段表示。每个非终页至少前进一条边、一条引用或一个完整字符。`part.complete=false` 时整条关系尚待读全；用返回的 `continuation` 依序读取，按 `(id, index)` 去重，到最后一段再把它作为完整关系使用。常规整边沿用原结构。
   - 常规续页只传同一个 `continuation`。无状态签名游标绑定实例、原查询、读权限、活动世代及有界的 DFS 键集位置；边内另存该边归属、版本与实际证据依赖的摘要，以及下一字段、条目和片内位置。首包按接续期间所需的最大有界遍历位置为游标和最小进度留位。若初始列表过大，改为在签名游标中保存相应列表的摘要，并用 `resume_requires` 列出续页需随游标原样重传的字段（`relation_types`、必要时 `ids`）。类型按规范化集合核对，起点按原顺序核对。缺失或摘要不符时说明要补哪个原字段，保留原游标；超大列表与游标分别按各自上限流式解析。后续各页沿用选定模式，不回显大列表。每页在一致读快照中构造，续页和交付前复核当前路径、该边及本页实际使用的资料和组织来源。无关资产写入、无关组织发布或库级检索纪元单独推进，仍从原位置继续。资料移出或擦除、来源修订、关系或引用集合变更使当前分段或路径失效时，旧游标明确要求重新导航；权限撤回时立即拒绝交付。
   - 同一条边最后一段交付后再推进 DFS。同一有效游标重试定位同一段。在当前边以外，按已接纳邻接键从当前位置继续，仍可见且排序键未变的既有边可读尽；翻页期间新增或改变排序键的邻边按实时位置处理。整包计入游标并为最小进度留位。B3 用真实发布的一条边覆盖源、目标、16 个条件及 288 个互异上下文；逐页核对预算、顺序、重试和下一条边，分别实测无关写入和无关后台发布后仍可读尽，相关来源变更、擦除或撤权后拒绝旧分段。 验收另含可装入单页但限定句位于第 600 字符后的说明、超出一页的说明，以及 48 和 58 个实际可匹配长类型的正常接续、漏传、错传、纠正后重试。
3. **篇内同义定位、来源核验与累计等待（根治 `#4`）**
   - 工具以完整查询定位活跃来源的证据。保留原文中的否定、适用条件和更正，模型每个输入窗至多 320 个 UTF-8 字节。查询长度本身不触发纯词法降级。分窗或原查询中的线索可提出候选，全部词项与限定仍参与匹配和原文核验；截取一个问句、平均全部向量、固定提示词都不能充当命中证明。候选先由 `ownward_evidence_read` 批读原文与更正。若更正被截断，或尚无可用依据，依 §4.2.3 改用同一来源的正窗口 `ownward_read`，首次扩读及后续各页须与证据的来源和修订一致，按实际返回的区间累计覆盖需核验正文，元数据页不给正文依据。若修订变化，舍弃旧偏移，在新版本重定位并重新读证；只对确已交付的区间使用相应依据。分两次标准调用，在其间改写前文，验收不会把新段落的依据接到旧证据上。模型实际不可用时明示 `vector_degraded:true`，按实际覆盖返回词法/对象线索结果。
   - 优先复用词法、已有资产向量和可定位的组织单元；短源可直接读原文。资产向量只筛来源。未组织的长源用有界的原文位置与语义代表提出候选，再读真正的区间及其条件。每个属于来源的区间都保留可达位置。优先批之外，按稳定组序轮转展开未查成员组，兼顾区间两端、内部差异与中段；继续时覆盖余项，最终可回退为覆盖全部剩余原文的有界顺扫。代表相似度只用于安排先读哪里。条件接近或相反时并列给出真实原文位置，用完整查询中的限定辨别，在必要范围精算；候选未含所需依据时须能继续到非代表位置。相同已检查区域内融合词法、对象与语义结果（RRF k=60）。主动深查不会因片段缺少字面重叠而漏过该片段。
   - 本版定位材料只放在按库计量的易失缓存中。缓存与在建材料共用现有共享账本中的最高 512 KiB 准入额度，单目录只许一次构建；后台计入原 3,840 KiB 总上限，前台控制保留池继续专用。设计上界为读写缓冲 128 KiB、代表向量 64 KiB、位置/成员的定长切片 128 KiB、Top-K 小于 32 KiB、查询向量及累加器 8 KiB，余 152 KiB 用于临时解码、游标和分配容量开销。实际按同时存活容量扣账，闲置缓存可回收；超额先淘汰或分块，缓存与新构建不可各自再占一个配额。按实例、来源修订/纪元、向量空间和派生版本绑定，失效即停止复用并释放。定位材料的所有者在首次读入来源前，按同一准入顺序核对屏障并登记来源、版本及取消/完成句柄；在建、已就绪及正在使用的材料都受这一保护。屏障之后禁发旧结果，取消受影响的构建；在写锁和维护批次锁之外等待在途模型调用、读句柄及临时材料实际释放。迟到结果在交付或入缓存前重验，不能越过屏障重新发布。沿用现有相关材料清理与结案入口；占用未释放或清理失败时保持 cleaning。恢复后按未就绪计时。掉电无需恢复缓存，权威备份只依赖原有材料。现行方案不写新的持久派生。若此选择经实测不能满足冷态质量和时间，按 §4.4.1 回第 8 步比较替代及受影响签收。
   - 服务在一次调用中执行确定性小批，沿用模型输入、资源让行、取消和交付校验。600 ms 可作内部让行参考。签名 `evsrch1:` 绑定实例、权限、原查询摘要、有效 `limit`、来源修订、模型/派生身份及已查位置；优先返回的离散证据不能推动水位跳过中间正文。需继续时，游标可定位下一个未查的组/成员或精确顺扫范围，覆盖只记录已实际核查证据的区域。缓存淘汰或服务重开后从可复核的同版位置重建必要部分或按确定的原文顺序接续。无法恢复且无法取得新的核查进展时，返回明确的失效或资源原因，停止自动重试；不得反复给出同位置空页。换查询或有效参数从首包开始，保留原合法请求的重试能力。未查尽时返回 `incomplete:true`，只在全部覆盖或能证明等价排除时报告 EOF。擦除、移出或撤权后按 §4.2.5 的首字节复核分界处理：准入前拦截；已准入的帧保留租约至该帧交付或关闭并释放材料，再完成物理结案。
   - 体验验收从同一取证意图的首请求起计，分列首个可用原文、必要证据和更正读齐、全篇穷尽。常规冷启动/热检索的既有 p95 3,500/600 ms 继续有效。约 200 KiB 同义取证的工程目标为就绪时首证 2 秒、必要取证累计 4 秒；进程冷且来源未就绪时分别为 6 秒、8 秒。8 秒同时是服务一次前台请求内自动计算、排队及重试的总上限；同一调用的重试沿用其截止。跨 `search/read` 等独立标准工具调用的 8 秒是智能体规则和端到端验收界限，服务无法控制两次调用之间的大模型思考。智能体在同一意图下累计已耗时间，读够即止，到期不再自动补页；仅有具体未决证据需更深核查时才主动沿原游标继续，无需人工审批。深查的新增与原累计耗时同时留证，不能靠重复请求重置原体验成绩。首包为空、超时、缺依据或仅返回候选均不计为取证成功。B3 和第 18 步以同一查询组合验证非代表晚段、限定在问句之外、无字面命中、近似反例、公开游标重试与真实批读，覆盖更正超限回退、缓存被逐、更新/擦除和冷恢复。

#### 4.2.3 局部精准修订、有界原件/多片段扩读与全入口 `basis` 闭环（`#5, #6, #7, #11, #13`）

1. **流式 `O(1)` 局部精准修订（`ownward_update.patches`）、结转关系豁免与 `part=1` 选择器重提结转：** 在 `B1`（`boundedstore/assets.go:110` 与 `core/streaming_fields.go:170`）统一确立更新关系目标存在性规则——**`ownward_create(_batch)` 的全部 `explicit_relations` 目标以及 `ownward_update` 本次新增的 `explicit_relations` 目标必须存在于 `live_assets`；凡自 `expected_revision` 原样保留/结转的既有 `explicit_relations` 目标（无论省略 `explicit_relations` 自动结转，还是显式传回含既有目标的列表），均不因远端目标 `B` 已归档（`lifecycle_state=1`）或已擦除而拒止本次更新**，保全可逆归档跨期关系并杜绝 `B3` 回改 `B1`。当传入 `patches`（与 `content` 互斥）时，在 `expected_revision` 快照上流式扫描一次正文，将每条 `selector` 或 `{start_rune, end_rune}` 解析为唯一精确字节与字符区间——凡零命中、多处歧义命中、区间越界或同批 `patches` 区间重叠，立即原样拒绝且不留暂存；校验通过后在写锁外流式拼接原 `content_chunks(part=0)` 未改动区间与 `replacement` 写入新 `64 KiB` 分块暂存载荷。当本次调用未显式覆盖 `explicit_relations` 时，统一核查本资产全部带 `selector` 的 `qualifies` 关系（**同时覆盖自指 `target_id == C` 与跨资产 `target_id != C`**）：凡与任一 `patch` 区间重叠立即显式报错拒绝；未重叠项按累计 $\Delta\text{rune}$ 平移 `[start_rune, end_rune)`，并**从补丁后的新正文中重新提取最小无歧义 `selector{exact, prefix, suffix}` 覆写 `part=1` `details_json`**（杜绝旧邻文失配锁死后续元数据更新）。当 `content` 与 `patches` 均省略仅更新元数据时，流式原样复制旧 `part=0` 分块至新载荷，确保后台回收旧载荷绝不损伤现行正文。
2. **有界原件发现读取、抗截断批量证据扩读与 `basis` 严密签发：**
   - `ownward_read` 用一个签名的 `continuation` 接续同一次读取。首包指定资产、现行/原件、偏移和窗口（默认 32,000，上限 64,000 rune），返回固定元数据和原件版本提示。每包序列化结果至多 64,000 字符。可增长的元数据与更正先分页交付，单条过长时给出条目标识、片内偏移和有界片段；每页至少前进一个字符或一个条目。游标绑定实例、读权限、资产/版本、相关更正集指纹、读取窗口与精确位置；同一集合跨页可读尽，相关变更要求重新读取，无关写入不作废。更正已齐后按剩余预算交付正文，只为本次实际交付的非空活跃现行区间签 `basis`。后续正文页沿同一游标复用已交付的更正事实。纯元数据请求 `max_runes=0` 可读完更正而不签正文依据。读取原件和归档的可见性与 §4.1.1 相同。 续页使用 `continuation`，可带同一 `id`；冲突的范围参数拒绝。更正或元数据需拆开时，以字段名、稳定条目键、字符偏移及下一位置返回结构化片段，单条也可读尽。未完成的更正不会伴随可用正文依据。 原件读取附本实例、该资产与留存载荷身份绑定的 `original_ref`，供 §4.2.4 核对原件版本；它不能充当活跃来源依据或授权凭据。
   - `ownward_evidence_read` 支持 `1..16` 条 `ids` 与 `context_runes`（`0..2000`）扩读，改用流式 `streamjson.Build` 施加 `<= 48,000` 字符整包上限：每条结果对内联 `clarifications` 施加 `<= 16,000` 字符封顶（截断时置 `has_unshown_clarifications: true` 并省略不签发 `basis`）并**先写出 `{id, source_id, source_revision, start_rune, end_rune, truncated?, clarifications, has_unshown_clarifications?, basis?}` 再写出 `text`**；若本页**首条**的 `text` 仍将超出剩余 `48,000` 字符预算，按不拆字符边界确定性截断至 `[start_rune, actual_end_rune)`、置 `truncated: true` 并按实际返回区间（在 `!has_unshown_clarifications` 时）签发 `basis`（保证每呼至少推进 1 项，零死循环）；单条引用失效仅在该条返回 `error` 不阻断其余有效项，其余超预算未展开 ID 列入 `omitted_ids` 并标 `incomplete: true`。
   - **仅对 `live_assets` 现行有效正文且 `basis.Notes` 所哈希的全部 `clarifications` 已完整向调用方暴露时签发同构 `b1-` `basis`**：覆盖 `ownward_create`、`ownward_create_batch`、`ownward_update`、`ownward_search(usable_directly=true)`、`ownward_evidence_read(!has_unshown_clarifications)` 与 `ownward_read(version_target="current" && lifecycle_state=="active" && returned_runes>0)`——其中写/改紧凑回执无更正时 `clarifications` 以 `omitempty` 保持零额外字节，存在活跃外部或自指 `qualifies` 时复用 `VisitQualifiers` 同遍计算结果在单项 16,000 字符和整包剩余预算内内联 `clarifications`（超上限截断则置 `has_unshown_clarifications: true` 且**禁签 `basis`**，需要依据时用正窗口 `ownward_read` 并沿 `continuation` 读完该版本更正和正文区间；只核查更正可用零窗口续页；`ownward_update` 走 `patches` 或仅改元数据未提交完整 `content` 时，对未完全落在本次提交补丁区间内的自指 `$self` 更正置 `covered: false`），彻底封死跨会话并发更正被固化进新 `basis.Notes` 后遭 `ownward_check` 静默判 `unchanged` 的漏口；`archived` 资产与历史 `original` 一律不签发活跃 `basis`。

#### 4.2.4 统一级联失效、防重放复活维护、唯一匹配原件脱敏与受控备份闭环（`#1, #8, #12`）

1. **统一级联纪元与删除屏障推进规则（贯穿 `ownward_curate` 与 `ownward_purge` 全分支）：**
   - 每个目标 C 按**本次实际变更**决定级联范围。每次 `execute` 只指定一种 `scope`。同一笔 `span_redact` 的不同目标可分别改写现行、原件或两版；整项删除与清历史各由其自身 `scope` 执行。先在事务中核清各版本最终保留的载荷和受影响的明确更正，再发布相应屏障。有任何必须失效的输入时，其依赖不能因另一项允许结转而恢复有效。
   - 移出/恢复和三种擦除都推进目标的 `source_epochs`；降噪/恢复正常层级推进 `asset_epoch`。现行正文与修订不变的移出/恢复、清历史、仅改原件，只结转本次操作前仍有效的自身组织（`o.asset=C AND o.revision=current_revision AND o.source_epoch=old_source_epoch AND o.state<>'retired'`）。清历史或仅改原件时，也仅结转 `d.asset=C AND d.revision=current_revision AND d.source_epoch=old_source_epoch` 的现行依赖。已经失效或退役的记录不重新激活。
   - 移出/恢复、整项删除或**改写现行版**的脱敏按原现行及变更后的明确更正边计算受影响目标，推进这些目标的来源纪元并入队失效。清历史或**只改原件**的脱敏只对被清历史载荷独有、现行载荷已不存在的更正边清理历史影响，保全仍有效的现行更正。无关目标不会因全库记账而丧失正常写入资格。
   - 移出将引用 C 的活跃组织置入可逆失效路径（`forget=0`）。整项删除、改写现行版的脱敏按全版本模式（`revision=0, forget=1`）清理 C 的旧组织及引用 C 的依赖，涵盖活跃与归档资产。清历史、仅改原件按历史模式（`revision=current_revision, snapshot='before_revision', forget=1`）选择早于当前修订的自身组织和依赖 C 历史或未标版本的组织，保全只依赖干净现行版的结果。多跳退役继承物理清理义务，`forget` 不短路版本筛选。
   - 同事务推进受影响的资产和派生纪元。三种擦除均推进 `access_header.deletion_epoch`、`authority_header.DeletionRevision`，将同一屏障写入 `purge_operations.barrier_del_epoch` 与待回收载荷。备份发布、在途交付及物理清理按该屏障重核。
   - 屏障事务在每个 `purge_target` 登记实际受影响的版本，生成相应的失效和回收作业。接续清理和终态回执沿用该目标的事实，不能依据整批 `scope` 把“仅改原件”重新解释成“现行也已改写”。 `span_redact` 用 `affected_versions` 位 1 表示改写现行、位 2 表示改写原件，二者可同时成立；其他 scope 的版本语义由既有 scope 给出。
   - 擦除授权若来自“仍在这次归档中的资料”等状态筛选，调用方须把实际决定范围的状态随目标提交。在屏障事务内检验所有指定条件；`expected_archive_op` 同时要求目标当前仍为 archived 且移出批次匹配。恢复、重新移出或指定的层级改变造成任一目标条件不符时整笔拒绝，零部分擦除。按稳定资产 ID 直接授权时不强制携带无关状态。
   - `ownward_curate(restore)` 强制核对目标当前 `assets.archive_op == expected_archive_op`（按批恢复核对 `archive_op` 匹配非空集合），恢复后仅在该资产尚未具备有效深度语义结果（`!HasSemanticResult`）时补入 `semantic_jobs`。
2. **全写/护入口幂等回执与最小墓碑化（杜绝删回执引发断线重试复活或同批重复创建）：**
   - `operation_receipts.results` 统一持久化紧凑无明文结构（写操作存 `[]MutationOutcome{Asset: {ID, Revision}, Purged?: bool, Error?: string}`，`curate / purge` 存对应无正文结构化状态回执；在 `B1` 同步将 `ownward_curate` 与 `ownward_purge` 纳入 `cmd/ownward/{connector_operation.go,information_control.go}` 的 `isAssetMutation`、`internal/rpcstream/scope.go` 的 `StorageTool`，并在 `CanonicalCallDigest` 与 `mutationDigest` 中同步剥离 `"client_operation_id"`，确保自动会话幂等与显式传 ID 重试摘要 100% 一致）。执行 `ownward_purge(asset | history | span_redact)` 时，**严禁整行删除 `operation_receipts`**，而是同事务更新命中的记录：清空任何非空 `Error` 字符串，且当 `scope="asset"` 时将该项标为 `Purged: true`（保留同批无关成功项 `B` 原样不动，亦不递增全库 `operation_generation`）。原客户端若因断线重放同一 `client_operation_id`，`lookupReceipt` 命中该行直接拦截重执行（**绝不重新 `prepare / newID / Publish`**），对 `B` 正常返回原幂等回执，对已擦除 `A` 返回明确错误 `"该操作目标已被彻底擦除，不再重放"`。 B1 的 `receipt_assets` 只索引资产与操作的对应关系，结果仍由原回执持有。按目标键查找并同事务更新命中项，导出剥离这个索引，恢复从回执重建。
3. **写锁外预暂存脱敏、留存原件唯一消歧匹配、`part=1` 重提与全载体实体清零门禁：**
   - **两个受控版本共用区间擦除规则。** `span_redact` 面向 `searchable_assets`。每个 span 的 `anchor_version` 选择定位版本（默认 `current`，另可选 `original`）；按 selector 或 rune 区间唯一定位待擦文本 S。目标带 `expected_revision`，显式定位或消歧留存原件时另带 `original_ref`，绑定本实例、资产及不可复用的原件载荷身份。允许同一笔请求分别定位只存在于两版之一的内容。另一版没有留存或不含 S 时保持该版逐字不变。另一版也含 S 时，默认用定位版的邻文寻找唯一对应区间；不能唯一证明对应位置则整笔拒绝。调用方已核对另一版时，可用 `counterpart_matches` 为其裸串 S 的每个命中明确提供唯一 selector 或版本内 rune 区间与精确原文，逐处指定 `redact` / `preserve`。保留仅用于用户授权保全的无关同串，须完整覆盖命中。邻文可区分时使用邻文；若整个版本只有该串，可凭已绑定的版本身份与全版唯一命中或精确区间核验。省略所需位置证据、覆盖不全、冲突、重复或版本漂移均拒绝；全部属保留项时不重写该版。不会因一条宽泛的“忽略另一版”放过未判明的裸串。
   - 两版分别合并同一位置且处分一致的区间；重叠冲突拒绝。替换可为空串，或用一对 ASCII 方括号包住 1–30 个字符。括号内仅允许英文字母、数字、下划线、连字符、冒号、空格及 U+4E00–U+9FFF 汉字，例如 `[已隐去]`。对本笔所有获授权擦除的完整目标串 S，在**两版分别完成所有区间拼接后的候选正文**中检查新形成的匹配。凡匹配包含新写入字符，或跨过一次或多次编辑新形成的连接（包括空替换后两段原本不相邻的旁文接合），均属于本笔新造的匹配，拒绝整笔请求。完全映射到输入版本中同一段连续、未编辑旁文的原有无关匹配，按既有保全规则处理。这样可同时拦住标签原样写回、同批交叉写回、多个分别合法的标签拼回及标签与旧旁文拼回。比较只针对被改写的版本及本笔目标串；利用已有区间映射与有界流式匹配，跨块/超长目标保留必要的受控临时定位，不按单个标签长度截短目标串。校验完成后才允许原子发布。 目标串、邻文、选择器及命中片段仅可在本次受控工作区内比对；成功、拒绝或中断均不得将这些内容写入回执、错误文本、诊断或审计日志。拒绝仅返回目标序号、版本及冲突原因，临时资料随请求结束或异常恢复回收。
   - 以 64 KiB 块在写锁外只暂存确需改写的版本。各改写版本独立剔除与被擦区间重叠的显式关系，平移保留区间，按新正文重提 `part=1` 选择器。短事务内复核所有授权状态、两版载荷与纪元后原子提交，沿 §4.2.4 第 1 项按实际变更处理失效与物理回收。仅改原件时现行正文、修订及其有效依赖保留；现行载荷发生变化才推进正文修订并按活跃状态重排组织。回执按目标标明受影响版本。验收串起原件独有、现行独有、两版同一敏感事实、另一版仅含无关同串、版本漂移以及混合目标同事务清理。
   - **全载体实体清零完成门禁（`computePurgeScrubState`）：** `scope="history"` 对有无 `asset_originals` 均无条件保留现行干净 `assets.payload` 并清零 `asset_originals`、同资产全部历史 `payloads / reclaim_jobs` 及屏障前中断 `staging/ready` 载荷。三类 `purge` 统一要求后台在零外部模型依赖下将 **`scrub_payloads` 与屏障前 `reclaim_jobs` 分块/词法倒排、受波及旧派生组织与向量块（`invalidation_jobs(forget=1)`、`derived_reclaim`、屏障前 `lexical-rebuild-*` 工作库）、屏障前在途 `controlled_copies` 临时快照、以及涉及本操作目标资产的屏障前已准入交付租约（`inFlightDeliveriesForTargets == 0`）全部物理清零并完成 `WAL TRUNCATE + incremental_vacuum`** 后，方可将 `purge_operations.state` 从 `'cleaning'` 置为 `'completed'`。 对 B3 的易失定位材料，相关清理须确认受屏障影响的在建、缓存和在用持有者已实际释放，才可结案；核验在源窗已读入、模型尚未返回时提交擦除，确认结案顺序和迟到结果。
4. **保留整项删除墓碑的受控备份与目录锁内空白目录即刻恢复（根治 `#12`）：**
   - `ownward backup`：**若存在任何 `purge_operations.state = 'cleaning'` 在途擦除，直接拒绝备份请求**；拷贝前在 `controlled_copies(id, epoch, state, temp_path, destination_path)` 登记 `.backup-*.tmp`（异常中断或并发 `purge` 仅按 `temp_path` 销毁未发布的 `.backup-*.tmp` 临时文件，**绝不触碰或删除 `destination_path` 处用户既有文件**）；在私有快照 `stripArchiveDerived` 中清空全部派生表、`reclaim_jobs`、`scrub_payloads`、`staging_owners`、`reclaim_estimates` 以及 `scope IN ('history','span_redact')` 的已完成操作记录，并**按两层精确载荷边界清理残余明文与孤儿索引后再 `VACUUM`**：① `payloads / content_chunks` 严格仅保留 `searchable_assets.payload UNION (asset_originals.payload JOIN searchable_assets)`；② **`explicit_links`、`lexical_contexts`、`lexical_documents`、`lexical_payload_ids`（及失去文档引用的 `postings`）严格仅保留 `searchable_assets.payload`，并按 `searchable_assets JOIN lexical_documents` 重算对齐 `lexical_stats`**（彻底杜绝被覆盖旧载荷与历史原件的关系/词项摘要外泄或产生外键孤儿行——`B1` 由存储层单测直接断言两层边界与非空表白名单，`B4` 同步刷新 `adapters/core/{verify,test_verify}.py` 表列查询后全套联验）；③ **完整保留无明文的整项擦除墓碑 `purge_operations(scope='asset' AND state='completed')` 及对应 `purge_targets(operation, asset, revision)`**；发布前在互斥锁下复核 `access_header.revision` 与 `deletion_epoch` 均未变（与 `purge` 屏障严格互斥）后执行跨平台同目录禁覆盖原子重命名。
   - 所有已接受的 `execute` 均可凭服务端 `operation_id` 对账。完成操作在私有备份快照剥离过程行前固化一个无正文的终态回执。提供客户端键时沿用已有回执，未提供时用隔离于客户端幂等键的服务端操作身份。以操作号索引同一份终态回执，`status` 先取仍存在的账本，已剥离时在同一体系与权限范围读取该回执。三种 scope 恢复后均能返回同一操作的 `completed`，客户端重放沿用同一证明；未知操作号明确报未找到。不保留敏感串、定位串或原件内容。
   - `ownward restore`：**强制要求目标 `<data-dir>` 为空白目录（或含同一备份未完结 `restore.json` 幂等续接）且无活动服务**，**先获取目标 `<data-dir>` 独占目录锁**，暂存区严格建在 `<data-dir>/.restore-staging-*` 内部；只读校验首发 `sqlite_format == 1` 与 SHA-256/`integrity_check`（若备份 `derived_schema / derived_layout` 与当前程序不同则保持空派生并刷新 `store_compat` 为当前空派生契约），完成三态原子切换与实例游标签名密钥轮换后**立即返回成功**，移除前台同步全库向量重建。

#### 4.2.5 回环分权路由、跨进程交付准入租约与引用计数不断连传输（`#1, #19`）

1. **回环双 `HTTPBridge` 有界排队隔离：** `/mcp` 前台桥采用绑定 `r.Context()` 的有界 FIFO 等待队列（排队容量 `64`，进入内核后受 `20,480 KiB` 共享预算约束并行执行），`/mcp/semantic` 采用独立 `HTTPBridge`（排队 `16`），使后台 5 秒 `ownward_semantic_jobs(wait)` 长轮询永不占用前台排队与执行通道。
2. **连接器精确断连重连与引用计数会话退役：** 连接器仅在底层套接字/管道传输断开（EOF、连接拒绝/重置、管道破裂）时重连，对合法 HTTP/JSON-RPC 响应（含忙状态）绝不误重连；切换会话时采用原子在途计数 `retireSession(old)`，待 `old` 上在途调用归零后再 `old.Close()`，绝不误杀同 stdio 会话并行调用。
3. **全链路连续交付准入租约、心跳保活与唯一最终提交分界点（`B1` 存储契约 + `B4` 传输全闭环）：**
   - **B1 的交付范围由资料目录的唯一写者保管。** 守护根据生成材料时的依据核验直接资产、组织及递归输入，精确登记全部受保护来源。连接器只持有实例内不复用的随机 `lease_id`。四动作经现有常规凭据鉴权，`renew`、`reverify`、`release` 均按 ID 操作。成功回执含 ID、原授予删除纪元和到期时间，连接器可在守护重启后用同一 ID 续租。B1 到 B4 切换前保留无 `action` 的旧单次核验入口。B4 在守护内为刚生成的材料直接 `acquire`。
   - **授予。** 在同一读快照中按照原材料的依据求出去重的来源及核验版本，使用 SQLite 磁盘临时空间，有界分页。释放源读事务后，分批写入尚未生效的登记。最终短写事务核对体系、权限、资产及派生版本和删除屏障，原子发布完整登记。全局版本变化触发重新核验，允许无关变更后仍有效的材料交付。准备期间材料仍由守护保护；失败或中断的准备项交维护循环回收。全程不把整个依赖闭包复制到 Go 堆、HTTP 头、响应或心跳请求中。 登记分批期间缺任一来源均不可对外发放 ID。最终比较的是材料的原依据；全局戳一致可快行，发生漂移时须核对原来源版本、可见性和组织依赖。真实过期依既有最多三次重算及零字节错误帧规则处理。
   - **复核与替换。** 每份材料绑定一个已发布的登记。`reverify` 依据该登记复核原材料及现行访问权。复核失败时保留原保护直到材料关闭。重算产生新材料或新增来源时，在旧材料仍受保护时先取得完整的新登记，再交接、关闭旧材料并释放原租约。初次授予纪元及原材料范围不会随续租改变。释放幂等，未知或已释放的 ID 不能重建租约。
   - **重启与擦除结案。** 保留 5s 心跳与 15s TTL。旧代次已发布登记的来源仍在本机，存量库打开后保留启动观察窗，从守护实际可接收心跳起计满 15s 后才按失联规则处理；窗内续期直接接管原登记。离线独占操作不以自身运行时长认定连接器释放。擦除按索引核对屏障前授予且与目标相交的登记。已开始的写出、暂存及副本仍受保护，直至显式释放或按失联规则确认排空并完成受控残留清理；无关慢流不阻塞目标结案。恢复库使用新实例身份，旧 ID 无法在恢复库重新登记。
   - 在 `B4` 的 `internal/rpcstream/{http,client,scope,io}.go` 与 `host_connector.go` 闭合两跳零空窗交付：① 守护对 `/mcp/stream` 连接器响应完成 `acquire` 后通过 `DeliveryLeaseHeader` 将活跃 `lease_id` **连续移交**给 `client.go`（回环 HTTP 结束时不提前释放），使 `call.output` 驻留 `<data-dir>/runtime/stream-*` 排队期间全程处于租约与 `5s` 心跳保护下，彻底消除两跳间无租约明文空窗；② **以最终向宿主写出首字节前的 `reverify`（直连 HTTP 为写出响应首字节前的 `acquire`）作为唯一可撤回与不可撤回排序分界点**——若 `purge` 在 `reverify/acquire` 进入 `s.writeMu` **之前**已提交（或可读工具 3 次重算仍失配），立即关闭删净 `call.output` 暂存、调用 `release(lease_id)`，并在已写字节严格为 `0` 处返回 HTTP `200 OK` 合法 JSON-RPC `{"jsonrpc":"2.0","id":...,"result":{"isError":true,"content":[{"type":"text","text":...}]}}` 错误帧（覆盖 `scope.go:678-680` 无 `RetryCall` 分支，**不调 `closeAll()`**）；若 `reverify/acquire` 在 `purge` **之前**通过 `s.writeMu` 确认，则该笔交付合法进入不可撤回完整帧写出态（中途断流仅关连接绝不拼半截第二帧），`purge` 等待其流式写完执行 `defer call.Close() -> release(lease_id)`（或强杀超时）后再结案。 服务端和连接器将登记与这份具体输出一同交接；释放旧登记前确认该份暂存已关闭。重启时续租整条请求维持固定大小，不发送来源集合。
4. **回环端点精细分权（覆盖全量在线运维路由、删净零调用死路由并默认拒绝未知路径）：** 所有回环 HTTP 端点一律拒绝携带 `Origin` 头的请求（返 `403`），并按白名单严格两分（未列明的 `/__ownward/control/*` 路径一律默认返 `403/404` 拒绝，同步删净 `information_control.go` 中已无调用方的 `inspect`、`forget/*` 与 `product/*` `handleProductDelegation`）：① **常规服务凭据路由**（校验 `mcp-service.json` 的 `Authorization: Bearer <token>`）：精确涵盖 `/mcp*`、`/mcp/semantic*`、`/__ownward/service`（服务身份探活）以及连接器必需的低权限只读/交付验真端点 `/__ownward/control/identity`、`/__ownward/control/generation`、`/__ownward/control/verify-delivery`（`acquire/renew/reverify/release`），确保不持控制密钥的标准 `ownward mcp` 首日开箱即刻连通读写验真；② **本机物主特权控制路由**（强制校验独立 `0600`/ACL `mcp-control.json` 的 `X-Ownward-Control-Token`）：精确涵盖 `/__ownward/shutdown`、`/__ownward/control/backup`、`/__ownward/control/maintain`、`/__ownward/control/rebuild`（含 `status / cancel / run`），普通服务凭据调用特权路由一律返 `403`，且在 `HasPendingPurge(ctx)` 为真时 `/__ownward/shutdown` 返 `409 Conflict` 并维持空闲保活。

---

### 4.3 首发 `sqlite_format = 1` 统一表结构、纯权威从零重建与跨代遗产清退（`#1, #8, #9, #10, #12, #15, #18`）

#### 4.3.1 首发 `sqlite_format = 1` 定型表结构与首批消费者

产品未发版零外部存量用户，彻底废除 `v1 → v2 → v3` 叠层编号，直接将定型后的干净单库表结构确立为**首发 `sqlite_format = 1`**（`CurrentSQLiteFormat = 1, MinSQLiteFormat = 1`，本机统一主体常量收敛为 `LocalPrincipal = "local"`，组合清单 `current-collaborative.json` 同步置 `"sqlite_format": 1`）；保持 `page_size = 16384`、`auto_vacuum = INCREMENTAL`、`journal_mode = WAL`、`synchronous = FULL`、`secure_delete = ON`、`asset_schema = "ownward.information/v1"`、`derived_schema = "ownward.derived/v5"`（`derived_layout = 1`）及既有 `access_header / asset_originals / storage_migration` 列集合不变（**不新增 `access_header.control_revision` 与 `asset_originals.redacted_from_rev`**）：

1. **`assets` 表（移除旧 `deleted` 位与工作树死账列 `archive_reviewed`；`B1` 由 `Publish / Curate / Purge` 与全量查询入口读写消费）：**
   ```sql
   CREATE TABLE IF NOT EXISTS assets(
    id TEXT PRIMARY KEY, revision INTEGER NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL,
    kind TEXT NOT NULL, payload TEXT NOT NULL REFERENCES payloads(id),
    lifecycle_state INTEGER NOT NULL DEFAULT 0 CHECK(lifecycle_state IN (0,1)), -- 0: active, 1: archived
    retrieval_tier INTEGER NOT NULL DEFAULT 0 CHECK(retrieval_tier IN (0,1)),   -- 0: normal, 1: quiet
    archived_at TEXT NOT NULL DEFAULT '',
    archive_op TEXT NOT NULL DEFAULT '',
    CHECK(revision>0)) WITHOUT ROWID;
   CREATE INDEX IF NOT EXISTS assets_lifecycle ON assets(lifecycle_state,id);
   CREATE INDEX IF NOT EXISTS assets_archive_op ON assets(archive_op,id) WHERE lifecycle_state=1 AND archive_op<>'';
   CREATE INDEX IF NOT EXISTS assets_retrieval_tier ON assets(retrieval_tier,id) WHERE lifecycle_state=0;
   CREATE INDEX IF NOT EXISTS assets_browse_order ON assets(lifecycle_state,archived_at DESC,updated DESC,id ASC);
   ```
2. **`payloads` 与 `reclaim_jobs` 表（`B1` 同批完成写、清消费闭环）：**
   - `payloads` 含 `asset_id TEXT NOT NULL DEFAULT ''`、`source_epoch INTEGER NOT NULL DEFAULT 0` 及索引 `payloads_by_asset(asset_id, id)`：`Stage / Publish` 写入归属资产与快照纪元，`B1` 的 `Purge(asset|history)` 按 `asset_id` 检索全量历史/中断暂存载荷，写前校验按 `source_epoch` 拦截过期预暂存；
   - `reclaim_jobs` 含 `asset_id TEXT NOT NULL DEFAULT ''`、`created_del_epoch INTEGER NOT NULL DEFAULT 0` 及索引 `reclaim_jobs_asset(asset_id, created_del_epoch, payload)`：`Publish` 淘汰旧载荷时写入归属资产与当前 `deletion_epoch`，`B1` 的 `Purge` 与 `computePurgeScrubState` 按 `asset_id` 及 `created_del_epoch <= barrier_del_epoch` 精确核销屏障前待回收队列。
3. **`explicit_links` 表（持久化完整 `rel_type`，`B1` 由 `Publish` 写入、`navigation.go` 直通联立读取）：**
   ```sql
   CREATE TABLE IF NOT EXISTS explicit_links(
    payload TEXT NOT NULL REFERENCES payloads(id), ordinal INTEGER NOT NULL, target TEXT NOT NULL,
    rel_type TEXT NOT NULL, qualifies INTEGER NOT NULL CHECK(qualifies IN (0,1)),
    start_rune INTEGER NOT NULL, end_rune INTEGER NOT NULL,
    PRIMARY KEY(payload,ordinal)) WITHOUT ROWID;
   CREATE INDEX IF NOT EXISTS explicit_target ON explicit_links(target,payload,ordinal);
   ```
4. **物理擦除持久化账本与可见性视图（彻底删除 `forget_operations / forget_targets` 及工作树全部待批签名死字段）：**
   ```sql
   CREATE TABLE IF NOT EXISTS purge_operations(
    id TEXT PRIMARY KEY, principal TEXT NOT NULL,
    scope TEXT NOT NULL CHECK(scope IN ('asset','history','span_redact')),
    state TEXT NOT NULL CHECK(state IN ('cleaning','completed')),
    barrier_del_epoch INTEGER NOT NULL,
    started_at INTEGER NOT NULL, completed_at INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '') WITHOUT ROWID;
   CREATE INDEX IF NOT EXISTS purge_ops_state ON purge_operations(state,started_at,id);

   CREATE TABLE IF NOT EXISTS purge_targets(
    operation TEXT NOT NULL REFERENCES purge_operations(id),
    asset TEXT NOT NULL, revision INTEGER NOT NULL,
    barrier_source_epoch INTEGER NOT NULL DEFAULT 0,
    affected_versions INTEGER NOT NULL DEFAULT 0 CHECK(affected_versions BETWEEN 0 AND 3),
    PRIMARY KEY(operation,asset)) WITHOUT ROWID;
   CREATE INDEX IF NOT EXISTS purge_target_asset ON purge_targets(asset,operation);

   CREATE TABLE IF NOT EXISTS scrub_payloads(
    operation TEXT NOT NULL REFERENCES purge_operations(id),
    payload TEXT NOT NULL REFERENCES payloads(id),
    reason TEXT NOT NULL,
    PRIMARY KEY(operation,payload)) WITHOUT ROWID;
   CREATE INDEX IF NOT EXISTS scrub_payloads_payload ON scrub_payloads(payload,operation);

   CREATE VIEW IF NOT EXISTS live_assets AS
    SELECT a.* FROM assets a
    WHERE a.lifecycle_state=0
      AND NOT EXISTS(
        SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation
        WHERE t.asset=a.id AND o.scope='asset' AND o.state IN ('cleaning','completed'));

   CREATE VIEW IF NOT EXISTS searchable_assets AS
    SELECT a.* FROM assets a
    WHERE a.lifecycle_state IN (0,1)
      AND NOT EXISTS(
        SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation
        WHERE t.asset=a.id AND o.scope='asset' AND o.state IN ('cleaning','completed'));
   ```
5. **内聚单目录语义执行预算列、受控副本追踪与废弃游标表清零（`B1` 一次定型避免跨批改表）：**
   - `organization_execution` 在 `B1` 建表时**完整保留现役租约幂等、控制代次与后台单并发限流列及索引**，并直接内聚单资产执行限额、消耗与目标覆盖进度列（`asset TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE, request_id TEXT NOT NULL DEFAULT '', token TEXT NOT NULL DEFAULT '', system TEXT NOT NULL DEFAULT '', principal TEXT NOT NULL DEFAULT '', principal_revision INTEGER NOT NULL DEFAULT 0, deletion_epoch INTEGER NOT NULL DEFAULT 0, revision INTEGER NOT NULL DEFAULT 0, generation TEXT NOT NULL DEFAULT '', expires INTEGER NOT NULL DEFAULT 0, background INTEGER NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL DEFAULT 0, tokens_used INTEGER NOT NULL DEFAULT 0, max_tokens INTEGER NOT NULL DEFAULT 0, uncertain_state INTEGER NOT NULL DEFAULT 0, last_block_reason TEXT NOT NULL DEFAULT '', covered_end_rune INTEGER NOT NULL DEFAULT 0` + `CREATE INDEX organization_execution_attempt ON organization_execution(system,principal,request_id)`）：`B1` 由 `ClaimOrganizationAfter / Publish(含被 qualifies 目标重置) / invalidateBatch / Purge(asset)` 读写清理，`B2` 守护内 `OrganizationExecutor` 与 `ownward_semantic_work/submit` 直接消费额度与覆盖列而零改 `B1` 表结构；
   - `controlled_copies` 定型为 `(id TEXT PRIMARY KEY, epoch INTEGER NOT NULL, state TEXT NOT NULL, temp_path TEXT, destination_path TEXT) WITHOUT ROWID`（`B1` `backup.go` 写入：`temp_path` 供中断/并发擦除安全清删 `.backup-*.tmp`，清理逻辑严禁删除 `destination_path`）；彻底删除 `navigation_cursors` 表及 `cursor_expiry` 索引。
   - **跨重启交付登记属于本机运行态。** B1 在主库内维护 `delivery_leases`（数值主键、唯一随机 ID、准备/生效/回收状态、授予删除纪元、运行代次、到期时间和核验模式及版本戳）和 `delivery_lease_members`（租约主键、成员类别、资产或组织 ID、所需观测版本；复合主键去重，按资产 ID 和租约主键建交集索引）。成员表达材料涉及的资产及核验所需组织身份，保存既有活跃/归档可见性和递归依赖校验所需的事实。登记仅含标识和核验元数据。正文、摘要、来源文字与认证秘密均不入表。准备失败、释放及确认到期的登记由已有维护循环分批回收。导出剥离两表数据，恢复后两表为空，实例身份轮换。B1 建表即由四动作、擦除、备份恢复消费，B4 只接传输。 状态转换与材料可见性在同一写者处排序。未激活项不具有交付资格，已释放项立即不再接受续租；物理行由按租约键有界的清理批次回收。关停、备份与恢复均核对运行态归属，清理失败继续保留记录并重试。 租约写入按运行态记账，不推进资产、派生、删除或业务写入纪元。擦除收尾纳入屏障前相关登记的残余清理。

#### 4.3.2 极简二分支兼容门禁与 `ownward rebuild` 纯权威从零重建（根治 `#18`）

彻底删除 `migrate.go` 与一切跨版本格式转换分支后，在 `internal/assembly/compat.go`、`internal/boundedstore/compat.go` 与 `deployment_archive.go` 中收敛为清晰的百余行二分支门禁：
1. **权威契约硬门禁。** 首发 `sqlite_format = 1`、`storage_format`、`asset_schema` 以及资产、原件、明确关系、控制头/访问头、删除屏障、幂等回执等不可重建事实的实际结构与身份须匹配。未知权威格式、更高的不受支持布局、冲突身份、完整性错误及列明的旧审批/迁移废表均拒开并保留原库。正常运行还核对当前程序所需的派生与执行表形态；备份和离线重建先判断权威是否可读，再分别判断可重建结构。对原库中需要约束当前操作的控制状态（如在途擦除）必须能安全判定，不能据缺列推断“已完成”。
2. **派生差异与权威恢复。** 在权威契约、身份和必要屏障完整时，较旧的纯派生结构、派生契约或向量空间不符返回 `ActionUpgradeRequired`（`ChangesFormat=false`），允许离线独占 `backup`、`rebuild`。离线导出在持目录锁的只读权威连接上工作，无需先按现行派生 DDL 完成正常开库。备份使用明确的权威表列和 §4.2.4 两层载荷边界在私有快照生成本版干净归档；旧词法布局不兼容时，从权威文本在备份侧构建可立即查询的词法索引。备份不执行旧派生布局的现行生产查询。执行/交付租约是有生命周期的控制状态，只在确认原库在途义务处置安全后更换其结构；干净备份和新实例不接续旧实例的运行租约。离线重建只重建明确属派生域的表、索引和视图，使用当前 DDL、权威 `searchable_assets/explicit_links` 和有效性戳建立新世代，重排语义作业时只取 `live_assets`。重建中断保全权威事实、可恢复的进度及仍有效的旧代次；完成后原子激活候选并刷新 `store_compat`。同布局在线重建继续使用有界追赶与短切换。校验用真实不同列结构的向量/组织库走完离线备份、空白恢复、从零重建，并用损坏权威控制头做拒绝对照。
   - 两种重建模式的初始扫描和增量追赶均按同一 `(资产 ID, revision, payload)` 核验。分块读取或解析失败时，先核对调用取消及当前权威是否仍指向所选版本。已替换或擦除时，放弃旧版本并清理该次临时统计，按有界批次追赶；仍为当前版本时保留真实的完整性或 I/O 错误。最终短事务再次核对在线验证所依据的版本。

#### 4.3.3 隔离工作树 `67+6` 黑白名单、近七千行迁移/前朝兼容遗产清退与全仓文档收口（`#1, #2, #5, #6, #10, #15`）

`E:/Dev/ownward-info-deletion-task/worktree` 仅在第 14 步 `B1` 作为**只读参考取料源**，严禁 `git merge / cherry-pick / checkout` 整包考入：

- **白名单（只读净取并适配至首发 `sqlite_format = 1` 纯直通架构的底座机制）：**
  - 存储、权限与物理清扫底座：`internal/boundedstore/{store,access,control_authority,assets,links,payload,originals,lifecycle,invalidation,maintenance,maintenance_schema,maintenance_vectors,lexical,lexical_rebuild,vectors,organization,organization_jobs,semantic_work,graph,navigation,name_source,rebuild,retrieval_state}.go` 中的 `lifecycle_state / retrieval_tier` 双维字段、`payloads.asset_id / source_epoch`、`reclaim_jobs.asset_id / created_del_epoch`、`live_assets / searchable_assets` 视图、从 `lifecycle.go`（`2,578` 行）剥离净取的无审批直通 `Curate / Restore / purgeAssetsBatch / scrubPayloadBatch / computePurgeScrubState / finishPurge` 零模型分块擦除、向量块重写与 `WAL TRUNCATE + incremental_vacuum` 物理回收骨架。
  - 受控备份与原子发布底座：`internal/boundedstore/{archive_assets,backup,deployment_archive,replace_windows,replace_other,publish_linux,publish_other}.go` 与 `cmd/ownward/{acl_windows,acl_unix}.go` 中保留已完成整项删除墓碑的 `stripArchiveDerived`、`controlled_copies(temp_path, destination_path)` 追踪、跨平台禁覆盖原子发布与 ACL 收紧（**彻底剥离并拒入其中的 `migrate`、`v1/v2→v3`、`owner_drafts`、`frozen/retired` 分支**）。
  - 契约、内核流式与守护控制面底座：`internal/contract/{bounded_asset,catalog,control,information_change,information_control,product}.go`、`internal/informationcontrol/{control,product,lifecycle}.go`（仅取直通转发骨架）、`internal/core/{streaming,streaming_lifecycle,streaming_lifetime,streaming_product,streaming_read,streaming_result,streaming_search,streaming_semantic_work,streaming_submit}.go`、`internal/rpcstream/{scope,control_client_test}.go`、`cmd/ownward/{main,information_control,shared_mcp}.go`、`internal/performance/production_storage.go` 及 `benchmarks/acceptance/suite/{adapters/core/verify.py,adapters/product/verify.py,adapters/product_resource/verify.py,adapters/product_resource/test_verify.py,kernel_iteration_stage4_latency_data.py}` 中仅与 `live_assets / searchable_assets`、`source_epochs` 精确交付拦截、服务/特权双层回环鉴权及在途 `cleaning` 禁停守卫相关的纯直通骨架（其余如 `internal/productrules/rules.go`、`internal/adapter/mcpserver/{server,streaming}.go`、`manifests/compositions/v1/current-collaborative.json` 按本节 `v6` 规则、12 工具与 `sqlite_format = 1` 全新编写并重封）。
- **黑名单（100% 拒入并从目标实现中彻底清零的跨代迁移、前朝兼容与审批死账）：**
  - 严禁拷入跨代迁移与前朝废案兼容分支：工作树 `6,133` 行 `internal/boundedstore/migrate.go` 全文、`MigratingMarkerFormat / legacyUpgradingMarkerFmt`、`MigrationJournal`（`migrate.json`）、`DraftExportManifest`（`export-drafts / --drop-drafts / --draft-export`）、`OwnerDraftCount / OwnerWorkEpoch`、`LegacyFrozen / LegacyRetired / --new-system-id`、`checkLegacyBlockingArtifacts`（`protected/transfers/upgrade.json/service-probing.flag/handover.json`）、`config.go` 中的 `desktop.json`（`ownward.desktop/v1`）与 `authority/control.json` 寻址分支，以及仓外 `E:/Dev/ownward-info-deletion-task/isolated-env/{baseline-v2,specs/five-dim-and-20k-gate-spec.*}`。
  - 严禁拷入审批表字段、接口与状态：`internal/{boundedstore,informationcontrol}/lifecycle.go` 中的全部待批状态机（`IssueOwnerChallenge / DecideLifecycle / AckArchived`、`pending_confirmation / bulk_remove / cancelled / expired / superseded`、`request_state / frozen_scope_hmac / challenge_nonce / expires_at / request_json`、`lifecycle_targets.staged_*`）、`assets.archive_reviewed`、`access_header.control_revision`、`asset_originals.redacted_from_rev`、`MaxUnreviewedArchived = 20`、`authority_header.owner_verify_pubkey`、`cmd/ownward/lifecycle_cli.go`、`Propose* / Confirm* / Cancel* / OwnerDecisionVerifier / ed25519` 及 5 工具碎片化维护接口。
- **主仓既有迁移包袱、死代码与外挂清退清单（按首次耦合碰撞批在 `B1 / B2 / B4` 前置干净退场，严防死代码二改、误伤核心安全单测与现役门禁夹具）：**
  - `B1` 删除：**`internal/boundedstore/migrate.go`（`5,687` 行）**、在拆出保留非迁移核心防线单测（`TestUnit1PersistentSourceEpochBarriersD1D2D3` 级联屏障、首发形态/`asset_originals` 物理字节擦除及双恢复实例隔离测试，迁入 `unit1_epochs_and_purge_test.go` 适配首发 `sqlite_format=1` 与 `Purge`）后删除 **`internal/boundedstore/unit1_v2_migration_and_epochs_test.go`**、同步删除 `internal/boundedstore/unit3_wal_and_pack_test.go` 中的 `TestUnit3MigrateV1PendingVectorFilterRepairNoErrNoRows`、删除 `internal/boundedstore/forget.go`、`internal/core/streaming_forget.go`、`internal/core/streaming_preview.go`、`internal/informationcontrol/forget.go`（同步将 `forget_conflict_test.go / forget_terminal_test.go` 改写为 `purge` 单测并更新 `control_test.go / information_change_test.go`）、`cmd/ownward/unit1_forget_tty_windows_test.go`、`internal/boundedstore/retrieval_schema.go` 中的 `navigation_cursors` 表及 `nav2:` 游标分支、**一并在 `B1` 删净 `internal/contract/operation.go` 的 `LegacyDigests` 及其全部调用链（`internal/rpcstream/scope.go` 的 `LegacyCanonicalCallDigests`、`internal/core/streaming.go:273-294` 与 `internal/boundedstore/assets.go:227`）**、**前置在 `B1` 删净非流式死实现 `internal/adapter/mcpserver/server.go` 的 `Server / New`（保留 `server.go` 的 Schema 结构体与 `Desc*` 常量，裁去 `server_test.go` 非流式用例，收敛 `cmd/ownward/storage_server.go` 与 `host_connector_test.go`）和引用 `LocalPrincipalV2` 的死外挂 `cmd/ownward/{codex_connect,host_materials,information_use,information_use_test}.go`、`cmd/ownward/host_materials_test.go`（先将其 `L30–66` `TestHostCheckBatchWaitingCost` 迁入 `host_connector_test.go` 后整文件删除）、`internal/hostmaterials/`（整包）**，同步将 `cmd/ownward/organization_{host,status}.go`（暂留至 `B2` 退场）与 `internal/core/semantic_capability_test.go:126` 的 `LocalPrincipalV2` 刷新为 `LocalPrincipal`，删净 `contract/control.go`（移除 `LegacyAccessControlStateSchema / LegacyHandoffState / LegacyAccessState / HandoffPhase / ValidateInspectHeader`）、**横扫 `internal/boundedstore` 全包全部存活 `.go` 文件（现有 `48` 个存活非测试 `.go`，含全部 `28` 个带 `v1/v2 / owner_drafts / deleted / forget_* / navigation_cursors / nav2: / Legacy* / checkLegacyBlockingArtifacts / DeferForgetCompletion / DeferProbingMutations / SetOnAdmitted / EnableForgetCompletion` 旧引用的实现文件及包内全部 `*_test.go`）一次清退旧 SQL 与旧符号**，同步对齐 `informationcontrol` 全包、`assembly` 全包、`core` 全包 `*_test.go`、`rpcstream` 全包、`performance` 全包（含 `production_storage.go:787` 删 `WHERE deleted=0` 及 `run_test / lexical_rebuild_isolation_test`）、`config` 全包、`cmd/ownward` 全包（拆净 `addMaterialTool / addOrganizationDemand`、旧 `shutdownSharedMCP`、零调用路由 `inspect / forget/* / product/*` 及旧 CLI/旧 `v2` 冻结交接/`LegacyCanonicalCallDigests` 死测，收敛 `config.Load` 为 `--data-dir > OWNWARD_DATA_DIR > AccountRoot()/Library`），并刷新重封 `manifests/compositions/v1/current-collaborative.json`（置 `"sqlite_format": 1`、移除 `"migration_source_git"`）。
  - `B2` 删除：**前置在 `B2` 删净外置组织状态库、宿主私绑包与启发式组装死分支**——删除 `internal/organization/journal.go`（清退 `<data-dir>` 外 `execution.sqlite`，同步适配 `internal/organization/runtime_test.go`）、`cmd/ownward/organization_{host,state,status,connector}*.go`（共 8 文件）、在将 `L62–108` `runConnectorIO` 作用域释放测试迁入 `host_connector_test.go` 后删除 `cmd/ownward/organization_{lifecycle,registration,renewal}_test.go`（共 3 文件）、移除 `cmd/ownward/host_connector.go` 的 `organizationHost` 挂载、`internal/codexplugin/`（整包，同步移除 `internal/releasebundle/bundle.go` 对 `codexplugin.Write` 的调用与导入）、`internal/semantics/openai.go`（将 `internal/semantics/openai_test.go` 中 `NormalizeAnalysis` 测试拆留至 `organization_test.go` 后删 `OpenAI` 死测）、`internal/semantics/provider.go` 中的 `Heuristic` 及引用它的 `internal/assembly/assembly.go` `Organized` 分支（同步整包更新 `internal/assembly` 含 `assembly_test / bounded_module_interleaving_test / bounded_module_lifecycle_test`、`internal/core` 全包生产与 `*_test.go` 含 `streaming_rebuild_test` 长文保底向量与 `local_vector_ready` 计数、以及 `internal/adapter/mcpserver` 全包含 `server.go` 与全部 `*_test.go`），在 `cmd/ownward/shared_mcp.go` 直接挂载新守护内 `OrganizationExecutor` 并刷新重封 `current-collaborative.json`（清除 `"semantic_degradation"` 旧键）。
  - `B4` 删除：`internal/adapter/mcpserver/streaming.go` 中的 `RunIO`、`internal/systemmetrics/`（整包）、`integrations/python/ownward_information_use.py`、`benchmarks/support/{information_use_flow,test_information_use_flow}.py`、`benchmarks/longmemeval_s/{semantic_representation,organization_repair,test_organization_repair,test_scoped_organization,test_source_semantic_representation,migrate_materials,test_migrate_materials}.py` 私搭转换修复与平文件迁移死脚本/死单测、以及 `#10` 核实的各包零调用孤立死函数；**在 `benchmarks/acceptance/suite/fixtures/kernel_iteration_v2/` 静态封存历史 V2 `semantic_representation.py` 与最小 V2 `run/protocol` 兼容夹具，将历史候选自检模块 `benchmarks/acceptance/suite/kernel_iteration_{validation,blind_gate,blind_suite,candidate_resource_cost,longmemeval,stage4_resource_cost_*}.py` 及其 `test_kernel_iteration_*.py` 改绑至该静态夹具/`frozen_inputs`（剪断 `_load_longmemeval_module` 与 `long_root / "semantic_representation.py"` 对现役目录的动态加载），并将直跑现役二进制的 `kernel_iteration_stage4_latency_{data,real_scale,...}.py`、`kernel_iteration_reader_reliability.py` 等其余 `kernel_iteration*.py / test_kernel_iteration*.py` 同步对齐首发 `sqlite_format = 1`、紧凑回执与 `/mcp/semantic`**；同步在 `benchmarks/support/ownward_mcp.py`（及 `test_ownward_mcp_transport.py`）解析 `semantic_endpoint` 暴露 `semantic_client` 并补齐 `curate/purge` 写集合，将现役 `benchmarks/longmemeval_s/{run,prepare_materials,test_prepare_materials,test_run}.py`、`benchmarks/acceptance/suite/{binding,community,execution_community,preflight,test_binding,test_community,test_preflight,test_product_replay}.py` 与 `adapters/{core,product,product_resource}/{verify,test_verify}.py` 100% 切至公开原生契约与首发 `sqlite_format = 1`，**完整保留不误删** `benchmarks/acceptance/migration/v1`、`internal/kernelv2candidate` 及活跃门禁夹具 `cmd/ownward-frontier`（在 `B2/B3` 同步对齐 `cmd/ownward-frontier` 与 `streaming_product.go` 契约使每批编译与门禁常绿）。
- **上下游误导源文档与挂起临时资产清盘闭环（根治 `#15`）：** 第 5 步完成上游 `docs/product/*` 全 5 篇、`engineering-backlog.md` 以及两份历史/挂起任务单（`information-deletion-optimization.md`、`core-memory-foundation-convergence.md`）顶部归档止血双签净源；第 13 步按授权取消暂存并删除 `first-three-modules-product-audit.md`、`temp-information-deletion-ux-issues.md` 及仓外 `isolated-env/{baseline-v2,specs/*}`；待 `B4` 全仓源码双签冻结后，于第 15 步一次性同步校准 [overview.md](../architecture/overview.md)、`docs/modules/*`、[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md)、[engineering-backlog.md](../workbench/engineering-backlog.md)、[final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md)、[information-use-exploration.md](../engineering/information-use-exploration.md)、[docs/README.md](../README.md)、`acceptance-system.md` 与根 [README.md](../../README.md)，确保跨代迁移与前朝废词在全部现行文档中 100% 零残留。

---

### 4.4 零返工拓扑代码批次划分与第 14 步预展开执行子图

#### 4.4.1 四批次耦合域拓扑与每批可编译可验证不变量

按真实代码包与持久表耦合边界划分为 **4 个单向递进、每批全仓 `go build ./... && go test ./...` 编译与单测全绿、零空置死表/死列、`internal/contract` 按实现职责同批切片且默认不回改前批已定型契约文件/表结构的正交批次**（每批收尾均运行全仓 `go build ./...`、全仓 `go test ./...` 与 `ownward-composition seal/verify`）：

下表的“零回改”是边界未变时的交付路线。若真实数据证明确须调整已定型边界，先回第 8 步比较易失与持久替代，重算构建、恢复、擦除、20,000 条派生比、20 MiB 工作预算及 270 MiB 进程树；在第 9–11 步确认修改范围和受影响的契约、表及消费者，再按原批次门禁重签这些边界。其余签收与证据沿用。本轮易失定位方案无需新持久表。

| 批次 | 耦合域主题与覆盖问题 | 触及核心包与边界 | 单批自洽、零死列与零返工保证 |
| :--- | :--- | :--- | :--- |
| **批 1（`B1`）** | **砍净近七千行跨代迁移/前朝兼容与非流式死服务、定型首发 `sqlite_format = 1` 与 `boundedstore` 全包 `searchable_assets` 可见性、直通级联维护（`curate/purge`）与无条件观测窗连续交付租约契约、显式关系直通、两层净剥离保墓碑备份与即刻恢复、`derived_schema` 从零重建闭环、回环分权路由与 8 命令 CLI**（`#1, #8, #9` 存储层、`#10` 迁移/`LegacyDigests`/死外挂、`#12, #18`） | **凡涉改 Go 包一律覆盖包内全部生产 `.go` 与全部 `*_test.go`：** `internal/domain`、`internal/contract/{bounded_asset,catalog,control,information_control,operation,contracts_test}.go`（定型存储/控制/维护/回执墓碑契约与 `LocalPrincipal`、删 `LegacyDigests`；**读写检导 DTO `product.go / information_change.go` 留至 `B2/B3` 与流式实现同批演进，杜绝跨批断编**）、`internal/config`（全包）、`internal/boundedstore`（**全包全部 48 个存活非测试 `.go` 与全部 `*_test.go`：删 `migrate.go` 与 `forget.go`、拆留 `D1/D2/D3` 与原件擦除单测后删 `unit1_v2_migration_and_epochs_test.go` 及 `unit3` 迁移死测**、定型首发 `sqlite_format=1` 全表含 `organization_execution`、`assets_browse_order` 与 `verifySQLiteShape`、全包一次清退 `deleted/forget_*/nav2:` 并闭合 `searchable_assets` 可见性、`DeliveryBasis.AllowArchived`、空派生自动 `InitializeGeneration`、`update` 结转关系豁免、`Publish` 写 `rel_type`、`navigation.go` 直通读 `explicit_links.rel_type`、`o.state <> 'retired' AND source_epoch = old_source_epoch` 纪元结转、过滤/清零解耦、`part=1` 重提 + 原件逐处消歧与未判明裸串拒止、无条件 `15s` 观测窗 + 四动作交付租约〔兼容空 `action`〕、两层剥离保墓碑 `backup` 与空白锁内 `restore`、`rebuild.go` 仅 `JOIN live_assets` 入 `semantic_jobs`）、`internal/assembly`（全包）、`internal/informationcontrol`（全包，含 `forget_conflict/terminal_test` 改写为 `purge` 单测）、`internal/core`（全包）、`internal/adapter/mcpserver`（全包，删非流式 `Server/New` 保 `server.go` Schema 结构体）、`internal/rpcstream`（全包）、`cmd/ownward`（全包，拆留 `TestHostCheckBatchWaitingCost` 后删 `codex_connect/host_materials*/information_use*` 与 `internal/hostmaterials`）、`internal/performance`（全包，含 `production_storage.go` 删 `WHERE deleted=0`）、`manifests/compositions/v1/current-collaborative.json`（置 `"sqlite_format": 1`、去 `"migration_source_git"` 重封） | 首发 `sqlite_format = 1` 全表列、`boundedstore` 全包可见性、控制/维护契约切片、非流式死服务/`LocalPrincipalV2`/`Forget` 全部调用与单测在 `B1` 一次闭合，全仓 `go build ./... && go test ./...` 全通；`B2–B4` **零回改** `B1` 表结构与控制/维护契约 |
| **批 2（`B2`）** | **适配 `512` Token 的 `<= 320B` 流式分窗保底向量、连续前缀可续取公开语义组织契约（含三态 `uncertain` 落点）内化、守护内跨平台 `OrganizationExecutor` 挂载及外置 `journal/codexplugin/Organized` 清退**（`#2` 三态组织与去刷屏、`#3, #14`、`#10` 外置组织库与启发式分支退场） | **凡涉改 Go 包一律覆盖包内全部生产 `.go` 与全部 `*_test.go`：** `internal/contract/{product,catalog}.go`（更新 `OrganizationState`〔及 `core/types.go` 别名〕三态状态与可选 `Error`、移除 `RequiredAction` 与 `PendingOrganization*`）、`internal/core`（**全包生产 `.go` 与全部 `*_test.go`**，含长文分窗保底向量、`streaming_rebuild_test` 长文保底向量与 `local_vector_ready` 计数断言、`semantic_capability_test`、`unit2_delivery_and_budget_test`、`unit3_joint_diag_test`）、`internal/boundedstore`（全包生产与 `*_test.go`：按 `searchable_assets` 独立补保底向量、消费 `B1` 持久额度与连续前缀 `covered_end_rune`、新 `token` 接管清零前缀保额度、`SubmissionUncertain` 落 `local_vector_ready` + `error` 出队）、`internal/semantics`（全包含 `organization_contract.json`，删 `openai.go` 拆留 `NormalizeAnalysis` 测试、删 `Heuristic`）、`internal/semanticstream`（全包）、`internal/assembly`（**全包生产与全部 `*_test.go`**，删 `Organized` 分支并同步 `assembly_test`、`bounded_module_interleaving_test`、`bounded_module_lifecycle_test` 三态断言）、`internal/adapter/mcpserver`（**全包生产与全部 `*_test.go`**，含 `server.go` 移除 `PendingOrganization*` 别名与补 `SemanticWorkInput.PassageOffset`、`streaming.go` 及 `server_test / streaming_schema_test / streaming_deferred_test / streaming_recovery_test` 等全套单测）、`internal/organization`（全包 `runtime, runtime_test`，删 `journal.go`）、`internal/releasebundle`（拆 `codexplugin.Write`，删 `internal/codexplugin`）、`cmd/ownward`（**全包生产与全部 `*_test.go`**，挂载守护内执行器并删 `organization*` 全 11 文件〔拆留 `L62–108`〕）、`cmd/ownward-frontier`（全包）、重封 `manifests/compositions/v1/current-collaborative.json`（去 `"semantic_degradation"`） | 在 `B1` 已闭合存储上落地 `<= 40,960 B` 分窗向量、连续前缀覆盖门禁与守护内执行器并同步卸掉外置 `execution.sqlite / codexplugin / assembly.Organized`，全仓 `go build ./... && go test ./...` 全绿，零回改 `B1` |
| **批 3（`B3`）** | **写改紧凑回执（含可选 `clarifications` 闭环 `basis`）与 `patches`（含 `part=1` 重提）局部修订、前置统一场景与三态 `scope` 检索（含 `query=""` 键集跨页）、整边优先、超大边证据可续读的 `nav3:` 导航、来源内有界候选定位、精核及实际覆盖续扫与前进保证批量扩读核验闭环**（`#4, #5` 核心读取、`#6` `basis`、`#7, #9` 一跳扩展、`#11, #13, #16, #17`） | **凡涉改 Go 包一律覆盖包内全部生产 `.go` 与全部 `*_test.go`：** `internal/contract/{product,information_change,catalog,rules}.go`（**同批一次性定型去 `Information` 保留可选 `clarifications? / has_unshown_clarifications? / basis?` 的紧凑写改回执、`UpdateInput.Patches`、扁平分段 `ReadInput/ReadResult`、三态 `SearchInput/SearchHit`、`NavigateInput.IDs` 与节点去 `Cues`、批量 `EvidenceReadInput/Result` 终态 DTO**）、**`internal/informationcontrol`（全包生产与全部 `*_test.go`：对齐 `product.go` 接口实现及 `control_test / purge_conflict_test / information_change_test` 全部单测）**、`internal/core`（**全包生产 `.go` 与全部 `*_test.go`**）、`internal/adapter/mcpserver`（**全包生产与全部 `*_test.go`：同步更新 `server.go` 全部读写检导输入/输出 Schema 结构体与 `Desc*` 常量、`streaming.go` 及 `server_test / streaming_schema_test / streaming_test / streaming_replay_test / streaming_recovery_test` 等全部单测**）、`internal/assembly`（全包生产与全部 `*_test.go`）、`internal/boundedstore`（全包生产与全部 `*_test.go`）、`internal/retrieval`（全包）、`internal/derived`（全包）、`internal/productrules`（`v6`）、**`cmd/ownward`（全包生产与全部 `*_test.go`：含 `main_test.go` 紧凑写回执解码、`host_connector_test`、`bounded_storage_test`、`deferred_connector_test`、`unit2_*`）**、`cmd/ownward-frontier`（全包）、重封 `manifests/compositions/v1/current-collaborative.json`（`rules v6`） | 同批定型产品读写检导终态 DTO（含写改可选 `clarifications` 闭环）与全部流式实现、Schema、同域 RRF、正确证据累计时限与真实覆盖续扫与 `48k` 前进保证续页，全仓 `go build ./... && go test ./...` 全绿，零回改 `B1–B2` 表结构及控制/维护/语义契约 |
| **批 4（`B4`）** | **默认 12 工具面板与 `/mcp/semantic` 物理分轨、跨进程连续交付租约（含 `client.go` 零空窗移交与心跳保活）与双桥有界排队不断连传输、残余死代码/Python 私搭层清盘、`kernel_iteration_v2` 静态夹具隔离与评测套件同轨收口**（`#2` 面板、`#5/#6` Python 外挂、`#10` 残余死代码、`#19` + 末批跨批全仓内聚与零垃圾总把关） | **凡涉改 Go 包一律覆盖包内全部生产 `.go` 与全部 `*_test.go`：** `internal/rpcstream`（全包生产与 `*_test.go`：接线 `B1` `verify-delivery` 四动作连续租约、消除 `runtime/stream-*` 明文空窗与 `reverify` 首写前 `200 OK` `isError: true` 分界点）、`internal/adapter/mcpserver`（全包生产与 `*_test.go`：`server.go / streaming.go` 删 `RunIO`、分轨 `/mcp` 12 工具与 `/mcp/semantic` 4 工具并更新全部分轨单测）、`cmd/ownward`（全包生产与全部 `*_test.go`：含 `shared_mcp, connector_operation, host_connector, streaming_connector, main` 及 `deferred_connector_test, host_connector_test, main_test, unit2_*`）、清退 `internal/systemmetrics`、`ownward_information_use.py`、`support/{information_use_flow,test_information_use_flow}.py`、`longmemeval_s/{semantic_representation,organization_repair,test_organization_repair,test_scoped_organization,test_source_semantic_representation,migrate_materials,test_migrate_materials}.py` 及各包孤立死函数、**更新 `benchmarks/support/ownward_mcp.py`（及 `test_ownward_mcp_transport.py`）解析 `semantic_endpoint` 暴露 `semantic_client` 并补齐 `curate/purge` 写集合**、**在 `acceptance/suite/fixtures/kernel_iteration_v2/` 封存历史 V2 夹具并将历史自检 `kernel_iteration_{validation,blind_gate,blind_suite,candidate_resource_cost,longmemeval,stage4_resource_cost_*}.py` 改绑静态夹具，其余跑现役二进制的 `kernel_iteration*.py`（含 `stage4_latency_{data,real_scale}`、`reader_reliability`）及全部 `test_kernel_iteration*.py` 对齐 `sqlite_format=1`、紧凑回执与 `semantic_client`**、同步收严 `benchmarks/longmemeval_s/{run,prepare_materials,test_prepare_materials,test_run}.py` 与 `acceptance/suite`（`{binding,community,execution_community,preflight,test_binding,test_community,test_preflight,test_product_replay}.py`、`adapters/core/{verify,test_verify}.py`、`adapters/product/{verify,test_verify}.py`、`adapters/product_resource/{verify,test_verify}.py`〔以 MCP `create` + `ownward stop` 替已删 CLI `create` 预种冷测且清净 `runtime/*.json`、`local_vector_ready`、紧凑回执与 `sqlite_format==1`〕）及 `manifests/compositions/v1/current-collaborative.json` | 接入传输全闭环接线、Python/Go 残余死代码净除、支撑库与全适配器/历史夹具单测全绿收口批，零回改 `B1–B3` 内核与存储逻辑；末批由搭档与 `ownward-代码架构师` 兼审跨批全仓结构内聚与零垃圾清盘 |

本版跨批接缝在 B1 验收原件独立锚点、恢复后按操作号取终态、真实派生 DDL 差异下的权威导出，以及重启后按 ID 保住大范围交付。B3 验收可增长元数据/更正有界续读、全批回执预算及无关写入下的归档浏览，B4 以真实传输和宿主调用验证这些契约。覆盖双方版本与资源门禁的既有要求继续适用。

#### 4.4.2 第 14 步预展开执行子图（`B1..B4`，第 13 步按拼接规则原位并入第 14 步 `▼` 下方）

```text
      ┌──► [ ] B1.1 摸清批 1 受影响全链路、跨代迁移/死服务前置清退与 worktree 黑白名单边界（禁改坏正常链路）
      │     │     核清删 migrate.go/forget.go/LegacyDigests/非流式 Server/hostmaterials（拆留 TestHostCheckBatchWaitingCost 并刷新全仓 LocalPrincipalV2）与拆留 D1/D2/D3 单测、contract 存储/控制/维护切片定型、首发 sqlite_format=1 全表与 boundedstore 全包存活 .go/*_test.go searchable_assets 可见性、update 结转关系豁免、o.state<>'retired' AND ==old_source_epoch 纪元结转、原件逐处消歧与未判明裸串拒止、两层剥离保墓碑 backup、无条件 15s 观测窗交付租约〔兼容空 action〕、离线跨派生 backup 与从零 rebuild、8 命令 CLI 及全包 Forget 单测同步清单；依据：待启动
      │     ▼
      │ ┌► [ ] B1.2 严格按清单成批完成批 1 改码、做透反例自纠与最小定向快测
      │ │   │     一次性删净跨代迁移/非流式死服务并落地首发 sqlite_format=1 全包可见性与控制面；以无控制密钥首连验真、同批 A/B 重放防复活、远端已归档/已擦除下 update 结转关系零阻断、归档资产经 maintain/rebuild 保词法与向量且过交付门禁、先加外部更正暂停退役再 purge(history) 不复活已失效旧组织且不刷改已退役 o.state='retired' 行而正常有效 C/D 即刻过交付核验、邻文漂移下原件仍含裸串 S 拒止防漏清、Go 存储单测断言备份两层剥离无孤儿词法/关系、跨派生离线 backup 反例自纠至零缺口，跑通全仓 go build/test ./... 与 ownward-composition seal/verify；依据：待启动
      │ │   ▼
      │ │  [ ] B1.3 独立复核批 1 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
      │ │   │     判据：对照第四节总方案与 §1.2/1.3，首发 sqlite_format=1 表列全有消费者无死列、跨代迁移与旧审批遗产 100% 清零、单批编译及备份恢复/从零重建/擦除屏障严密无回归；唯搭档针对同一冻结 SHA-256 显式签通过方可放行（禁同义挑刺与主责方自放行）
      │ │   │     依据：待启动
      │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
      ├─────┤  未过（漏查影响面或须改清单外位置；回 B1.1 补清单再重走）
├───────────┤  未过（B1.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
      │     │
      │     ▼  通过
      │ ┌► [ ] B1.4 交付本批任务，由代码架构师独立履职  （ownward-代码架构师）
      │ │   │     主责同信发送正式任务与材料，末尾原样附上闭环流程规范中的职责提醒；收到实际履职成果后进入 B1.5。
      │ │   │     职责范围：按代码架构师准则把关首发纯净权威存储、直通维护级联屏障、从零派生重建与守护分权控制面的结构内聚、锁序与异常一致性。
      │ │   │     依据：待启动
      │ │   ▼  收到履职成果
      │ │  [ ] B1.5 判断代码架构师是否按本职工作  （主责方）
      │ │   │     判定实际工作的视角与重心是否符合本职，还是被局部问题带偏；不逐条复审其结论。
      │ │   │     依据：待启动
      │ └───┤  偏离本职：说明偏离方向，回 B1.4 由架构师从本职重新开展工作
      └─────┤  已按本职工作，但架构师判定本批成果未过：回 B1.1 核实问题并返修，再重走交审与职责判定
├───────────┤  未过（架构师已按本职工作，但实现返修同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
            │
            ▼  已按本职工作且同版双签通过
           [ ] B1.6 登记批 1 冻结源码 SHA-256 双签指纹并交接批 2
            │     判据：主责已完成本批职责判定，且搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
            ▼
      ┌──► [ ] B2.1 摸清批 2 <=320B 流式保底向量、连续前缀语义契约内化、守护内组织执行器挂载与外置库退场清单
      │     │     核清适配 llama-server 512 token 的 UTF-8 边界 <=320B 流式累加保底向量（<=40,960 B 无跳段扫描、按 searchable_assets 独立补向量、512 KiB 子预算与单组织单向量）、OrganizationState 三态状态（含 SubmissionUncertain 落 local_vector_ready+error 出队）去刷屏、连续前缀 covered_end_rune（跳页不推进、换 token 重置前缀保额度）+inferred_contexts 内化、shared_mcp/host_connector 挂载守护内执行器并删 journal（适配 runtime_test）/organization* 全 11 文件（拆留 L62-108）/codexplugin/openai+assembly.Organized 及 core（含 streaming_rebuild_test）/assembly/mcpserver（含 server.go）/ownward-frontier 整包单测同步清单；依据：待启动
      │     ▼
      │ ┌► [ ] B2.2 严格按清单成批完成批 2 改码、做透反例自纠与最小定向快测
      │ │   │     一次性成批落地批 2 代码并清退外置 execution.sqlite/codexplugin/assembly.Organized；以 40,848 B 全中文长文不拆字符不超 512 token、空派生恢复无外部组织器自动补全存量与新写保底向量、丢包同 request_id 重领保前缀不扣额、三页目标跳取首尾或换新 token 接管未补齐中间页拒收 complete、SubmissionUncertain 落 local_vector_ready 出队反例自纠至零缺口，跑通全仓 go build/test ./...（覆盖 core、organization、assembly、mcpserver、cmd/ownward、ownward-frontier 与 releasebundle 全部单测）与 ownward-composition seal/verify；依据：待启动
      │ │   ▼
      │ │  [ ] B2.3 独立复核批 2 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
      │ │   │     判据：对照第四节总方案与 §1.2/1.3，<=320B 分窗严守 512 token 与 512 KiB/20,000 条预算、崩溃重领持久限额严密、无外部组织器零刷屏、公开语义契约自足且零宿主私绑；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
      │ │   │     依据：待启动
      │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
      ├─────┤  未过（漏查影响面或须改清单外位置；回 B2.1 补清单再重走）
├───────────┤  未过（B2.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
      │     │
      │     ▼  通过
      │ ┌► [ ] B2.4 交付本批任务，由代码架构师独立履职  （ownward-代码架构师）
      │ │   │     主责同信发送正式任务与材料，末尾原样附上闭环流程规范中的职责提醒；收到实际履职成果后进入 B2.5。
      │ │   │     职责范围：按代码架构师准则把关流式分窗保底向量、公开语义契约与守护内组织执行器的策略解耦、内存/调用预算边界与并发一致性。
      │ │   │     依据：待启动
      │ │   ▼  收到履职成果
      │ │  [ ] B2.5 判断代码架构师是否按本职工作  （主责方）
      │ │   │     判定实际工作的视角与重心是否符合本职，还是被局部问题带偏；不逐条复审其结论。
      │ │   │     依据：待启动
      │ └───┤  偏离本职：说明偏离方向，回 B2.4 由架构师从本职重新开展工作
      └─────┤  已按本职工作，但架构师判定本批成果未过：回 B2.1 核实问题并返修，再重走交审与职责判定
├───────────┤  未过（架构师已按本职工作，但实现返修同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
            │
            ▼  已按本职工作且同版双签通过
           [ ] B2.6 登记批 2 冻结源码 SHA-256 双签指纹并交接批 3
            │     判据：主责已完成本批职责判定，且搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
            ▼
      ┌──► [ ] B3.1 摸清批 3 写改回执/局部修订、统一场景与三态检索、逐边续页导航、同窗续扫定位与有界扩读清单
      │     │     核清同批定型 contract/{product,information_change}.go 终态读写检导 DTO、写改紧凑回执（含可选 clarifications/has_unshown_clarifications 严格闭环 basis）、update.patches 流式修订与 part=1 选择器重提/保 part=0、全 5 路有效场景+三态 scope（archived 禁直用/禁签 basis/空查询 srch2: 键集连续翻页）+空派生一跳扩展、navigate 48k 整边优先、超大边以同一 nav3: 读全证据+共享缓存、evidence_search 已有定位优先、同域 RRF 与有界精核，累计等待及真实覆盖按 §4.2.2、evidence_read clarifications<=16k+首项超限截断前进+错误隔离、read 原件独立分页、informationcontrol/core/mcpserver（含 server.go 与 streaming_schema_test）/assembly/cmd/ownward（含 main_test）/ownward-frontier 整包同步及 rules v6；依据：待启动
      │     ▼
      │ ┌► [ ] B3.2 严格按清单成批完成批 3 改码、做透反例自纠与最小定向快测
      │ │   │     一次性成批落地批 3 终态读写检导 DTO 与流式实现；以跨会话并发挂入外部更正后执行 patches 更新必在回执显式返回 clarifications 绝不被后续 check 静默吞没、冲突场景防饿死、逾百条归档空查询 srch2: 翻页到底且禁签 basis、patches 改邻文后元数据更新零锁死、超长筛选接续一致、说明尾句与单边 288 个上下文引用完整读得、无关写入前后相同排名续页、首项超 48k 的证据读取前进零死循环、篇内同查询续扫、换词拒接旧游标、长查询依赖末尾词项仍可定位，约 200 KiB 无组织长文的同主题反例、非代表晚段与决定性条件实际读回，按 §4.2.2 验首证、累计、未完成与 EOF、批量证据单条失效隔离与已归档分段/原件读取反例自纠至零缺口，跑通全仓 go build/test ./...（含 informationcontrol、core、mcpserver、assembly、cmd/ownward、ownward-frontier）与 ownward-composition seal/verify；依据：待启动
      │ │   ▼
      │ │  [ ] B3.3 独立复核批 3 源码、契约与反例快测  （协作搭档 · 按审查方交接单）
      │ │   │     判据：对照第四节总方案与 §1.2/1.3，写改检导用核全链路精准顺滑、Schema DTO 对齐、分页续扫与错误隔离严密、默认复用 B1–B2 定型表和契约；必要边界调整须有第 8 步依据、受影响版本及其重新签收记录；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
      │ │   │     依据：待启动
      │ └───┤  未过（局部代码/快测瑕疵或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
      ├─────┤  未过（漏查影响面或须改清单外位置；回 B3.1 补清单再重走）
├───────────┤  未过（B3.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
      │     │
      │     ▼  通过
      │ ┌► [ ] B3.4 交付本批任务，由代码架构师独立履职  （ownward-代码架构师）
      │ │   │     主责同信发送正式任务与材料，末尾原样附上闭环流程规范中的职责提醒；收到实际履职成果后进入 B3.5。
      │ │   │     职责范围：按代码架构师准则把关流式读写改、多路场景/生命周期过滤、逐边有界导航与可续扫篇内定位的模块正交性、有界内存与错误语义。
      │ │   │     依据：待启动
      │ │   ▼  收到履职成果
      │ │  [ ] B3.5 判断代码架构师是否按本职工作  （主责方）
      │ │   │     判定实际工作的视角与重心是否符合本职，还是被局部问题带偏；不逐条复审其结论。
      │ │   │     依据：待启动
      │ └───┤  偏离本职：说明偏离方向，回 B3.4 由架构师从本职重新开展工作
      └─────┤  已按本职工作，但架构师判定本批成果未过：回 B3.1 核实问题并返修，再重走交审与职责判定
├───────────┤  未过（架构师已按本职工作，但实现返修同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
            │
            ▼  已按本职工作且同版双签通过
           [ ] B3.6 登记批 3 冻结源码 SHA-256 双签指纹并交接批 4
            │     判据：主责已完成本批职责判定，且搭档与 ownward-代码架构师均在同一最新冻结源码 SHA-256 上显式签收通过；依据：待启动
            ▼
      ┌──► [ ] B4.1 摸清批 4 默认 12 工具分轨、跨进程连续交付租约与双桥排队传输、Python/Go 残余清盘与套件同轨清单
      │     │     核清 /mcp（12 工具）与 /mcp/semantic（4 工具）分轨、双 HTTPBridge 排队（计入 streamjson 128 KiB 缓冲与 foregroundWaiters 礼让）、连接器按传输断连重连与引用计数退役、rpcstream/{http,client,scope,io}.go 接线 B1 四动作连续租约（消除 runtime/stream-* 明文空窗、5s 心跳与无条件 15s 观测窗）、清退 systemmetrics/RunIO/Python 死脚本单测、更新 support/ownward_mcp.py（semantic_client+curate/purge）、封存 fixtures/kernel_iteration_v2 并收齐全部 kernel_iteration*/longmemeval_s/acceptance/suite（含 adapters/{core,product,product_resource}/{verify,test_verify}、test_product_replay、test_ownward_mcp_transport）清单；依据：待启动
      │     ▼
      │ ┌► [ ] B4.2 严格按清单成批完成批 4 改码与清盘、做透反例自纠与最小定向快测
      │ │   │     一次性成批落地批 4 传输分轨、连续交付租约接线、残余死代码/Python 外挂净除、ownward_mcp.py 双端点客户端、历史 V2 夹具解耦与全套件同轨对齐；以高并发排队叠加后台满载零 503 零误断、阻塞写下“先无清理重启守护→首次 5s 心跳前提交新 purge”不早报 completed、reverify 前撤回删暂存返 isError:true 帧且 reverify 后写完帧再结案、全仓 go build/test ./... 及 benchmarks/{support,longmemeval_s,acceptance/suite}（含全部 kernel_iteration* 与 adapters/{core,product,product_resource}）Python unittest 全绿反例核验至零缺口；依据：待启动
      │ │   ▼
      │ │  [ ] B4.3 独立复核批 4 源码、全仓零垃圾清盘与评测同轨对齐  （协作搭档 · 按审查方交接单）
      │ │   │     判据：对照第四节总方案与 §1.2/1.3，默认 12 工具面板纯净正交、跨进程交付租约与帧分界严密、跨代迁移/死代码/外置库/私有钩子/评测虚拟工具 100% 清零且跨批零冲突；唯搭档针对同一冻结 SHA-256 显式签通过方可放行
      │ │   │     依据：待启动
      │ └───┤  未过（局部代码/清盘遗漏或纯反驳仍须复核；修后重测或附事实交搭档复审至显式通过）
      ├─────┤  未过（漏查影响面或须改清单外位置；回 B4.1 补清单再重走）
├───────────┤  未过（B4.3 同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
      │     │
      │     ▼  通过
      │ ┌► [ ] B4.4 交付本批任务，由代码架构师独立履职  （ownward-代码架构师）
      │ │   │     主责同信发送正式任务与材料，末尾原样附上闭环流程规范中的职责提醒；收到实际履职成果后进入 B4.5。
      │ │   │     职责范围：按代码架构师准则把关传输/接入层并发与帧完整性，并通盘审查 B1–B4 跨批全仓模块边界内聚度及跨代迁移/死代码/死字段/外置状态库/垃圾配置彻底清零。
      │ │   │     依据：待启动
      │ │   ▼  收到履职成果
      │ │  [ ] B4.5 判断代码架构师是否按本职工作  （主责方）
      │ │   │     判定实际工作的视角与重心是否符合本职，还是被局部问题带偏；不逐条复审其结论。
      │ │   │     依据：待启动
      │ └───┤  偏离本职：说明偏离方向，回 B4.4 由架构师从本职重新开展工作
      └─────┤  已按本职工作，但架构师判定本批成果未过：回 B4.1 或对应上游核实问题并返修，再重走交审与职责判定
├───────────┤  未过（架构师已按本职工作，但实现返修同轨连退 2 次未收敛，沿主单第 0 列外轨升第 8 步更换解法，禁降标）
            │
            ▼  已按本职工作且同版双签通过
           [ ] B4.6 登记末批冻结源码 SHA-256 双签指纹并回勾顶层第 14 步转入第 15 步
            │     判据：主责已完成本批职责判定，且搭档与 ownward-代码架构师均在末批最新同一冻结源码 SHA-256 上显式双签通过，全仓代码定型冻结；依据：待启动
            ▼  交接第 15 步（同步回勾顶层 [x] 14.）
```
