# 核心产品与架构全局校准

> 类型：全局产品与架构审视校准（专项任务）

> [查看交付与收尾记录](#33-动态推进流程单) · [本轮复核与核销](#本轮复核与核销) · [总审查标准](#31-审查标准) · [前序证据](#前序证据)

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

以下 19 项保留最初排查时的场景、目标和证据。历史文件路径与行号按当时的 `dd1f0c8` 及在途工作区解释，当前实现按[本轮复核与核销](#本轮复核与核销)重查。

### 1. 现行生产与产品文档缺失降噪、可逆移出/恢复与分粒度擦除能力，移除遗忘强加“带外人工确认”断路死账，且本机缺显式停服命令而守护停服端点越权暴露 `[已核实]`

- **接续复核**　直通维护、八项 CLI、精准找回及会话恢复见 narrow4、edge-r4。holds.log 复现输出停写拖住无关擦除。holds4 复验暂停输出、持续关闭失败均仅阻碍相关目标。noasset.log 旧规则与等待误入资产清理。现已删去全库版本检查及无范围登记，r5cmd 证实规则和作业等待停写时两目标都完成，有资料的对照仍只挡 A。r5 的 TestControlClaimRecheck 核验撤权及领取、续租后释放失效。架构审查 #1、#3、#4、#5。items.log、withheld.log 证实候选与批量试读误入清理。核实语义作业末跳撤回、构造与比对关闭失败，以及暂停计算只阻碍相关目标。r7.log 与 jobguard.log 覆盖真实调用。搜索和批读仅登记所交付的一份，未交付项更新不连带失效，擦除先完成。模型持 A 时 B 可结案，pack.log 在重建持有 3,584 KiB 时确认旧向量、块与过滤页都清空。领取、续租、匿名单项和批量、带租约页面末跳撤回均拒绝并可续调。关闭由最后持有方确认排空并保留首错，临时比对和构造失败路径同查。direct.log 复现直连作业失效后旧授予仍成功。r8.log 核实最终写事务拒绝已被领取或已释放的工作，暂存首错与操作失败均保留。impl-6 复核见 arch-impl-6.md，beforepub.log 证实模型返回后、发布前持有的向量仍在时擦除可提前结案。p10core.log 复验现行及归档向量至实际废弃，三跳输入 ABCD 均保护，无关目标放行。p10.log 原件关闭首错后两次尝试、确认次数 0，暂存弃置首次失败仍清零。其余包隔离夹具编译错误后分包复验。r10b 复核规则撤权、含引文说明与批量回执、停写及关闭失败，均按实际内容保护。nopin.log 原先本地持有失败时登记未归还。r11.log 输入和输出新登记各归还一次，对端持有不误退。组织暂存与回收同时出错时保留两项错误并最终清零。execpin.log 执行器持有失败无活动登记且已确认覆盖为 0。arch-impl-8 复核需阻止归档主体的上游引文残留、批量错误项携带成功数据，以及数据库不可写时无限重试。archive_reason.log 已复现归档残留，r12.log 同例现行和归档均在屏障后立即不可见，完成后执行账目无引文。数据库故障与已关闭均立即返回，持续拒绝退场约 304 ms 后交接，同轮和重开回收均过。failedrow.log 验证关闭失败项无引文。r13.log、failedjson.log 直接判定失败项省略 organization，保留工作身份和错误，成功项状态仍在。

- **场景与实际偏离：** 对照 `§1.2` 第 3 条与 `§1.3` 第 1 条，智能体维护存量信息时本应通过确定性工具契约直接完成日常检索降噪、零损可逆移出与找回恢复、以及覆盖整项资产/历史残留/局部敏感片段的不可逆彻底擦除，且常规服务凭据与本机运维控制严格隔离、本机管理命令提供受控显式停服；实际现行生产实现与 `HEAD@dd1f0c8` 基线产品文档完全缺失日常检索降噪、可逆移出/恢复及历史残留与局部片段擦除能力，仅提供整项资产提议 `ownward_forget_request` 并强制用户切去本机交互终端抄输动态核验码（在途重整设计又引入“累计 20 条未核阅归档上限”死账、跨进程主权确认链与遮蔽敏感词盲签矛盾），同时回环共享守护将 `/__ownward/shutdown` 包裹在常规 `bearerTokenHandler` 内而未校验 `X-Ownward-Control-Token` 与在途擦除保活，而本机 CLI 又根本不存在 `stop` 停服子命令（全仓唯一请求 `/shutdown` 的 `shutdownSharedMCP` 为生产零调用且错发 `BearerToken` 的测试死函数），导致用户遇活动守护占用提示时只能手工强杀进程并击穿在途擦除保活屏障。
- **根因与依据：** `HEAD@dd1f0c8` 基线产品/待办文档（`docs/product/{requirements,information-control,information-change}.md`、`docs/workbench/engineering-backlog.md`，当时工作区已处于旧单第 5 步前序净源草稿态）以及现行生产文档与代码（[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L17)、[overview.md](../architecture/overview.md#L26)、[information-control/README.md](../modules/information-control/README.md#L9)、[README.md](../../README.md#L106-L115)、[streaming.go](../../internal/adapter/mcpserver/streaming.go#L47-L48)、[server.go](../../internal/adapter/mcpserver/server.go#L104-L116)、[rules.go](../../internal/productrules/rules.go#L21)、[information-deletion-optimization.md](information-deletion-optimization.md#L334-L336)）将移除窄化为整项硬删并强绑带外人类确认；同时 [main.go](../../cmd/ownward/main.go#L44-L55)（及 [L621](../../cmd/ownward/main.go#L621)、[L1465-L1486](../../cmd/ownward/main.go#L1465-L1486)）与 [shared_mcp.go](../../cmd/ownward/shared_mcp.go#L280-L291)（及 [L666-L684](../../cmd/ownward/shared_mcp.go#L666-L684)）既缺失 `ownward stop` 运维入口，又未对 `/__ownward/shutdown` 实施 `X-Ownward-Control-Token` 鉴权与在途擦除禁停拦截。
- **目标状态：** 补齐并统一日常检索降噪、零损可逆移出与找回恢复、以及覆盖整项资产/历史残余/局部敏感片段的彻底擦除闭环；清净带外人工确认前提，砍除待批状态机、未核阅计数水位、专有弹窗桥、物主签名核验及介入日常删除链路的终端审批/清账命令（`--approve / --ack-archived`）；智能体调用维护工具全部直接原子生效（明确彻底擦除标标准 `destructiveHint` 供宿主自决），补齐持 `X-Ownward-Control-Token` 的 `ownward stop` 显式停服命令并将 `/__ownward/shutdown` 与特权 `/__ownward/control/*` 统一纳入控制令牌鉴权、拒绝 `Origin` 头及在途擦除禁停保护。

### 2. 默认 MCP 面板混放私有钩子、底层租约与碎片化维护工具，且无后台组织器时全库永久 `pending` 持续刷屏并与面板收敛冲突 `[已核实]`

- **接续复核**　clients23 在净包核实日常工具 12 项、独立语义工具 4 项，日常客户端与语义工作者共享同一资料。不配置组织执行器仍能完成两会话任务，工具发现与运行隔离见 client20 及 recheck23。

- **场景与实际偏离：** 普通智能体连接 `ownward mcp` 时本应只面对精炼自明的核心工具集与干净状态回执；实际一方面底层 `mcp-http` 暴露 17 个工具、经 stdio 代理叠加至 19 个（在途删除设计更把存量维护拆碎为 `remove / restore / purge / curate / lifecycle` 5 个工具推高至 22 个），混放 Codex 私有钩子 `ownward_host_event`、底层 300 秒租约协议（`ownward_semantic_jobs`、`ownward_semantic_work`、`ownward_semantic_submit`、`ownward_semantic_submit_batch`）、`ownward_organize` 及已忽略的历史入参（`organization_mode`、`kind`）；另一方面每次写入无条件登记外部语义待办，甚至已完成本地向量嵌入的 `<= 320` 字节短记录也硬编码标为 `pending`——导致在无后台大模型组织器的标准宿主下**全库 100% 记录永久滞留 `pending`**，每次写/查状态均返回 `required_action: "ownward_semantic_jobs"`，每次 `ownward_search` 更划拨最高 `16,000` 字符预算追加 `pending_organization` 重复摘录，既长期挤占检索窗口，又在清退默认面板底层租约工具后造成返回指引指向不存在工具的自相矛盾。
- **根因与依据：** 共享服务与连接器未隔离内部作业协议与常规接口，输入结构保留退役兼容字段（[streaming.go](../../internal/adapter/mcpserver/streaming.go#L32-L48)、[server.go](../../internal/adapter/mcpserver/server.go#L32-L35)、[server.go](../../internal/adapter/mcpserver/server.go#L93-L99)、[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L172-L212)、[host_materials.go](../../cmd/ownward/host_materials.go#L48-L52)、[information_use.go](../../cmd/ownward/information_use.go#L20-L86)、[information-deletion-optimization.md](information-deletion-optimization.md#L334)）；同时写路径与本地嵌入发布硬编码全量外部语义待办与 `pending` 状态，并在每次检索结果尾部无条件拼接 `pending_organization`（[streaming.go](../../internal/core/streaming.go#L448)、[streaming.go](../../internal/core/streaming.go#L645-L660)、[assets.go](../../internal/boundedstore/assets.go#L162-L166)、[streaming_short_vectors.go](../../internal/core/streaming_short_vectors.go#L449-L459)、[streaming_search.go](../../internal/core/streaming_search.go#L1138)、[streaming_search.go](../../internal/core/streaming_search.go#L1391-L1474)、[rules.go](../../internal/productrules/rules.go#L19)）。
- **目标状态：** 默认工具面板清除宿主私有钩子、底层碎片化租约协议与历史兼容废字段，收敛为职责正交的最小完备集；区分“本地保底向量就绪”与“深度跨源语义组织就绪”，移除常规 `ownward_search` 默认尾随的 `pending_organization` 摘录刷屏与指向已隐藏底层租约工具的 `required_action`，使无外部后台组织器的标准宿主长期零噪音稳定运行，同时保留干净低噪的按需/受管语义组织通道。

### 3. 超 `320` UTF-8 字节的常规长记录缺本地保底向量且语义组织阶段完全跳过向量候选召回，同时内置后台组织器绑死 Windows Codex `[已核实]`

- **接续复核**　长短资料均由同一窗口实现补向量，重建和后台补算共用逐窗让行。recheck23 的 TestEmbeddingWindowsRespectWholeRunesAndSampling、TestBaseVectorSurvivesMetadataOnlyUpdateAndArchivedFill 与 control23a/b 保留首尾、复用与并发对照。成本和波动见 11.1。

- **场景与实际偏离：** 智能体沉淀超过 `320` UTF-8 字节（约百余汉字，涵盖绝大多数真实排错经验与工作纪要）的资料后，无论未组织前换词检索还是执行 `ownward_semantic_work` 寻找跨时期语义候选建立关联，本应均具备本地向量支撑；实际一方面内核对 `> 320` 字节资产不仅跳过后台保底向量嵌入，甚至在执行 `ownward_semantic_work` 组装跨源候选时也因 `len(vector) == 0` 直接跳过 `VectorSearch` 候选召回（仅剩字面词项与对象名重叠，跨时期同义异词的相关长资料无法进入候选建边），另一方面随仓唯一内置的后台自动语义组织执行器仅支持 Windows 平台 Codex `app-server`。
- **根因与依据：** ① 本地保底向量与语义候选准备将原始文本嵌入硬性限制在 `MaxRawEmbeddingBytes / semanticEmbeddingChunkBytes = 320` 以内，超长资产在后台微批、重建与 `ownward_semantic_work` 候选召回中均直接跳过本地嵌入与 `VectorSearch`（[types.go](../../internal/core/types.go#L31-L36)、[streaming_short_vectors.go](../../internal/core/streaming_short_vectors.go#L321-L358)、[streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L436-L458)、[streaming_embedding_batch.go](../../internal/core/streaming_embedding_batch.go#L30-L33)、[streaming_semantic_work.go](../../internal/core/streaming_semantic_work.go#L77-L106) 及 [L203-L216](../../internal/core/streaming_semantic_work.go#L203-L216)）；② 内置后台自动组织执行器强耦合 Windows Codex 进程管理与协议（[organization_host.go](../../cmd/ownward/organization_host.go#L42-L103)、[organization_other.go](../../internal/codexplugin/organization_other.go#L12-L19)）。
- **目标状态：** 常规长篇资料无需等待外部大模型即可由自带本地嵌入模型独立建立分块保底语义向量，并在 `ownward_semantic_work` 中直接复用（或按需流式计算）该分块聚合向量参与 `VectorSearch` 跨源候选召回；后台与按需语义组织闭环摆脱对单一宿主及单一操作系统的私有绑定。

### 4. 长文仅存单条组织级聚合向量且 `ownward_evidence_search` 纯靠词项重叠，同义换词即漏检 `[已核实]`

- **接续复核**　旧运行的超时、争用与多路取证超标记录保留。现行同源码 strict-23 对 210,351/212,703 字节长文及非代表窗口做冷起、同义换词、相近反例和双源四路并发。均核得预先固定的完整原文与依据。已去掉 1 MiB 预分配和全文暂存，每源 4 个代表、8 个实查窗和 4 个同问查询窗，共享原 64 KiB。重查查询长于四窗的去重见 target-r3。真实跨场景见 11.2。

- **场景与实际偏离：** 智能体检索命中长篇资料后调用 `ownward_evidence_search` 在篇内定位关键段落时，若提问措辞与原文及组织单元字面用词不同（同义表述），本应仍能定位到语义对应的原文区间；实际直接无命中，且流式分支将空切片编码为 `{"evidence":null}`，迫使智能体盲读全文或漏失依据。
- **根因与依据：** 向量表按整份 `organization` 仅保存唯一一条聚合向量而无片段级向量索引（[retrieval_schema.go](../../internal/boundedstore/retrieval_schema.go#L24)）；`ownward_evidence_search` 全程不调用本地向量能力——已组织长文仅对单元文本（`statement`、`selector.exact`、`mentions`）与原文窗口做单字/双字词项重叠打分，未组织长文则连单元文本都缺失（[lexical.go](../../internal/retrieval/lexical.go#L28-L58)、[text_scorer.go](../../internal/boundedstore/text_scorer.go#L70-L86)、[evidence.go](../../internal/boundedstore/evidence.go#L386-L534)），无命中时 `nil` 切片直接经 `json.Marshal` 输出 `null`（[streaming_evidence.go](../../internal/core/streaming_evidence.go#L105-L111)、[streaming_fields.go](../../internal/core/streaming_fields.go#L16-L20)）。
- **目标状态：** 长文表示与篇内证据定位支持语义相似但字面不同的真实查询，空结果返回规范数组 `[]`，免除整篇盲读。

### 5. 信息使用编排与多片段证据读取在评测、Codex 插件与标准 MCP 间三轨割裂 `[已核实]`

- **接续复核**　已统一现役调用器限制与续页。更正从引用读到、未获检索排名时按实读证据判诊断，保留原始名次。反例及控制见 py-query-r4、py-case-r4。正式归档与重放待终验。隔离验收移除对本机组织配置的继承，新建与复用账户两路合成对照通过。核对批内分页、单读可装下时的身份与租约恢复，不得用新工作替换已冻结分析。py-r7.log 覆盖分页工作按原身份重新领取，整篇单读另发 ID 不再误伤续接。身份、纪元及前缀偏移变化均拒绝。

- **场景与实际偏离：** 基准评测与各宿主检验和使用的应当是同一套标准 `ownward mcp` 产品能力；实际存在三轨割裂：① `LongMemEval-S` 等评测通过评测桥加载 Python `ownward_information_use.py`，运行标准连接器没有的 `FRAME / OFFER / RESPONSE` 编排、前排证据预读与恢复前批量核对，并动态注入生产 MCP 不存在的虚拟批量读取工具 `ownward_evidence_read_many` 及 `ref1 / ref2` 短别名，且将该外围脚本封入核心生产组合清单；② 生产连接器仅在 Codex 插件私有环境变量 `OWNWARD_INFORMATION_USE_PATHS=v1` 下才追加 `InformationUseInstructions`（其中还残留评测结构化输出 JSON Schema），标准 `ownward mcp` 宿主完全收不到一致引导；③ 标准 MCP 的 `ownward_evidence_read` 仅支持单条 `id`，智能体核验检索命中、关系边或更正说明给出的多处证据片段时被迫多次串行往返。
- **根因与依据：** `integrations/python/ownward_information_use.py` 被封入 [current-collaborative.json](../../manifests/compositions/v1/current-collaborative.json#L86-L89) 并由评测桥 [information_use_flow.py](../../benchmarks/support/information_use_flow.py#L5-L24) 与 [run.py](../../benchmarks/longmemeval_s/run.py#L1504-L1526) 驱动（含虚拟工具与短别名转换，见 [ownward_information_use.py](../../integrations/python/ownward_information_use.py#L7-L88)）；[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L224-L226) 与 [`.mcp.json`](../../internal/codexplugin/plugins/ownward/.mcp.json#L7) 通过隐藏环境变量切分 [information_use.txt](../../internal/codexplugin/information_use.txt#L1-L33)；而标准 [server.go](../../internal/adapter/mcpserver/server.go#L60-L62) 与 [streaming_evidence.go](../../internal/core/streaming_evidence.go#L114) 仅支持单条证据读取。
- **目标状态：** 彻底消除评测专用编排/虚拟工具、Codex 环境变量隐藏分支与真实标准 MCP 接入的多轨割裂；将多片段证据高效读取与精炼证据使用准则统一收归标准 MCP 工具契约与内建 `ownward_rules` 主链对所有标准宿主一致生效，外围评测脚本移出生产核心封存清单。

### 6. 来源依据核验漏采搜索单轮直取 `basis`，且连接器混入仅服务 Windows Codex 的私有 Hook 状态机 `[已核实]`

- **接续复核**　四态核验保留。已读原文但未覆盖的更正仍需处理。直取、补充读取和分段依据可供后续与重放，见 py-query-r4、narrow4。6,800 项更正见 #17。同源更正遇到外部更正和预算回退时，覆盖只能取决于实际正文。兼容核验复用同一套指纹计算，不能为比较摘要生成完整页面。r7.log 混合更正反例仅在直取交付正文时标记覆盖。旧依据按相同有序摘要直接核验，补充输入和用户核对共用格式判断。

- **场景与实际偏离：** 智能体跨轮接续任务时，对前序轮次取得的正文依据（含 `ownward_search` 中 `usable_directly=true` 单轮直取的正文）本应具备完整一致的核验闭环；实际一方面连接器 `observeMaterial`、Codex `hooks.json` 与 Python 编排均漏采了搜索直取返回的 `basis`，另一方面为单一宿主（Windows Codex）定制的 `ownward_host_event` 工具与本地工作集缓存锁被硬塞进通用连接器，既污染了所有标准宿主的默认工具面板，又未给其他标准宿主带来收益。
- **根因与依据：** `PostToolUse` 匹配器、[host_materials.go](../../cmd/ownward/host_materials.go#L168-L191) `observeMaterial` 与 [ownward_information_use.py](../../integrations/python/ownward_information_use.py#L314-L325) 仅处理 `read / evidence_read / check`，遗漏了 [streaming_search.go](../../internal/core/streaming_search.go#L586-L624) 生成的单轮直取 `basis`；同时连接器默认挂载 Codex 专用事件入口（[hooks.json](../../internal/codexplugin/plugins/ownward/hooks/hooks.json#L4-L9)、[host_materials.go](../../cmd/ownward/host_materials.go#L39-L95)）。
- **目标状态：** 补齐含搜索单轮直取在内的全入口 `basis` 口径闭环，清退侵入通用连接器默认工具面的单一宿主私有钩子；遵循标准 MCP 被动服务物理边界，在标准工具交互与内建规则内提供零特定宿主绑定的轻量核对支撑，不为强求零调用隔空拦截而堆叠新外挂。

### 7. `ownward_update` 改动正文时仅支持“整篇全文覆盖”，长资料局部修订成本高且易误伤旁文 `[已核实]`

- **接续复核**　TestPatchCoverageAndRelationCarry 和 TestMixedPatchBatchResolvesOneSourceRevision 核实同版多锚点、关系结转和歧义拒绝。11.2 对照当前与留存原件，核对换版前后两条依据。

- **场景与实际偏离：** `ownward_update` 虽允许省略 `content` 单独修改场景或关系元数据，但只要智能体需要修订长篇经验或工作资料正文中的一两句话，本应仅定位并提交变更片段，实际却必须将整篇全文重新生成并回传覆盖——既显著拉高大模型输出延迟与开销，又容易在全文重写时无意篡改或遗漏无关段落（`expected_revision` 仅防并发写冲突，无法识别同次提交对旁文的误改）。
- **根因与依据：** `UpdateInput` 与流式更新路径在修改正文分支仅接收完整替换字符串 `content`，无局部区间替换原语（[server.go](../../internal/adapter/mcpserver/server.go#L91-L102)、[streaming.go](../../internal/core/streaming.go#L509-L522)、[assets.go](../../internal/boundedstore/assets.go#L123-L139)）。
- **目标状态：** 在保留省略 `content` 单改元数据与全文覆盖的同时，支持确定性、防歧义的长文局部精准修订，免除无谓的全文重传与旁文误伤风险。

### 8. 在途删除设计在“普通更新与彻底擦除”衔接处存在历史残余漏口与局部替换职责混界 `[已核实]`

- **接续复核**　同一操作号的两份输入各自持有，最后一份释放后结案。进程退出、在途帧与未准入副本关闭失败见 holds4，回放与局部脱敏见 narrow4，恢复不复活待发布包对照。

- **场景与实际偏离：** ① 用户误存隐私后若智能体先通过常规 `ownward_update`（默认 `keep_original=false`，不写 `asset_originals`）改净了现行正文，随后要求把底层残留的旧版明文也彻底物理清零并保留现行干净正文时，`span_redact` 因现行版已无敏感词无法定位，`retained_original` 又绑死存在 `asset_originals` 行，导致只能用整项 `asset` 擦除连同现行好正文一起毁掉；② `span_redact` 的 `replacement` 允许填入任意开放文本，与 `ownward_update` 常规编辑职责混界。
- **根因与依据：** 在途删除设计及挂起工作树实现（见 [information-deletion-optimization.md](information-deletion-optimization.md#L334-L336) 归档说明与 `E:/Dev/ownward-info-deletion-task/worktree/internal/boundedstore/lifecycle.go`）仅围绕存在 `asset_originals` 行定义历史原件擦除，未覆盖 `keep_original=false` 留下的同资产 `reclaim_jobs` / 历史旧载荷单清需求，且未限制 `replacement` 仅用于脱敏占位。
- **目标状态：** 保留现行有效版本并清零同资产全部底层历史残余的能力对有无 `asset_originals` 均无条件成立；`span_redact` 严格收束于纯抹除或短脱敏占位，常规内容改写统一归 `ownward_update`。

### 9. 权威显式关系导航与关联扩展强耦合异步派生组织行，长资料关联隐身且纯恢复库调导航直接报错 `[已核实]`

- **接续复核**　显式关系仅取权威投影。复核发现重复显式边跨页重现，现按同载荷、目标、类型及原文定位只取首条。narrow4 覆盖正反向、独立定位、单条与整页及多起点，重建与显式优先同验。inferred.log 证实两端各提交同一有向推导时，单条分页仍重复，须保留独立依据并校验可见版本。valid.log 同证两端重复，r5.log 同向同证及同 ID 有据均只交付一次，正反入口、不同条件、独立依据和失效接替通过。复查两万邻接二跳首包选父的实际扫描成本。前沿工具只需首包，核对独立存储游标是否可整套移除。二跳按起点集合限定父边。r7.log 的 1,025 入边首包约 28 ms，fan20k.log 的 20,000 入边首包约 243 ms。移除独立存储签名游标与测试专用邻接扫描。qbefore2 → r10b 复验纯显式 A→B 只登记 AB。前沿入口和原有多页用例使用同一遍历位置。

- **场景与实际偏离：** 智能体在 `ownward_create` 或 `ownward_update` 中显式声明 `explicit_relations`（如 `part_of`、`supports`、`contradicts`、`related_to`、`qualifies`）时，此类关系属于用户与智能体明确提交的权威事实，本应与词法索引一样提交即刻可经 `ownward_navigate` 双向遍历并在 `ownward_search` 一跳关联扩展中生效；实际只要该资产超过 `320` 字节尚未完成外部语义组织、或刚更新版本尚未重跑异步组织，其显式关系在 `ownward_navigate` 与检索关联扩展中完全消失；而在备份刚恢复至空白目录（派生层按契约剥离为空）后直接调用 `ownward_navigate`，更会直接报 `sql: no rows in result set` 错误。
- **根因与依据：** 写入提交路径 [assets.go](../../internal/boundedstore/assets.go#L109-L180) 与 [links.go](../../internal/boundedstore/links.go#L12-L34) 的 `explicit_links` 表仅记录 `qualifies` 布尔位而未持久化显式关系 `type`，显式关系边仅在生成派生 `organizations` 行时才由 [graph.go](../../internal/boundedstore/graph.go#L43-L65) 投影进 `graph_links`；同时 [navigation.go](../../internal/boundedstore/navigation.go#L95-L105) 强制内连接活动 `organizations` 且要求 `a.revision=o.revision`，而 [streaming_search.go](../../internal/core/streaming_search.go#L1491-L1494) `navigateTool` 在 `derived_state` 为空（如 [archive_assets.go](../../internal/boundedstore/archive_assets.go#L20) 剥离派生后的恢复库）时直接将 `sql.ErrNoRows` 当作致命错误返回。
- **目标状态：** 权威显式关系与异步派生关系解耦——显式声明的完整关系类型随资产事务确定性落盘，无需等待异步派生组织或在无派生世代的恢复库上即可在 `ownward_navigate` 与检索关联扩展中即时双向可达；派生为空时 `ownward_navigate` 稳定返回显式关系或空结果而绝不报错。

### 10. 生产代码、配置与存储层残留近七千行未发版跨代迁移及前朝废案兼容遗产、写路径 `v1` 三遍哈希税、不可达非流式适配器与废弃死代码 `[已核实]`

- **接续复核**　标准写入只在内核绑定参数摘要。连接器保留操作身份，声明不符仍拒绝。见 edge-r4 的 TestTypedMutationChecksDeclaredDigest 和 narrow4 的主机回放与拒绝对照。links.log 证实 256 条关系创建和局部修订各有 264 次业务写。比较统一流式暂存与双表示、逐条事务的成本。r7.log 普通写入与补丁结转共用关系流，去掉额外 JSON 和逐条事务。0/64/256 条的两路写入均为 8/9/12 次。r14、r14b 实测同进程借用已登记的 1 MiB 参数不新增暂存，普通流仍独立建档，取消不关闭原件。复用已取前缀，写回执更正集合仅遍历一次。清退旧搜索追平、空证据分支和无调用辅助函数。pack.log 覆盖 70,000 条关系和长选择器。

- **场景与实际偏离：** 在产品尚未发布 `1.0`、零外部存量用户的前提下，核心系统本应保持单一纯净的首发 `sqlite_format = 1` 主链、单遍流式参数哈希与零冗余持久表；实际代码库与构建封存清单中不仅残留前代架构的不可达双轨实现、整文件死代码、死包、孤立死函数、宿主空壳命令与废弃游标表，更背负着为早已砍掉的前朝废案（第 3 层网页草稿箱 `owner_drafts` 与桌面安装壳 `desktop.json`、第 4 层远程交接冻结/退役 `frozen/retired` 与双副本在线升级探测、前 SQLite 平文件日志、以及早期 `v1` 写操作回执摘要兼容）编写的近七千行跨版本迁移与运行期双算包袱（每笔前台写入额外重复流式哈希两遍全文 JSON；在途删除工作树 `migrate.go` 更涨至 `6,133` 行）。
- **根因与依据：** ① 未发版跨代迁移、前朝废案兼容与写路径 `v1` 双算遗产：[migrate.go](../../internal/boundedstore/migrate.go#L29-L45)（整文件 `5,687` 行，含 [L5190-L5687](../../internal/boundedstore/migrate.go#L5190-L5687) `exportDraftsFromSQLite`）及单测 [unit1_v2_migration_and_epochs_test.go](../../internal/boundedstore/unit1_v2_migration_and_epochs_test.go#L1)（`4,312` 行）、CLI [main.go](../../cmd/ownward/main.go#L50)（及 [L105-L108](../../cmd/ownward/main.go#L105-L108)、[L128-L183](../../cmd/ownward/main.go#L128-L183)）的 `migrate / export-drafts / --drop-drafts / --draft-export / --new-system-id`、[compat.go](../../internal/boundedstore/compat.go#L31-L41)（及 [L182](../../internal/boundedstore/compat.go#L182)、[L192-L202](../../internal/boundedstore/compat.go#L192-L202)、[L259-L345](../../internal/boundedstore/compat.go#L259-L345)）、[assembly/compat.go](../../internal/assembly/compat.go#L198-L212)（及 [L459-L532](../../internal/assembly/compat.go#L459-L532)）、[bounded.go](../../internal/assembly/bounded.go#L25-L27)、[deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L175-L214)（及 [L497-L498](../../internal/boundedstore/deployment_archive.go#L497-L498)）、[contract/control.go](../../internal/contract/control.go#L11-L29)（及 [L40](../../internal/contract/control.go#L40)、[L54](../../internal/contract/control.go#L54)、[L99-L107](../../internal/contract/control.go#L99-L107)）、[control_authority.go](../../internal/boundedstore/control_authority.go#L40)、[informationcontrol/control.go](../../internal/informationcontrol/control.go#L15)（及 [L92-L94](../../internal/informationcontrol/control.go#L92-L94)）与 [store.go](../../internal/boundedstore/store.go#L32-L33)（及 [L840-L856](../../internal/boundedstore/store.go#L840-L856)）中的 `v1/v2`、`migrate.json`、`owner_drafts`、`LegacyHandoffState / LegacyFrozen / LegacyRetired`、`checkLegacyBlockingArtifacts`、`DeferForgetCompletion / DeferProbingMutations` 分支、前台写主链多跑两遍全文 SHA-256 的 [scope.go](../../internal/rpcstream/scope.go#L315-L355) `LegacyCanonicalCallDigests`（及 [streaming.go](../../internal/core/streaming.go#L273-L295)、[operation.go](../../internal/contract/operation.go#L18)、[assets.go](../../internal/boundedstore/assets.go#L227)）、[config.go](../../internal/config/config.go#L14-L33)（及 [L54-L141](../../internal/config/config.go#L54-L141)）中解析 `desktop.json` 与平文件 `authority/control.json` 的寻址链，以及平文件时代评测迁移死脚本 [migrate_materials.py](../../benchmarks/longmemeval_s/migrate_materials.py#L47-L90)；② 不可达非流式适配器、封存整文件死代码与死包死函数：[server.go](../../internal/adapter/mcpserver/server.go#L17-L23)（及 [L190-L579](../../internal/adapter/mcpserver/server.go#L190-L579)）非流式 `mcpserver.Server`（令 [storage_server.go](../../cmd/ownward/storage_server.go#L12) 回退分支永不可达）、全仓零调用仍封入组合清单的整文件 [streaming_preview.go](../../internal/core/streaming_preview.go#L1-L20)、零调用的 [openai.go](../../internal/semantics/openai.go#L28-L60) `NewOpenAI` 与 [provider.go](../../internal/semantics/provider.go#L104-L140) `Heuristic` 及 [assembly.go](../../internal/assembly/assembly.go#L32)（[L245-L285](../../internal/assembly/assembly.go#L245-L285)）`Organized` 分支、全仓零引用的 `internal/systemmetrics`（[metrics_windows.go](../../internal/systemmetrics/metrics_windows.go#L1-L30)、[metrics_other.go](../../internal/systemmetrics/metrics_other.go#L1-L20)）及各包孤立死函数（[shared_mcp.go](../../cmd/ownward/shared_mcp.go#L697-L767) `publishSharedMCPDescriptorsFromEnvironment`、[information_control.go](../../cmd/ownward/information_control.go#L131) `attachOperation`、[informationcontrol/product.go](../../internal/informationcontrol/product.go#L39-L52) `NewProductPaused / ResumeCleanup`、[informationcontrol/control.go](../../internal/informationcontrol/control.go#L58-L78) `Changed / NotifyChanged`、[streaming.go](../../internal/adapter/mcpserver/streaming.go#L171-L175) `RunIO`、[effective_contexts.go](../../internal/boundedstore/effective_contexts.go#L47-L54) `ExplicitContextKey`、[streaming_graph.go](../../internal/core/streaming_graph.go#L176-L180) `streamingRelationWeight` / [L254-L279](../../internal/core/streaming_graph.go#L254-L279) `completeSearchEvidence`、[streaming_result.go](../../internal/core/streaming_result.go#L116-L120) `writeSearchRecord`）；③ 宿主空壳/别名命令与旧游标表：[codex_connect.go](../../cmd/ownward/codex_connect.go#L12-L27) 与 [main.go](../../cmd/ownward/main.go#L71-L76) 的 `codex-configure / codex-connect`、以及 [retrieval_schema.go](../../internal/boundedstore/retrieval_schema.go#L40) 与 [navigation.go](../../internal/boundedstore/navigation.go#L188-L199) 废弃的 `navigation_cursors` 表与 `nav2:` 分支（注：`benchmarks/acceptance/migration/v1` 为验收套件证据身份现役基线，`cmd/ownward-frontier` 与 `internal/kernelv2candidate` 为活跃演进门禁夹具，均属有效验证资产而非死代码）。
- **目标状态：** 彻底删除 `migrate.go`、跨代迁移单测、`ownward migrate / export-drafts`、全仓 `v1/v2 / owner_drafts / LegacyHandoffState(frozen/retired) / --new-system-id / checkLegacyBlockingArtifacts / DeferProbing* / desktop.json / control.json / LegacyCanonicalCallDigests` 前朝遗产与 `migrate_materials.py` 死脚本，连同不可达非流式 `mcpserver.Server`、`streaming_preview.go`、零调用 `OpenAI / Heuristic / Organized`、`internal/systemmetrics`、各包孤立死函数、`codex-configure / codex-connect` 及 `navigation_cursors / nav2:` 一并清零，完整保留现役验收证据身份模块与活跃演进门禁夹具。

### 11. 写入与更新回执无界回显整篇原文挤占上下文，且丢弃已计算的来源核验 `basis` `[已核实]`

- **接续复核**　TestBatchInvalidRelationReturnsPerItemAndReplays、TestB1BatchReceiptTombstonePreventsPurgedReplay 与 11.2 长文写入回执分别核对批内失败、擦除后不复活及不回显长文。

- **场景与实际偏离：** 智能体调用 `ownward_create`、`ownward_create_batch` 或 `ownward_update` 提交信息后，本应收到精炼有界的确认回执（稳定 `id`、最新 `revision`、组织状态及可供后续跨轮 `ownward_check` 核验的同构 `basis`）；实际写回执将整篇 `content` 原文（无 `48,000` 字符上限，最高可达 `256 MiB`）原样回显进工具返回——既使长文创建与 20 条批写上下文开销翻倍、在宿主截断超长输出时截丢末尾状态字段，又使仅改元数据或局部修订时仍在输出侧重传数万字全文，同时把回执写出过程已算好的正文哈希直接丢弃、不返回 `basis`，导致智能体跨轮接续时无法对自己刚写入或修订的资产直接执行 `ownward_check`。
- **根因与依据：** `StreamingAssets.deliver` 在非读取分支（`read == false`）直接复用读取路径的 `s.writeInformation(ctx, io.MultiWriter(w, hash), meta)` 流式写出完整正文，却在随后 `if read` 分支外跳过 `writeReadBasis` 丢弃已计算的 `hash` 与 `runes`（[streaming.go](../../internal/core/streaming.go#L582-L677)、[server.go](../../internal/adapter/mcpserver/server.go#L40-L51)、[server.go](../../internal/adapter/mcpserver/server.go#L117-L119)、[bounded.go](../../internal/assembly/bounded.go#L223)）。
- **目标状态：** 写入、批写与更新回执收敛为紧凑有界的确定性元数据回执（不重复回显整篇原文），并同步返回与读取路径逐字符同构的最新版本 `basis`，与第 6 项共同形成创建、更新、单轮直取、片段读取与全文读取全入口无缝衔接的 `ownward_check` 核验闭环。

### 12. 备份导出夹带待回收旧明文且未纳管跨目录临时包，恢复命令锁外越界落盘并强绑前台全库同步向量重建 `[已核实]`

- **接续复核**　recovery23 核实三态资料和显式关系在空库恢复、重建及重启后均能查到，擦除标记没有进入备份。TestB1TwoLayerBackupWhiteBoxAndDestinationPreservation 和 TestAlignmentProjectionJournalCleanup 核实载荷取舍、目的地和异常收尾。production-storage23 在完整检查下通过正式规模。

- **场景与实际偏离：** 对照 `§1.2` 第 4 条，用户执行 `ownward backup` 应当导出无残余旧明文且受擦除账本完整管控的干净备份，执行 `ownward restore` 应当在目录独占锁内安全恢复至空白目录并凭随包确定性词法索引即刻可用；实际一方面备份导出未清理 `reclaim_jobs` 旧版明文及未引用暂存分块即封装 `.zip`，且在目标目录创建的 `.backup-*.tmp` 未记入 `controlled_copies`、发布仅检查 `access_header.revision` 并直接调用在非硬链文件系统上易失败的 `os.Link`；另一方面 `ownward restore` 在持有 `<data-dir>` 独占锁之前先向父目录写临时解压目录，落盘后又硬编码同步执行全库 `rebuild` 逐条嵌入向量，在大规模存量库上长时间占死目录独占锁并阻塞 `ownward mcp` 接入。
- **根因与依据：** ① [archive_assets.go](../../internal/boundedstore/archive_assets.go#L20-L49) 的 `stripArchiveDerived` 未清零 [assets.go](../../internal/boundedstore/assets.go#L142) 排入 `reclaim_jobs` 的被取代旧载荷与孤立 `payloads / content_chunks`，且 [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L85-L126) 未将 `.backup-*.tmp` 与目标路径纳入 `controlled_copies` 防崩溃/并发擦除泄漏；② [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L157-L162) 在目录锁外向父目录建临时区，而 [main.go](../../cmd/ownward/main.go#L269-L279) 与 [main.go](../../cmd/ownward/main.go#L500-L509) 在 `restore` 分支直接调用 `kernel.Maintain(ctx, true)` 触发全库同步 [streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L81-L200)（及 [L436-L465](../../internal/core/streaming_rebuild.go#L436-L465)），违背 [overview.md](../architecture/overview.md#L116) 边界。
- **目标状态：** 备份导出在私有快照上彻底剥离 `reclaim_jobs`、未完结暂存与无引用孤立载荷后再 `VACUUM`，并将临时/目标路径纳入 `controlled_copies` 与删除纪元竞态拦截、采用同卷原子禁覆盖发布；`ownward restore` 在目标 `<data-dir>` 独占锁内纯只读校验源 `.zip`、完成三态安全落盘与秘密轮换后即刻返回，向量与语义派生交由后台或显式 `ownward rebuild` 异步/按需补齐。

### 13. 长文按需扩读与分段读取断路：`ownward_read` 无区间预算无界倾泻全文易截丢末尾更正与 `basis`，且 `ownward_evidence_read` 无法扩读邻近段落 `[已核实]`

- **接续复核**　TestProductMetadataFragmentsAndEvidenceBudget、TestEvidenceExpansionRechecksSourceRevision 和 TestReadBasisPreservesOriginalFingerprintForPageBreak 覆盖元数据、分段和旧版本拒绝。strict-23 与 11.2 补验局部取证、批读和关联更正。

- **场景与实际偏离：** 内建协作规则明确要求智能体“长文优先经 `ownward_evidence_search` 与 `ownward_evidence_read` 读取相关证据片段，**上下文不足再扩读**，确需全文才完整读取”；实际一方面未组织长文证据切片遇空行 `\n\n` 或 `384` 字符即截断，而 `ownward_evidence_read` 仅接收锁死精确字节区间的 `e2-...` ID 且只附文首 `source_prelude`，没有任何参数可扩读命中段前后的相邻段落（跨空行分段的排错步骤、表格或代码无法局部扩读）；另一方面唯一兜底工具 `ownward_read` 无任何字符区间/窗口参数与单包预算上限，一次性流式倾泻整篇正文（最高 `256 MiB`，`include_original=true` 再叠加整份原件），并将关键安全字段 `clarifications` 与 `basis` 置于 JSON 最末尾——一旦长资料超出标准 MCP 宿主工具输出上限被截断，智能体既读不到后半篇正文，又直接丢失末尾的外部 `qualifies` 更正说明与 `basis`。
- **根因与依据：** [rules.go](../../internal/productrules/rules.go#L13) 与 [information_use.txt](../../internal/codexplugin/information_use.txt#L4) 规定了按需局部扩读，但 [evidence_stream.go](../../internal/derived/evidence_stream.go#L65-L118) 在空行处硬截断、[server.go](../../internal/adapter/mcpserver/server.go#L53-L64) 与 [streaming_evidence.go](../../internal/core/streaming_evidence.go#L114-L200) 无邻域扩读参数；同时 [streaming.go](../../internal/core/streaming.go#L220-L236)（及 [L627-L641](../../internal/core/streaming.go#L627-L641)）与 [streaming_read.go](../../internal/core/streaming_read.go#L123-L135)（及 [L171-L305](../../internal/core/streaming_read.go#L171-L305)）虽已在底层具备 `Store.OpenRange` 与 `writeReadBasisRange`，对外 `ownward_read` 却未开放有界字符区间读取与续读信号，也未对单次读取施加窗口上限保护。
- **目标状态：** 无需增设新工具，在现有读取契约内打通长文有界分段读取/续读与证据片段邻近上下文按需扩读，确保任意超长资料均可分步完整读取且每包均完整保留 `clarifications` 与对应区间/全文 `basis`，与内建规则严丝合缝闭环。

### 14. `ownward_semantic_work` 无字符预算无界倾泻 `1 + 12` 篇全文致长文组织截断爆窗，且语义组织侧存在评测专用下标转换修复外挂割裂与 `inferred_contexts` 屏蔽 `[已核实]`

- **接续复核**　语义页保留交付确认，补充读取追至同 ID 同修订的有效依据。断页、无确认、过期更正与续读见 edge-r4、narrow4、py-query-r4。

- **场景与实际偏离：** 对照 `§1.2` 第 1 条与 `§1.3` 第 2 条红线，标准接入下的语义组织在长期积累大量长篇技术资料后仍须有界稳定运行、与基准评测同轨一致，且能为情境依赖经验稳定推导 `inferred_contexts`；实际存在三重短板：① `ownward_semantic_work` 完全没有任何单包或单候选字符预算上限——单次调用（`limit` 最高 `20`）对每项工作流式倾泻整篇目标全文，并对最多 `12` 个候选逐一 `OpenContent` 无上限写出整篇候选原文（单篇最高 `256 MiB`，即便候选已具备 `OrganizationSnapshot` 仍重复倾泻整篇原文叠加 `CopyOrganizationInventory`），在长资料积累下极易撞穿标准 MCP 输出上限或撑爆模型上下文与 `MaxTokens` 额度；② `LongMemEval-S` 评测在公开契约外私搭重型 Python 转换与修复层（预切编号段落 `passages`、改写为整数下标再反算前后缀、拆 `within_source / cross_source` 并运行专用 JSON Pointer 修复），而真实标准 MCP 裸收未分段全文、要求模型手抄唯一原文子串且无局部修复支撑；③ 评测输出 Schema 设 `additionalProperties: False` 漏掉 `inferred_contexts` 且公开组织指令未引导推导情境场景，致 4,734 份评测资料中 `inferred_contexts` 生成数为 `0`。
- **根因与依据：** ① [streaming_semantic_work.go](../../internal/core/streaming_semantic_work.go#L347-L411)（及 [L430-L487](../../internal/core/streaming_semantic_work.go#L430-L487)）无字符预算无界输出目标与 `12` 篇候选全文（配合 [organization.go](../../internal/codexplugin/organization.go#L213-L215) 令牌上限易直接失败）；② 评测侧 [run.py](../../benchmarks/longmemeval_s/run.py#L1269-L1314)、[semantic_representation.py](../../benchmarks/longmemeval_s/semantic_representation.py#L85-L205)（及 [L642-L687](../../benchmarks/longmemeval_s/semantic_representation.py#L642-L687)）与 [organization_repair.py](../../benchmarks/longmemeval_s/organization_repair.py#L12-L90) 构造了脱离内核公开契约（[work.go](../../internal/semantics/work.go#L29-L40)、[work.go](../../internal/semantics/work.go#L80-L92)、[organization.go](../../internal/codexplugin/organization.go#L99-L191)）的私有表示，并在 `analyses.items` 封死 `additionalProperties: False` 排除 `inferred_contexts`，且 [organization_contract.json](../../internal/semantics/organization_contract.json#L1-L20) 未包含情境场景推导指引（实证记录见 [ingestion-and-derived-data.md](../modules/storage/ingestion-and-derived-data.md#L76)）。
- **目标状态：** 为 `ownward_semantic_work` 施加确定性整包与候选字符预算保护（已组织候选优先交付结构化摘要/单元清单免重复倾泻全文，未组织候选截断有界代表片段）；将编号段落定位表示、精确提交校验反馈与情境依赖经验的 `inferred_contexts` 引导统一内化进内核公开语义组织契约与跨平台受管组织执行主链，彻底消除评测专用外挂作弊层。

### 15. 已结束旧任务单未归档止血并串联上下游 14 篇现行文档反向误导设计，固化未发版跨代迁移、前朝废案兼容与拟淘汰旧机制前提 `[已核实]`

- **接续复核**　现行说明、交付契约和工具入口已同步。docs-3 冷读核准的 265 个本地链接对应材料未变，docs-6 的增量核对确认用户操作、验收门槛与现行实现相符，已归档说明仅作历史记录。

- **场景与实际偏离：** 对照 `§1.1` 排除范围与第一节清源要求，已完成的历史阶段任务单必须明确标为非现行历史档案不再充当上位裁决依据，现行上游产品需求、演进待办与下游架构/交付/模块/工程文档及根 `README.md` 均应贴合“未发布 `1.0` 首发干净 `sqlite_format = 1`”的第一层真实边界；实际一方面已完成的历史重整单 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md) 未加历史归档声明，仍在 [docs/README.md](../README.md#L31) 与 [first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L5) 中被奉为现行细化依据，把“未发版 `v1 → v2` 七切点 `ownward migrate`、`owner_drafts / export-drafts`、`frozen / retired` 分叉 `--new-system-id`、`desktop.json` 寻址与两阶段 TTY 遗忘”扩散固化进上下游共 14 篇文档（甚至误导前序草稿在 `requirements.md`、`information-control.md` 与 `engineering-backlog.md` 残留“格式迁移 / 冻结退役历史归档分叉”伪前提，并在 [final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md#L23-L25) 保留平文件旧日志转 SQLite 说明）；另一方面现行下游文档仍广泛将 `<= 320` 字节短向量上限、搜索默认暴露 `pending_organization`、`FRAME` 分阶段编排与 `ownward_information_use.py`、`OWNWARD_INFORMATION_USE_PATHS=v1`、Windows Codex 私有插件/`codex-configure`、两阶段终端 `ownward_forget_*` 及废弃 `navigation_cursors` 写为现行契约。
- **根因与依据：** 旧系统误导源与上下游扩散链见 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md#L67)（及 [L109-L110](core-memory-foundation-convergence.md#L109-L110)、[L368-L405](core-memory-foundation-convergence.md#L368-L405)）、[docs/README.md](../README.md#L31)、[requirements.md](../product/requirements.md#L37)（及 [L83](../product/requirements.md#L83)）、[information-control.md](../product/information-control.md#L18)（及 [L26](../product/information-control.md#L26)、[L34](../product/information-control.md#L34)、[L41](../product/information-control.md#L41)、[L46](../product/information-control.md#L46)）、[engineering-backlog.md](../workbench/engineering-backlog.md#L7)（及 [L20-L22](../workbench/engineering-backlog.md#L20-L22)）、[information-deletion-optimization.md](information-deletion-optimization.md#L336)（及 [L356](information-deletion-optimization.md#L356)）、[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md#L5)（及 [L17-L26](../delivery/first-version-delivery-definition.md#L17-L26)、[L50-L55](../delivery/first-version-delivery-definition.md#L50-L55)、[L64](../delivery/first-version-delivery-definition.md#L64)、[L78](../delivery/first-version-delivery-definition.md#L78)、[L92](../delivery/first-version-delivery-definition.md#L92)）、[overview.md](../architecture/overview.md#L80-L95)（及 [L106](../architecture/overview.md#L106)、[L114](../architecture/overview.md#L114)、[L126](../architecture/overview.md#L126)、[L161-L179](../architecture/overview.md#L161-L179)）、[embedding/README.md](../modules/embedding/README.md#L38-L42)、[information-change/README.md](../modules/information-change/README.md#L70-L85)、[information-control/README.md](../modules/information-control/README.md#L9-L51)、[information-use/README.md](../modules/information-use/README.md#L21-L26)、[prompts.md](../modules/information-use/prompts.md#L12-L34)、[retrieval/README.md](../modules/retrieval/README.md#L72)、[semantics/README.md](../modules/semantics/README.md#L62)、[graph-organization.md](../modules/semantics/graph-organization.md#L70-L82)、[storage/README.md](../modules/storage/README.md#L66)、[storage/architecture.md](../modules/storage/architecture.md#L67)、[bounded-runtime-design.md](../modules/storage/bounded-runtime-design.md#L34-L80)、[ingestion-and-derived-data.md](../modules/storage/ingestion-and-derived-data.md#L20-L107)（及 [L189-L194](../modules/storage/ingestion-and-derived-data.md#L189-L194)）、[final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md#L23-L25)、[information-use-exploration.md](../engineering/information-use-exploration.md#L7) 及 [README.md](../../README.md#L21-L140)。
- **目标状态：** 先校准上游 **8 篇文档**（原样复用完全未受波及的 `future-capabilities.md`、`information-change.md`、`related-information.md` 3 篇已签净源内容，精准清除 `requirements.md`、`information-control.md`、`engineering-backlog.md`、`information-deletion-optimization.md` 4 篇中残留的跨代格式迁移/`sqlite_format = 3`/冻结退役分叉伪前提，并为历史已完成单 [core-memory-foundation-convergence.md](core-memory-foundation-convergence.md) 增补顶部归档止血声明明确其不再充当现行契约）；再在 §3.3 第 8 步对照双签冻结源码一次性同步校准全部下游架构、交付、模块、工程（含 `final-test-preparation-reuse.md` 与 `information-use-exploration.md`）、文档总入口 `docs/README.md` 与根 `README.md`，确保未发版前朝废词与旧机制全仓零残留。

### 16. 检索场景过滤（`contexts`）在多路召回、精确 ID 快径与一跳图扩展上全面失配，多场景长期积累下引发召回饿死、越界漏放与异场景种子污染 `[已核实]`

- **接续复核**　声明和查询统一字符折叠，请求内复用常用条件。高频同词、同键多值、显式覆盖和开放键见 edge-r4，持久过滤见 narrow4。

- **场景与实际偏离：** 对照 `§1.1` 与 `§1.2` 第 1–2 条，情境依赖的经验通过显式 `contexts` 或推导 `inferred_contexts` 绑定场景后，智能体传入 `contexts` 调用 `ownward_search` 本应精准召回兼容当前场景的候选并仅以合法场景命中做关联扩展；实际在多项目/多场景长期积累下存在三处断层：① 向量召回仅查 `organization_contexts` 而忽略显式 `lexical_contexts`（词法召回反之仅查 `lexical_contexts`，对象线索 `NameSource` 完全不滤场景），导致显式标有其他项目冲突场景的大量记录长驱直入占满 `candidateLimit` 候选堆并抬高阈值剪掉目标场景命中，最终在后置合并过滤时被整批剔除、造成语义/词法/对象召回饿死归零；② 精确资产 ID 检索快径直接跳过完整有效场景核对，把带有冲突 `inferred_contexts` 的记录越界漏放；③ 一跳图扩展在执行有效场景过滤**之前**即取前 4 名作为扩展种子，导致冲突场景记录挤占种子位并沿边把通用邻居及指向冲突场景的 `RelationEvidence` 污染进目标场景结果。
- **根因与依据：** 显式场景与推导场景分存两表（[lexical.go](../../internal/boundedstore/lexical.go#L431)、[organization.go](../../internal/boundedstore/organization.go#L468)、[effective_contexts.go](../../internal/boundedstore/effective_contexts.go#L40)），但召回阶段 [vectors.go](../../internal/boundedstore/vectors.go#L484) 仅调 `matchStoredContexts("organization_contexts")`（[context_filter.go](../../internal/boundedstore/context_filter.go#L50-L61) 对未声明键判兼容放行）、[lexical.go](../../internal/boundedstore/lexical.go#L939)（及 [L1152](../../internal/boundedstore/lexical.go#L1152)）仅核 `lexical_contexts`、[name_source.go](../../internal/boundedstore/name_source.go#L214-L258) 零场景过滤；且 [streaming_search.go](../../internal/core/streaming_search.go#L897-L906) 精确 ID 快径绕过 `MatchesEffectiveContexts`，[streaming_search.go](../../internal/core/streaming_search.go#L989-L1058)（及 [L1088-L1097](../../internal/core/streaming_search.go#L1088-L1097)）先做一跳 `NavigatePage` 扩展后做有效场景过滤。
- **目标状态：** 词法、向量、对象线索三路召回与精确 ID 快径在候选准入截断前统一按完整有效场景（显式覆盖同键推导）过滤，杜绝异场景候选占满 Top-K 饿死目标召回与越界漏放；一跳关系扩展严格限定在通过有效场景过滤的合法种子与兼容邻居之间执行。

### 17. `ownward_navigate` 缺单包字符预算且先倾泻重型节点线索致末尾 `edges` 易被截丢，并逐边重复全量落盘拷贝源正文 `[已核实]`

- **接续复核**　narrow4 同图单、双起点均 48 边，累计分配约 14.3 MB，原 57/113 MB。360,027 字节单边经九页读全。wide.log → scale.log → wide2.log 复现并定位宽更正反复全表扫描。6,800 条被排除边不登记，实际更正首包登记 6,801 项，从 81.97 s 降至 3.88 s（wide18.log，累计分配 113,947,488 B，非驻留值。完整内容及元数据摘要、同源单次开流、复用缓冲。wide2.log 的 2.15 s 缺少兼容指纹，弃用），中间来源改变后核验和登记复查均拒绝。large.log 另验 20,000 条直接和递归来源。unshown2.log 证实近满页 38 个节点却登记 39 项，r5.log 已排除试放边，38 项与 38 个实际节点相符，宽更正仍有 6,801 项。path.log 复现二跳续页只登记 B、C，遗漏路径 A，另误登记遍历跳过的 D。r6.log 两种起点均仅登记 ABC，改 D 不影响当前页，删 A→B 后两道核验均拒绝。

- **场景与实际偏离：** 智能体对高连接度核心资产调用 `ownward_navigate` 探索关联时，本应在受控单包字符预算内快速拿到核心关系边与精炼节点摘要，超预算时通过 `nav3:` 游标平滑续页；实际 `ownward_navigate` 无任何整包字符上限保护，在 JSON 中先全量输出全部 `nodes`（每个节点除摘要与无界场景外还倾泻最多 `24 × 384 = 9,216` 字符的内部检索线索 `cues`），最后才输出核心 `edges`（有据边还在 `evidence` 与 `grounded.meaning` 重复输出两遍无上限 `meaning`）——单次默认 50 条边导航即可突破十余万字符，在标准 MCP 宿主截断超长输出时直接截丢末尾整组 `edges`；同时服务端每处理一条有据边都新建并销毁一次 `streamingTexts`，将同一篇中心长资料正文从 SQLite 重复全量拷贝到临时文件并重算字符检查点最高达 100 次。
- **根因与依据：** [navigation.go](../../internal/boundedstore/navigation.go#L129-L132) 仅限条数（默认 50、上限 100）而无字符预算切页；[product.go](../../internal/contract/product.go#L137-L142)、[streaming_search.go](../../internal/core/streaming_search.go#L1507-L1532)、[streaming_result.go](../../internal/core/streaming_result.go#L193-L245) 与 [normalize.go](../../internal/semanticstream/normalize.go#L106) 将全量 `Cues` 塞入前置 `nodes` 并重复写出边说明；[streaming_graph.go](../../internal/core/streaming_graph.go#L188-L197) 与 [streaming_text.go](../../internal/core/streaming_text.go#L272-L310) 未跨同页多条边复用已打开的 `streamingTexts` 正文缓存。
- **目标状态：** 为 `ownward_navigate` 建立与 `ownward_search` 对齐的单包字符预算上限与 `nav3:` 按预算安全切页，精简节点冗余内部字段、消除有据边说明重复并优先保障核心 `edges` 完整交付；同次导航请求内跨多条边共享按资产复用的流式正文读取缓存，消除同源长文 `O(N)` 重复落盘拷贝。

### 18. 派生契约演进被全入口硬拒且 CLI 在线委托漏验守护版本致 `ownward rebuild` 失灵，同时持久格式契约错置为未发版 `v1 → v2` 跨代迁移包袱 `[已核实]`

- **接续复核**　TestCrossDerivedSchemaOfflineBackupAndFromScratchRebuild、TestSharedMCPIdentityIncludesActiveComposition 核对异构布局与版本拒止。red18、long18、green19 及 red22、green22 核实切换前持续写入能保留断点，切换后按实际归块量判断进展。control23a/b 记录续建与终态，组合见 recheck23。

- **场景与实际偏离：** 对照 `§1.1`、`§1.2` 第 4 条与 `§1.3` 第 4 条（及 [需求起点](../origin/user-requirements-original.md#L24)“信息与内核独立分离”），产品首发直接锁定单一干净的权威物理表结构 `sqlite_format = 1`（对非匹配格式直接报错拒开，不背负未发版跨代迁移包袱），而当内核演进引起派生契约（`derived_schema`、`derived_layout` 或 `vector_space`）变化时，必须支持在不损伤权威资产的前提下仅凭权威资产从零全量重建派生层；实际存在三重断路：① 只要 `store_compat.derived_schema` 变化（即使处于空派生状态），启动兼容判定、开库与备份恢复一律判为不可恢复硬拒（`ActionReject`），连离线 `ownward rebuild / backup` 都打不开，且 `rebuild` 在存在旧世代时强读旧 `organizations` 记录而缺纯权威从零重建路径；② 当旧版 `mcp-http` 守护尚在 15 分钟空闲保活期内时，CLI 在线委托 `discoverMatchingLiveService` 仅比对 `DataIdentity` 而漏验 `ServiceIdentity / CompositionIdentity`，导致升级新版二进制后运行 `ownward rebuild / maintain / backup` 会静默委托给旧守护按旧契约执行；③ 现行代码将 `CurrentSQLiteFormat` 设为 `2` 并在打开、恢复、组合清单与性能门禁中强耦合 `v1 → v2` 迁移状态机。
- **根因与依据：** ① [compat.go](../../internal/assembly/compat.go#L291-L295)（及 [L332-L336](../../internal/assembly/compat.go#L332-L336)）、[bounded.go](../../internal/assembly/bounded.go#L64-L69)、[compat.go](../../internal/boundedstore/compat.go#L1117-L1119)（及 [L1128-L1130](../../internal/boundedstore/compat.go#L1128-L1130)）与 [deployment_archive.go](../../internal/boundedstore/deployment_archive.go#L206-L208) 对 `derived_schema` 差异直接 `ActionReject` 硬拒，且 [streaming_rebuild.go](../../internal/core/streaming_rebuild.go#L406-L432) 无条件解析旧世代 `organizations`；② [main.go](../../cmd/ownward/main.go#L588-L602)（及 [L757-L761](../../cmd/ownward/main.go#L757-L761)、[L921-L966](../../cmd/ownward/main.go#L921-L966)）`discoverMatchingLiveService` 未像 [shared_mcp.go](../../cmd/ownward/shared_mcp.go#L280-L291) 那样校验守护版本与组合身份；③ [compat.go](../../internal/boundedstore/compat.go#L24-L25)、[current-collaborative.json](../../manifests/compositions/v1/current-collaborative.json#L518-L519)（及 [L753](../../manifests/compositions/v1/current-collaborative.json#L753)）、[production_storage.go](../../internal/performance/production_storage.go#L404) 与 [verify.py](../../benchmarks/acceptance/suite/adapters/product_resource/verify.py#L612) 绑定 `sqlite_format == 2` 与跨代迁移链路。
- **目标状态：** 将本次定型的最终干净权威表结构直接定为首发 **`sqlite_format = 1`**（`CurrentSQLiteFormat = 1, MinSQLiteFormat = 1`），打开库与恢复 `.zip` 仅执行严格的 `sqlite_format == 1` 格式版本与结构完整性硬门禁；CLI 在线委托严格校验活动守护 `ServiceIdentity + CompositionIdentity`（版本失配时拒绝静默委托并提示先执行 `ownward stop`）；当权威契约匹配而 `derived_schema`、`derived_layout` 或 `vector_space` 演进时统一导向 `ownward rebuild`（备份恢复亦在剥离旧派生后刷新为当前兼容契约直接就绪），安全丢弃不兼容旧派生世代、仅凭权威资产从零重建全部词法与分窗保底向量。

### 19. 回环 `HTTPBridge` 仅设 4 槽零排队直返 `503` 触发连接器断连误杀同会话并发请求，且交付拒止直接拆断整条 stdio 会话 `[已核实]`

- **接续复核**　narrow4 证实普通写排队 8.5 s 可继续，篇内取证按 8 s 结束。提前 503 不重投，登记失败后同会话继续。失联与释放见 holds4。首次真实交接暴露错误后额外空行，red23 对照 green23，line23 两次拒绝后同一严格逐行客户端均能继续，clients23 核实并发连接与单方退出。

- **场景与实际偏离：** 标准 MCP 智能体单轮并行发起 `>= 5` 次工具调用或多智能体会话共享同一 `mcp-http` 守护时，本应有界排队平稳执行，且单笔请求因擦除屏障被交付门禁拦截时仅该笔返回错误而不影响同连接其他请求；实际存在三处传输与并发脆弱点：① `HTTPBridge` 对所有 `POST` 仅设 4 个并发槽且零等待直接返回 `HTTP 503`（连接器后台空闲组织在释放跨进程锁后发起 5 秒长轮询 `wait` 更会占满槽位饿死前台请求）；② 连接器未区分瞬时 `503` 忙状态与守护进程断连，一遇 `503` 立即触发重连并在建连后执行 `old.Close()`，直接强拆共享 `*mcp.ClientSession` 误杀同一 stdio 会话上其余正常执行中的在途调用；③ 流式管道在 `call.Expand`（含写出前 `VerifyDelivery` 拦截）报错时直接调用 `closeAll()` 掐断整条 stdio 读写管道，导致宿主整条 MCP 会话掉线。
- **根因与依据：** ① [http.go](../../internal/rpcstream/http.go#L28-L40) 使用 `make(chan struct{}, 4)` 非阻塞 `default` 秒拒 `503`，而 [organization_host.go](../../cmd/ownward/organization_host.go#L295-L299) 在释放 `machine.lock` 后阻塞调用 5 秒 `wait`（[organization_jobs.go](../../internal/boundedstore/organization_jobs.go#L239)）；② [connector_operation.go](../../cmd/ownward/connector_operation.go#L110-L118)（及 [L163-L176](../../cmd/ownward/connector_operation.go#L163-L176)）、[host_connector.go](../../cmd/ownward/host_connector.go#L72-L92)（及 [L136-L144](../../cmd/ownward/host_connector.go#L136-L144)）与 [organization_connector.go](../../cmd/ownward/organization_connector.go#L51-L77) 对任意错误重连并 `old.Close()`；③ [io.go](../../internal/rpcstream/io.go#L94-L105) 在单笔 `Expand` 拒止时直接执行 `closeAll()`。
- **目标状态：** 回环 `HTTPBridge` 改为绑定请求 `Context` 的有界排队准入（并与后台轮询隔离，前台永不被后台 `wait` 占槽饿死）；连接器仅在真实连接/传输断开时重连且不强拆仍有在途调用的活跃会话；单笔交付门禁拦截立即释放该调用临时缓冲并返回合法 JSON-RPC `isError: true` 结果帧，保持同条 stdio 会话完好不断连。

### 本轮复核与核销

原 #1–#19 的“已核实”指发现时成立。当前核验版本为 §3.3 第 23 轮 docs-6。Go 用例名对应 recheck23 的全量测试，原始对照、调用及复核结论见 `collab/threads/20261212-alignment-run/`。按原编号在对应条目下记当前结论、受影响版本和证据引用。下表列出接续时还须回答的问题，沿用同一处核销记录。跨项根因只记一处，其他项引用。新发现先查同因及影响面，独立根因顺延编号。确认的问题须有修复后正反对照，排除疑点须有反证。缺证保持未决。

| 归入 | 当前线索 | 放行所需的对照 |
| --- | --- | --- |
| #10 写入 | [连接器](../../cmd/ownward/connector_operation.go)、[MCP 适配](../../internal/adapter/mcpserver/streaming.go)和[内核](../../internal/core/streaming.go)分别计算参数摘要 | 追踪一次长文写入和批量重试的全文遍历次数、耗时及各次计算的消费者。去掉无用重算，保住权威端核验、同键同参不重复写、异参拒绝和断线续接。 |
| #9、#17 导航 | [遍历位置](../../internal/boundedstore/navigation.go)和[对外分页](../../internal/core/navigation_pages.go)均处理筛选、游标与续读 | 比较多起点、多边一页及巨型单边的遍历、编解码、等待与维护代价。普通边、尾部限定和分段证据读全，重试稳定，无关写入可续，相关变更能拒止。分别举证必须保留的状态。 |
| #1、#8、#12 擦除 | [关闭重试](../../internal/rpcstream/delivery.go)遇到[首次关闭错误被保留](../../internal/streamjson/document.go)时，能否真正释放仍待实测 | 在真实暂存层及[底层文件](../../internal/resourcebudget/disk.go)区分一次可恢复错误和持续失败。按 §4.2.4 检验同键重试停在队列、两跳分别释放、重启及回放，验证有副本时不早报完成，最后释放后能结案，无关目标不受阻，恢复重建不复活。 |
| #19 会话与排队 | [原始退回实测](../../collab/threads/20261211-core-alignment-b4/05-from-architect-b4-r2.md)及[排队旧断言](../../internal/rpcstream/delivery_test.go)与 §4.2.5 的分类要求需逐一核对 | 四席占满但仍可排队，调用方给 16 秒，8.5 秒释放席位，普通写应继续，篇内取证应已到期。满队可答忙，提前明确拒绝不得误重发，真断线保操作身份。用同会话并发和后续成功调用检验单次登记失败、取消、撤回的隔离，另验准入前撤回、准入后完整交付与断流不拼帧。 |
| #3、#4、#14 长文 | [定位缓存](../../internal/core/evidence_locator.go)与[分组续扫](../../internal/core/evidence_search_page.go)的收益和并发代价尚待核全 | 固定必要原文、条件、更正及阅读预算，用独立材料对比简单做法。覆盖同义改写、非代表晚段、近似反例、多会话交替查不同长文、缓存淘汰、更新、冷恢复和无外部组织器。按 §4.2.2 分计正确首证、读齐、穷尽、排队及总往返，不能只看返回候选的速度。 |
| #5、#6、#19 评测 | [现役调用器](../../benchmarks/longmemeval_s/run.py)对篇内数量、导航深度及续页的处理与产品有差异 | 对照标准 MCP 和评测实际发出的参数与结果。核查篇内省略 `limit` 时评测预算 3 与内核默认 8、导航产品上限 2 与评测校验上限 5、导航首包 `limit=1` 后只传游标、直取依据与更正来源复用。允许明示更紧的评测预算，禁止暗中放宽或改写合法续页。冻结归档漏项或损坏须明确失败，不能借旧运行目录补齐。 |
| #15、#18 交付 | [B4 第三轮](../../collab/threads/20261211-core-alignment-b4/06-owner-sheet-b4-r3.md)尚未签收，测试、组合清单和下游说明仍须对齐 | 从实际源码、测试、契约、组合清单追到发布包。缺失、摘要漂移、测试沿用废约或用旧版回执证明新版均须被拦下。预期取自有效契约，变更断言须保留原有保护目的和可失败的反例。 |

---

## 三、全局推进流程

### 3.1 审查标准

> **当整份流程完成时，Ownward 必须在锁定的产品范围内，完整兑现全部核心用户价值，根治全部已确认问题，并以足够简单、强悍、可靠且经得起长期演进的架构实现这些价值。**

**审流程时，假定全单已经勾完。** 让一项用户目标落空、一项同因缺陷残留、一个可删的机制继续运转，分别沿流程反推。必须能指出谁在哪一步、凭什么独立证据拦下、退回哪里以及如何复验。再放入一个必要且已达标的复杂实现，确认它能正常放行。能漏过任一失败，或只能靠执行者临场补规则才能完成，流程就未通过。

| 必须同时成立 | 如何判定 |
| --- | --- |
| 用户得到完整结果 | 从[四项能力](#12-核心功能交付边界)逐条走到用户实际完成任务的结果，对照[四条底线](#13-架构与体验硬底线一票否决门槛)检查正常、并发、变化和故障恢复。功能、准确性、等待、资源、耐久性及用户掌控分别达标，范围以 §1 为限。 |
| 已确认的问题从根源解决 | [原问题](#二全系统问题清单)、[本轮复核](#本轮复核与核销)和中途新增项均从真实入口查到责任边界，覆盖同因路径。每项能查到失效条件、正常对照、预期和最终证据。未决或依赖已变且未复核，均不可结案。 |
| 最简单的完整实现 | 对重复计算、多处裁决、高成本状态及多轮修补的机制，说明删掉它会失去什么。按同一质量与预算比较删除、合并、改变数据表示或职责归属的可行做法。看常用路径做多少工作、同一规则改几处、谁负责失效与回收、出错后如何恢复。能更简单地同等兑现就重整，必要复杂度有证据就保留。不得把负担转给宿主、用户、评测或另一模块。 |

审成果时按同一标准查原件与实测。已确认缺陷全清、无未决 P0/P1 和已知结构债务、硬义务齐备即放行。代码行数、审查轮数、签名数量、单项高分均不能替代以上判断。流程获准只表示可按单推进。

### 3.2 证据、分工与回退

**起点。** 沿用 `feature/core-product-and-architecture-alignment`。交接时 HEAD 为 `4ffe662`，已有 257 项暂存变更。旧单停在 B4.2 第三轮，R27 为设计基线。B1–B3 仅在各自冻结版本签收，B4 第二轮搭档通过、架构未过。对照该轮清单，13 个 Go 实现文件已变、Go 测试未随改，组合清单对应 13 项摘要不符。接手抽查 50 项中 49 项通过，排队禁读正文的旧断言失败。以上是[历史起点](#前序证据)，本轮以实际核对为准。

**独立把关。** 按[闭环流程规范](../../.agents/skills/closed-loop-execution/references/workflow-rules.md)执行。主责维护唯一主单，交审前以一手资料、程序断言和反例自纠。每次盲审用未参与该成果推导的全新上下文，只给原始目标、一手材料、被审成品和判据。主责与审查者各自先独立列齐全部真实缺口或达成依据，再交换意见。无实质问题直接通过。独立审查须针对同版明确给出“通过”方可勾选。缺独立视角时保持未过，不以自审代签。

- **独立复核。** 主责为第 4.3 步、第 6 步各批、第 9.2 步和第 12 步分别启用全新独立子智能体，直接核对该环节的契约、源码、黑盒实测或发布包。同一项返修交原复核者，跨批或换环节另派。复核者与同轮盲审者、实现者、代码架构师及真机实测者分开。主责直接交付原始要求、冻结对象和一手依据，复核者回传版本、结论及证据，主单引用回执。
- **代码架构师。** 用户提供的 `code-architect` 是唯一长期伙伴。仅在第 6 步每批独立复核通过后接入，未到位时该批不得放行。正式材料同信给出冻结对象与原始依据，末尾原样附上规范中的职责提醒。主责另判其工作是否立足整体代码品质、结构及长期维护成本。偏离则只指出偏离方向并回原角色，连续两次先重核角色和交接。履职到位才采纳其专业结论，收到报告和履职到位均不代表代码通过。
- **流程审查。** 本单重整由零背景盲审者和另一名独立子智能体分别按 §3.1 审查同一版本。第 6 步子图由第 4 步三路随方案同版审查。

**同版与接续。** 主责先在对应节点下原位记录冻结对象、证据引用、当前批次、未决根因和同轨连续受阻次数，再切换勾选与顶部焦点。恢复时核对分支、工作区含暂存和未跟踪输入、冻结指纹及原始回执。未决项保持 `[ ]`。只有各必需视角明确通过且适用于同一候选才能汇合。按[真实依赖](../engineering/architecture-change-rules.md#制品身份与验证边界)判定失效，改动过的部分重验重签，未变部分由对应审查方确认适用后复用。纯反驳回原退回方复核。不得拼接异版结论。

**纠偏。** 先核实审查意见，拒绝无事实支持的扩面要求。同因问题一次查全，先删减、合并或原位替换。缺证在取证处补齐，局部错误退责任步骤，跨批方案失当退 3，遗漏或前提失真退 1。退回时轮次加一，仅擦去受影响的勾，标明打回待重做。正常换批不计失败。任一同轨连退两次、修一坏一或实测推翻前提，立即停止原解法，回 1 重核根因并换解法。目标、体验或硬边界确需改变，或缺少必要授权时才标待用户确认并暂停受影响动作。既有授权仅在原范围有效，流程本身不授予写码、Git 写入、推送或删除权限。

### 3.3 动态推进流程单

本图从现有成果接续。原 B4.2 不再单独续跑。核销只写 §2，技术决策只改 §4 对应位置。下图按新编号执行。

```text
当前所在：第 23 轮结束。已在本地 develop 完成交付，未推送。

┌──────────► [x] 1. 复核真实起点、全链路问题与必须保住的结果
│             │     从 §1 各目标反查所有入口、状态、依赖、失败及最终交付，覆盖 B1–B4、既有待办和挂起工作树，查清处置边界。
│             │     以源码和低成本反例裁清新旧契约冲突。§2 每项有现状、根因或待证假设、正常对照和验真办法。
│             │     影响分批或方案选择的高代价假设先取证。确认上游需求与旧单归档仍有效，未变成果直接沿用。
│             │     依据　4ffe662 加 257 项暂存及角色调整。§2 各项已复核，原始对照见 collab/threads/20261212-alignment-run/start.log。
│             │     冷起复核　同材料 traced 首证 4.87 s，但另有 >6 s 与超时。sha.log 证实全权重校验 2.06–2.54 s；four/six.log 增线程无稳定收益。保留原时限和完整核验。
│             │     impl-2 重核　显式、两端各自推导与带定位关系的有效身份须跨页一致。规则、作业状态和回执的清理范围须反查响应实物。见 §2 #1、#9。
│             │     架构复核　冻结 impl-4，原件见 arch-impl-4.md、items、withheld、links。未核实项按源码反例取证，其他结论不变。
│             │     第二次架构复核　arch-impl-6.md、beforepub.log 指向同一类持有边界，沿实际生成与释放追溯。
│             │     第 18 轮重核　red18.log 以真实写入重现第 257 次计算越过停滞检查，并验证合并错误丢失清理原因。回到实际工作量和错误归属，批内只追首轮确定的量，无进展即交外层判断。只消化单独的换版，复用有序来源流和隔离环境。范围和用户契约不变，2–5 步证据沿用。
│             │     第 19 轮重核　原始窗口、组织与快照中断、退役和关闭各自的错误链决定能否重试。单因包装仍可追赶，多因错误不得吞并。旧链直接相等判断废止。产品与方案未变。
│             │     第 20 轮重核　执行器缺席或误配都允许本地服务运行，守护启动不能判定是否继承了宿主变量。改为直接核对子进程环境，其余不变。
│             │     第 22 轮重核　red22 复现旧块被回收、同量新增导致两种误报，真实写失败对照可见。终态只按本批发布事务实际移出的增量计数。换版废弃旧暂存，重选或交接持久维护，其他错误上送，切换前收敛与用户契约不变。
│             ▼
│            [x] 2. 从原始需求独立反查遗漏与可消除的复杂度  （零背景子智能体）
│             │     核查当前完整实现，指出可删、可合并、须重划或必须保留的机制及依据，反查同因遗漏与误删风险。
│             │     依据　audit_step2 独立通过。补查进程内摘要、输入与输出分别清理、后台组织优先级、深度二汇合及直取计数。
│             │     冷起复核　cold_reaudit 判第 2 步通过。实测启动校验及推理占首证约 96%，多于四个查询窗时还存在重复推理。
│             │     boundary_reaudit 通过本轮问题范围重核，补查有据双端、超百条候选、未接纳边的登记与作业身份。
│             │     r5audit 通过本轮范围核查。补齐匿名与批量工作、错误帧、三重执行等待和仅测试消费的邻接入口。p5.log 证实模型占用及覆盖误报，1,025 条扇入首包 342 ms。
│             │     materialaudit 明确通过持有期复核。qbefore.log、qbefore2.log 证实控制撤权、中继排队 B 和纯显式关系错误保护 C。
├─────────────┤  事实不清、漏项或反例不足回 1。成立的结构问题并入 §2，带入 3 求解
│             ▼  事实足以比较方案，原有保护条件明确
│ ┌────────► [x] 3. 按实际职责和成本重整方案与剩余批次
│ │           │     对照 §3.1 比较可行方案。§4 明确唯一责任、保留与清退项、跨批影响、预算及验证条件。
│ │           │     只按已查实的依赖拟定第 6 步子图，标明各批处理的 §2 编号和跨批验收点，不预设仍分四批。
│ │           │     依据　§4.4.2 对应单一剩余交付组合与五组反例，plan-r1.md 三路退回。复核精准找回与未读更正、跨页唯一性、场景同键、重复显式投影及失联后排空。
│ │           │     依据　plan-r2.md 统一补齐查询与更正、场景与显式关系、跨页归属及持有者失联对照。
│ │           │     本轮仅重核 §4.4.2 长文成本及其对既有子图的影响。其余沿 plan-r2 原决策。
│ │           │     plan-r4.md 以 §4.4.2 的关系归属与实际交付物替换页内去重及无范围登记，子图与未变方案沿用。
│ │           │     plan-r5.md 按最终结果收口，共用原有批次与第 6 步子图。
│ │           │     plan-r6.md 仅重选持有边界和实际声明依赖，继续同一接续子图。
│ │           │     plan-r7.md 保留开放的简短原因，出现可读内容时复用实际来源保护。其他部分不变。
│ │           │     plan-r8.md 核对 §4.2.1 和 §4.4.2 末段的开放说明单一来源、失败回执与暂存退场。
│ │           ├───┐  同一版方案和拟展开子图
│ │           │   ├─► [x] 4.1 从普通智能体的真实任务推演四项结果与体验边界  （零背景子智能体）
│ │           │   ├─► [x] 4.2 对照原始材料逐项反查同因遗漏、架构冗余及误删  （另一零背景子智能体）
│ │           │   ├─► [x] 4.3 用源码和对照实测核验契约、容量、分批及回退可行性  （独立复核子智能体）
│ │           ├───┘
│ │           ▼
│ │          [x] 5. 确认三路结论适用于同版方案与子图，核实实施权限
│ │           │     三路均通过，子图出入口和失败去向闭合，授权覆盖下一批，才在 6 下原位展开。
│ │           │     依据　use_r2、simplicity_r2、design_technical 分别通过 plan-r2.md，SHA-256 7351A88FF3806243F615C26B5E3FB578FBC0E08A2BCDF3B7F9A6A170752B7489。
│ │           │     冷起补审　cold_user、cold_simple、design_technical 已明确通过 plan-r3.md 及原子图，SHA-256 1FC3DFE0314680EA09E0CB05F299A684567EBADDFCC122871F728291004DAFCB。
│ │           │     边界补审　r4user、r4simple、design_technical 三路通过 plan-r4.md 及原子图，SHA-256 74843F6F81B7912FE541BC40DCD9BED62F2722BAFAECF31D80EF8DD29B4D6B44。
│ │           │     架构退回　r5user、r5simple、design_technical 三路通过 plan-r5.md 与原子图，SHA-256 729E9710516A598DA75F08302576A09BD49253100654623E020C587421AD4109。
│ │           │     持有边界　r6user、r6simple、design_technical 均通过 plan-r7.md 与原子图，SHA-256 57E8AA8570095F0F61B8C2B92BACED59C966A9E2AD34582EB1B0E874DA49AE2A。
│ │           │     说明归属　r8use、r8simple、design_technical 三路通过 plan-r8.md 及原子图，SHA-256 0A5E35A1F8B335957BA941FCF77A9B5E8D13AC4C59CC6CA9CE0646F9FCE8F85C。
│ ├───────────┤  方案或分批不成立回 3
├─────────────┤  事实或边界有误回 1
│ │           ▼  方案成立且实施条件已具备
│ │ ┌──────► [x] 6. 【按需展开】实施并独立核验受影响批次
│ │ │         │     沿用现有工作分支和用户本次启动授权。仅实施工作区改动，暂存、提交、合入与清理按第 13 步核权。
│ │ │         │     仅在全部批次双签覆盖同一最终组合、跨批契约一致且 §2 实现义务均有证据时回勾。仅余正式环境验证的项须明列。
│ │ │         ▼  本批实施
│ │ │ ┌────► [x] 6.1 按 §4.4.2 贯通 B1–B4 接续改动，完成反例和正常对照
│ │ │ │       │     §2 #1–#19 及新增项逐项有证，定向测试、编译与生产组合验证通过。回执见本步及本轮证据目录。
│ │ │ │       │     候选　impl-1.json（717 项，05d2d53cd26265b46be3202990084c66db51fb1c4545949f9003e2747c3e2580），原组合见 impl-1.json。
│ │ │ │       │     定向依据　narrow1/2、edge、cost、target-r3、py-query、py-case。双起点 96→48，57/113 MB 降为约 14 MB。
│ │ │ │       │     复验　冷起与竞争的全量样本见 §2 #4。冻结 impl-2.json（717 项，41436ddf1ed48cd96c7e1013368d1a24b3f57b1a42f2f3ef25c8cf2dc0172c04）。
│ │ │ │       │     依据　narrow4、edge-r4、holds4、wide2、cold-02、py-query-r4、py-case-r4、impl-2.json。组合 828ee914…，204 项生产输入。
│ │ │ │       │     候选　impl-3.json（717 项，d29b4f99d8fc4fe00855cba70de87fe0ad28b458862d86f33b30133ec93cb8be），组合 c0d66397… 见 impl-3.json。
│ │ │ │       │     复核　r5.log 四包通过，命令行隔离夹具类型重名，测试副本改名后原断言复验见 r5cmd.log。保留未变原件与历史失败。
│ │ │ │       │     候选　impl-4.json（717 项，bbd5c9324fb6c2e84883b6d58d2352718982ca0db5a6ffcc5677d39131e6738b），组合 ac13a212… 见 impl-4.json。接续、检索与交付见 r6.log。
│ │ │ │       │     候选　impl-5.json（717 项，68da9b087382a700c5d740a15c8602bddccf58f6e34ae8d8194406def1e9c2ae），组合 e7ef6548… 见 impl-5.json。架构回执 arch-impl-4.md。
│ │ │ │       │     复验　r7.log 56 项、py-r7.log 14 项，jobguard、fan20k、pack、strict-01。reg7 命令包带租约用例在 CPU 满载时未到末跳，原参数原时限重测 reg7cmd 全过。
│ │ │ │       │     候选　impl-6.json（717 项，5a7be26ec9a938d945ab97814768ff8d3cad59130d8e2301b7546600e9889c0d），组合 787b4dcb… 见 impl-6.json。r8.log 五包 22 项通过。
│ │ │ │       │     候选　impl-7.json（717 项，c5839fb16443d7c9e19e2e85213de7f389a1bf0178af8b8bc76f2c8b5f293131），组合 fd8cefe2… 见 impl-7.json。r10 除末跳规则外通过，已修正原资格拒绝后自动重发的问题。复验 p10、p10core、p10cmd、r10b。
│ │ │ │       │     候选　impl-8.json（717 项，55ea47c3b845b21cf0dd3647f4e54be2ac92aa1840d1324d1248a2c613f57625），组合 c6ac0643… 见 impl-8.json，独立故障对照 r11、execpin。
│ │ │ │       │     候选　impl-9.json（717 项，6e58d8e86f104e9b1c602a72f51eee596d36c03bf432574ed082c2d1b8f3d73e），组合 226e0709… 见 impl-9.json。r12.log 16 项和 failedrow 通过，归档反例同一测试已移入 semantic_paging_test.go。
│ │ │ │       │     候选　impl-10.json（717 项，5c05fec7526cec700d4151b77a941be52581285c52f3714d46281869f4376221），组合 07e04e9a… 见 impl-10.json。仅失败项标签及正反序列化契约测试，r13、failedjson 通过。
│ │ │ │       │     候选　impl-11.json（717 项，56a30678bfb2b64588c78e8aab2119184f6ee075423edbe950d77e45d58a977a），组合 80022210… 见 verify.log。r14 的取消反例在借用节点读取时未拒止，r14b 同例及受影响入口均已通过。
│ │ │ │       │     候选　impl-12.json（717 项，0851e4250d771f020bb9e6fc003e4b8c8f6eb93f98bcdbd3d7d0a7e1016a28ee）。仅四个测试与验收文件变化。iso-product、iso-resource、iso-go 共 16 项通过，verify-iso.log 仍为 80022210… 生产组合。
│ │ │ │       │     候选　impl-14.json（717 项，f40ba40c18283339ba3d3a461bfa3e44de46302c3195b8209ea2022cfcfa2d5e），组合 d1a5360056af80cb408f234691e3142c8ac4d8bf9fd5ccd7664be814c3def671。full-go-test、full-py1 和 full-py3 暴露的更正指纹、并发重建、隔离模型、套件导入、仓外临时目录与直取断言已逐项处理。regression17、once17、wide17b、client17、cost17、blind17、pr17 全过。
│ │ │ │       │     候选　impl-15.json（717 项，34d04eff1f0de083f314257d04586623574c365a23628e831d0f6eda8c9b6768），组合 13d538a11f0c35b94a33fda018c742d9d59d745c01651965ad605e49ddb3e3e1。red18 的两个反例和原有重建、同源整条及局部更正、历史依据、故障退役、宽集和仓外污染环境见 green18、wide18、client18。
│ │ │ │       │     候选　impl-16.json（717 项，eadd20801b5d08920870c45620636eb3cd9c24dd085349903d62d77140c11424），组合 e9923ee80c45be1d362b21316a5d0ac5eb9ededa030f3228e002af0fb50b2477。green19.log 同包八例复验包含长文首次换版、混合故障、持续多批追赶与恢复。
│ │ │ │       │     候选　impl-17.json（717 项，3cf21c39f82c9c79b183e85ccdfb0a426a297a352384bdfa0ca4a1de9173960b），只改发布隔离测试，生产组合仍为 e9923ee8…0b2477。red20.log 故意加入无效配置，命中环境断言提前中止，client20.log 未注入时正常通过。
│ │ │ │       │     候选　impl-18.json（717 项，11a2f49d2e203aa7915f99a2323408add8b4b52cb3ddc07bbd717f2a8fb1bba1），组合 4e5607e32bf660d4437e204205eb55a58945579c6828f25d5e58807b7ac72710。原始装载 1,200 条的同源投影 original20 39.48 s，ordered20 9.84 s，保留全文完整性和外键检查。g21 共 23 例，recovery-check21 32 步，resume21 及 overlap-proof21 四组各 20 轮通过，后两组验证继续写入时断点有效并在停止写入后续建至无待办。正式规模须另验。
│ │ │ │       │     候选　impl-19.json（717 项，bcc707e9c3a1abc9ced4403b4161c8251496cb79f1278114305c6ccec4103486），组合 df41d70d5e318c7117c873e50a10128df49561f96c6f9335f07757e03c683c55。red22 复现旧块回收和同量新增误报，g22、green22 复验。发布事务只计已消费增量。临时冲突有界重选，持久交接失败、实际写失败不当成换版。
│ │ │ │       │     候选　impl-20.json（717 项，73f6dea9bc898bb64d2a3cefc071cc0dd56615c2f09d059ca621b6275fd51009），组合 80471a7a637a593c1f40c3d9edcfc4cd32ff61c4b3654cefb95f164cda8a5450。标准输出只在包尾写一次换行，明确逐条与整批恢复的互斥参数和支持关系的方向。red23 旧版空行，green23 原样错误后下一帧与两跳等 10 例通过。
│ │ │ │       ▼
│ │ │ │      [x] 6.2 对照冻结源码、契约及标准入口独立复验  （本批独立复核子智能体）
│ │ │ │       │     impl_check 核对 impl-1 未通过。holds.log 证实暂停交付会阻碍无关擦除，另有重复显式边跨页、直接来源过宽与更正已读误判。
│ │ │ │       │     impl-2 原例与 20,000 项登记对照通过。inferred.log、noasset.log 证实同因仍存，按 §3.2 重核受影响部分。
│ │ │ │       │     impl-3 双端与控制回执通过，二跳接纳路径登记未过，退 6.1。
│ │ │ │       │     impl-5 原例通过，direct.log 复现直连作业检查和最终授予间有变动，另有临时材料释放首错未上送，退 6.1。
│ │ │ │       │     impl_check 已独立复算 impl-6 全清单，22 项定向测试同版通过，未变证据适用。准入事务、匿名和带租约、两跳及暂存错误均过。
│ │ │ │       │     impl-7 所有原例均过，nopin.log 证实持锁失败新登记未释放。组织暂存中途失败的清理与首错需同批覆盖。
│ │ │ │       │     impl_check 已独立复算并通过 impl-8，12 项定向测试及执行器故障对照通过，先前未变项继续适用。
│ │ │ │       │     impl_check 已复算 717 项、通过 impl-9 三处增量，含活跃和归档、关闭失败项与不可写交接，未变依据可用。
│ │ │ │       │     impl_check 复算并通过 impl-10，失败项仅工作身份与反馈，成功项组织状态保留。
│ │ │ │       │     impl_check 已复算并明确通过 impl-11。同进程原件与取消、短文和更正单遍、清退路径及 41 项定向测试均过。
│ │ │ │       │     impl_check 已核对并通过 impl-12 四个验收和测试文件变化及 16 项验证，生产组合不变。
│ │ │ │       │     impl_check 复算并通过 impl-14 全部 717 项与七组件组合。10 项增量、6,801 来源登记、持续写入后恢复、同进程复用、拒止和 74 项评测验证成立。
│ │ │ │       │     impl_check 核实 impl-15 七项增量，唯一剩余阻断为长文单次换版。long18.log 确认关闭成功时单独的版本失效也可能被包装。
│ │ │ │       │     impl_check 复算并通过 impl-16。唯一退回项已闭合，八例通过，其余签收继续适用。
│ │ │ │       │     impl_check 复算并通过 impl-17，唯一差异的环境断言正反对照均有效。
│ │ │ │       │     impl_check 独立复核 impl-18 九项增量和完整七组件组合，通过。320 次前台操作及续建、恢复成立，空闲组一次向量降级已保留，正式包另验。
│ │ │ │       │     impl_check 复算并通过 impl-19，核实并发误报、实际写入错误、持久交接失败与后续完成。
│ │ │ │       │     impl_check 复核 impl-20 同版通过，两种结果帧的边界和公开工具提示符合实际契约。
│ │ │ │       │     impl_check 明确通过 impl-4 同版。独立复算 717 项相符。r6.log 共 26 项通过，路径只登记 ABC，撤边后拒绝，跳过 D 不失效。未变项可复用。
│ │ │ ├───────┤  实现或取证缺口回 6.1，设计问题回 3，遗漏回 1
│ │ │ │       ▼  对本版明确通过
│ │ │ │ ┌──► [x] 6.3 交付同版完整候选，由代码架构师独立履职  （code-architect）
│ │ │ │ │     │     代码架构师核对 impl-4 后未通过。原件 arch-impl-4.md，与原生会话 01a26836-78aa-7853-b731-5ecf52f2a4d8 回执一致。
│ │ │ │ │     │     impl-6 再审未通过，见 arch-impl-6.md。原始九项及时间对照已复核，余四项。
│ │ │ │ │     │     impl-8 复核原例通过，另有三处实质缺口见 arch-impl-8.md，涉及原 §4.2.1 中开放原因双写。
│ │ │ │ │     │     impl-9 复审见 arch-impl-9.md。说明归属、错误内容及退场均过，失败项 JSON 仍有空组织字段。
│ │ │ │ │     │     代码架构师明确通过 impl-10 完整候选。原生会话回执 arch-impl-10.md，已核对新增契约、测试、组合三项摘要，沿用未变结论。
│ │ │ │ │     │     代码架构师复核并通过 impl-11 完整候选，18 个变更文件摘要一致。回执 arch-impl-11.md。
│ │ │ │ │     │     代码架构师确认生产签收沿用，并通过 impl-12 完整候选，原件 arch-impl-12.md。
│ │ │ │ │     │     代码架构师已复核 impl-14，详见 arch-impl-14.md。多批追赶、复合清理失败、更正流复用及隔离测试旧配置未过。
│ │ │ │ │     │     代码架构师复核 impl-16，生产代码和三项修复明确通过。发布测试本身未直接判定子进程环境，原件 arch-impl-16.md。
│ │ │ │ │     │     代码架构师复算并通过 impl-17，证明环境断言有判别力且保留完整装配、复用和异常拒止。见 arch-impl-17.md。
│ │ │ │ │     │     代码架构师复核 impl-18，原件 arch-impl-18.md。备份、逐窗让行等通过，切换后尾块归并仍可能因新写入误报失败。
│ │ │ │ │     │     代码架构师复核通过 impl-19，原件 arch-impl-19.md。旧版反例、新版处理和真实失败上送均核实。
│ │ │ │ │     │     代码架构师复核 impl-20，完整版本通过，原件 arch-impl-20.md。
│ │ │ │ │     ▼  收到架构师对全组合的实际判断
│ │ │ │ │    [x] 6.4 主责判定履职与本批放行
│ │ │ │ │     │     主责确认履职到位。交付、清理、续接、成本及平行实现有源码和实测支撑。回 1 重核 §2 #1、#4–6、#9–10、#17、#19 的受影响部分。
│ │ │ │ │     │     第二次履职仍到位。同一持有边界尚未完全闭合，回 1 重新核对，未受影响依据保留。
│ │ │ │ │     │     第三次履职到位。R7 后首次退回。开放说明双写及落库失败重试策略改变现有职责与表示，回 3。
│ │ │ │ │     │     第四次履职到位。仅失败项编码不符合 R8 已核定的两字段输出，回 6.1 做最小修正与同版定向复验。
│ │ │ │ │     │     主责确认 impl-12 隔离变更已获同版双签，生产 80022210… 未变。
│ │ │ │ │     │     impl-14 履职到位。核实连续换版超过单批可绕过停滞判断，失效与退役同时出错会掩盖后者。6,800 项每项分配 64 KiB，存在定位器时重复开流。发布测试仍清旧变量。回第 1 步重核。
│ │ │ │ │     │     impl-16 履职到位。main.go 中配置冲突会提示后继续，不能据服务已启动认定子进程环境干净。
│ │ │ │ │     │     主责确认履职到位，按完整执行成本和真实失败反例逐项判定，impl-17 同版双签。生产组合 e9923ee80c45be1d362b21316a5d0ac5eb9ededa030f3228e002af0fb50b2477。
│ │ │ │ │     │     impl-18 履职到位。旧世代已回收仍有新写入，核实不能用全库差值判断已提交的这批工作。
│ │ │ │ │     │     主责确认 impl-19 同版双签，架构师独立发现同量误报与切换后竞争，已复核返修成果。
│ │ │ │ │     │     主责确认 impl-20 双签。仅修正生成帧的分隔边界及工具用法，保留错误本身、双方原有确认和消费责任。
│ │ │ │ │     │     主责确认按代码品质、职责归属、真实成本与退场条件履职到位。impl-10 同版双签，组合 07e04e9ae4dc5aa4c2c402bb0082f0cf7c24b34e1c62317f781987411fa5b56c。
│ │ │ │ │     │     主责确认复审覆盖减法与保留义务，impl-11 同版双签，组合 800222102ca2c518c55a9cebc49644f9088f97a583fe383e7a843c8ad25ef231。
│ │ │ │ │     │     余第 7 步整体精简复核、第 8–10 步说明同步与第 11–12 步正式离线门禁、隔离实测及最终验收。
│ │ │ │ └─────┤  偏离本职回 6.3，连续两次先重核角色及交接
│ │ │ └───────┤  履职到位但实现未过回 6.1，受影响签收重取
│ ├───────────┤  方案、责任边界或预算分配失当回 3
├─────────────┤  前提被推翻、遗漏或同轨返修连退两次回 1
│ │ │         ▼  履职到位且独立双方对同版明确通过，回勾 6 后转 7
│ │ │        [x] 7. 独立检验合并后的完整实现能否进一步精简  （全新零背景子智能体）
│ │ │         │     对照 §1、§2 和实际代码，从用户结果反向删减推演。查跨层重复工作、多个裁决点及成本转移。
│ │ │         │     whole_simplicity 对 impl-10 未通过。同进程二次解析、直取正文与回执更正重复读取、退役搜索追平及无消费者函数回 6.1。
│ │ │         │     whole_simplicity 复算 impl-11 717 项后明确通过。借用取消、宽更正、原始流及后台工作均保留。
│ │ │         │     whole_simplicity 复算并通过 impl-12，只修改验收环境，未见误删或新增冗余。
│ │ │         │     whole_simplicity 独立复核 impl-17 的 13 个变更文件与完整组合，确认通过。沿用既有交付说明和零背景冷读，源码变动重查 9.2。
│ │ │         │     whole_simplicity 独立复核 impl-19 相对 impl-17 的 12 项增量，确认通过，无新增实质冗余或误删必要保护。8 与 9.1 对应说明未变。
│ │ │         │     whole_simplicity 复核通过 impl-20 四项增量，语义页确认、普通响应与拒止时机不变，未新增工具或重复裁决。8、9.1 文档输入未变。
│ │ │         │     对争议机制核对简化对照和正常路径。可无损消除的负担未清，或必要保障被删，均不放行。
│ │ ├─────────┤  实现或清退缺口回 6 对应批，重签受影响部分并重过 7
│ ├───────────┤  职责或表示需要重选回 3
├─────────────┤  遗漏、前提失真或同轨连退两次回 1
│ │ │         ▼  整体实现可冻结
│ │ │ ┌────► [x] 8. 对照冻结实现一次同步现行文档与交付说明
│ │ │ │       │     按 §4.3.3 核实全部入口、链接、版本与废弃路径。保留历史依据，不提前勾销验收待办。
│ │ │ │       │     候选　docs-1.json 共 776 个输入，155ffa465d7be9e6c6718045cce127a73f6680187ed2384da3c2165ca0a03a8a，259 个本地路径可达、所核文档锚点有效。
│ │ │ │       │     docs-1 两路退回。补清历史擦除影响、恢复秘密、重建、评测来源与直取例外。离线运行环境仍清旧变量，实际可继承外部执行器，回 6.1 先修复验收输入。
│ │ │ │       │     docs-2.json 共 776 项，55ae36dce978b3914ec729a5e425ce37d112082510e1feb00795fcf963873601。实现与验收输入同 impl-12，修正 11 处文档，263 个本地路径均有效。
│ │ │ │       │     docs-2 冷读通过。源码核对仅余语义工作者可兼任及段落定位归内核两处文字与图示，回 8 定向修正。
│ │ │ │       │     docs-3.json（5927d99698f3645844065f0b25793537dac49cb608c1e5c4d26786eacbe56a4f）。含 776 项，生产与验收仍同 impl-12。
│ │ │ │       │     doc_reader 与 doc_contract 已独立通过 docs-3。265 个本地链接可达，移出恢复与不可逆历史清理、独立恢复、语义职责、预算和离线边界核准。
│ │ │ │       │     doc_contract 已复核并通过 docs-4。受影响的 13 项实现与评测仍符合已签收说明，公开契约、首发格式与门槛未变。
│ │ │ │       │     doc_contract 独立复核并通过 docs-5，12 项增量与已签收文档一致，首发格式、用户操作、预算和时延门槛不变。
│ │ │ │       │     doc_contract 复算并通过 docs-6，恢复和支持关系的说明、帧交付确认时机与门槛均相符。
│ │ │ │       ├───┐
│ │ │ │       │   ├─► [x] 9.1 仅凭交付说明冷读核查能否正确使用、无误导  （零背景子智能体）
│ │ │ │       │   ├─► [x] 9.2 对照冻结实现核对全部受影响契约与交付门槛  （独立复核子智能体）
│ │ │ │       ├───┘
│ │ │ │       ▼
│ │ │ │      [x] 10. 两路同版通过，确认源码、组合、文档和验收输入可以共同冻结
│ │ │ │       │     preflight.json 复算与 docs-3 完全一致。使用 64 位十六进制内容摘要标记候选，Git 仍为审计起点。Go 1.25.5、Python 3.12、本地已校验向量包及仓外隔离目录。
│ │ │ │       │     docs-4.json 复算 776 项 73802aa8d5e68f13dc8db618755e33ebc88c42c431edd046774de5a90f51d2e1，含 impl-17 全部 717 项且一致。组合 e9923ee80c45be1d362b21316a5d0ac5eb9ededa030f3228e002af0fb50b2477。模块文件未变，复用 full-mod。
│ │ │ │       │     docs-5.json 776 项 6979cfcd6cdfc257a59e932e863aa82c43fae2824fa921f5585913eaa7d9d068，impl-19 的 717 项全部一致。组合 df41d70d5e318c7117c873e50a10128df49561f96c6f9335f07757e03c683c55。Go 模块与 Python 输入未变化。
│ │ │ │       │     docs-6.json 776 项 20426396d5215e28aacadc5547afd25fbeaeeb64acf62575a3b3fef53010b03b，含 impl-20 全部 717 项，组合 80471a7a637a593c1f40c3d9edcfc4cd32ff61c4b3654cefb95f164cda8a5450。发布二进制发生变化，绑定可执行文件摘要的正式证据重取。
│ │ │ ├───────┤  说明偏差回 8
│ │ ├─────────┤  实现违约回 6，禁止只改文档迁就现状
│ ├───────────┤  设计与契约矛盾回 3
├─────────────┤  事实被推翻或同轨连退两次回 1
│ │ │ │       ▼  输入身份、隔离条件及资源可用
│ │ │ │ ┌──► [x] 11.1 集中构建正式发布包，完成隔离环境下的离线门禁  （主责方）
│ │ │ │ │     │     核对发布包身份、硬门槛和异常实证。失败直接按 12 下方对应轨回退，禁止送签。
│ │ │ │ │     │     docs-4 的 recheck20 全绿。正式包 DB501F9E… 共 31 件，recovery20 32 步通过；strict-02 一项冷起 7.02 s，原样测试二进制两次独立冷启 3.09/2.34 s，保留前例。production-storage 在备份阶段达 15 分钟，overlap20 后台推理搜索 p95 601.736 ms，重建与回收同时发生时报待归块版本已变。resource-diag20 只能作诊断。回 6.1。
│ │ │ │ │     │     docs-5 与发布二进制 9CB2460AE0F5FB51F8356D7B2929E913F54D33A8F6E42221536467E1EBEE07BB 对应 package-check22。recheck22 的 gofmt 322、vet、全量 Go、构建、组合及套件自检通过，沿用模块核验、recheck20 的 406+44 与 full-py2/4/5 的 4+13+91 例。production-storage22 的 20,000×512 真实分布用时 706.4 s，格式 1，派生比 0.49997。resources22 八项全过，367.27 MiB，整树工作/空闲 202.62/200.38 MiB，空闲 CPU 0.026%，冷/热 p95 2086/193 ms，143 ms/条。overlap22 四组 320 次，搜索、读取、导航、写入 p95 上界 217/36/52/73 ms，无降级。两次持续写入后均核对断点并续建完毕。recovery22 同包恢复重启等 32 步，strict-22 同源码隔离两篇长文冷首证 4.22/4.19 s，四路热查最慢 285 ms。
│ │ │ │ │     │     docs-6 实物 013AE11CF60E3439F05E85B92706088073255A9448451E52770299400BC119F1，31 件见 package-check23。recheck23 全绿，未变模块与 Python 沿用。line23 两次工具拒止后严格逐行继续，clients23 同包两日常客户端与一个语义工作者，recovery23 32 步通过。production-storage23 首发格式 1，20,000×512，729.47 s，派生比 0.49997。resources23 八项全过，冷/热 p95 2319/309 ms，175 ms/条，工作/空闲 202.66/200.50 MiB、空闲 CPU 0.039%。strict-23 首证 2.84/3.82 s，四路就绪最慢 293 ms。overlap23 后台推理、重建搜索 p95 795/614 ms，均超标，同期导航最慢 1035 ms，未测主机占用，原因未确定。原程序原负载预先固定两轮独立复测，增加 CPU 采样。control23a、control23b 分别全过，每轮 320 次，四组搜索 p95 最高 330/309 ms，无向量降级，重建断点均续建至结束；保留首测，不能据此断言任何负载下都达标。
│ │ │ │ │     ▼  离线门禁全绿，交付同一净提取包
│ │ │ │ │    [x] 11.2 仅经标准 MCP 完成真实任务  （独立零背景实测智能体）
│ │ │ │ │     │     按下方真实使用要求交回完整实录，主责据原始结果核齐 §2 和所有门槛。未达标同样回退。
│ │ │ │ │     │     第 22 轮两个独立产品体验会话，6979cfcd6cdf/evidence/first.jsonl 与 next.jsonl。五条资料、局部取证核清条件与更正、换版和三类擦除有结果。但恢复参数冲突及已清理原件错误之后，SDK 原样响应带分隔符，连接器重复写入换行，严格客户端多读一行。red23.log 复现，回 6.1。
│ │ │ │ │     │     第 23 轮由两个全新独立产品体验会话在 20426396d521/desk 操作净包，协议原件在 actual23。first.jsonl 保存五条资料，工作笔记输入 SHA-256 与 museum.txt 一致，支持关系核实，两条短文单轮直接取得。next.jsonl 只接收 receipt.json 两项依据，首搜向量降级，含首搜往返 2.206 s 取得正确原文，2.616 s 核齐条件和更正，第一问含发现和思考共 83.1 s。ready.jsonl 确认本地向量就绪后原问题仅复演一次，从普通搜索起 1.144 s 取得首证，1.904 s 核齐更正、运输与楼道反例。只改交接时间，旧约定 changed、经验 unchanged，原件和关系仍在。降噪后泛查第 2 降至第 5、精查第一，移出后不可见，恢复成功。三种擦除均由 cleaning 至 completed，已擦除对象按原标识复核，无额外空行。跨场景泛查会出现近似摘要，作答以取回原文为准。
│ │ │ │ │     ▼  全部硬门槛与用户结果实证齐备
│ │ │ │ │    [x] 12. 独立冷验同版发布包及全系统结果  （独立复核子智能体）
│ │ │ │ │     │     从原始目标、实物和原始结果独立复核 §3.1，抽验高风险反例。缺证、未决项或已知结构债务均拒签。
│ │ │ │ │     │     第 23 轮 cold_release 独立冷验通过 docs-6。776 项、717 项实现、31 件净包及资源报告指纹一致，83 个结构化成功结果与宿主文本相符，六处原文区间逐字一致。关闭失败、两跳、重放、导航、派生恢复、错误帧已抽核。保留首次并发波动，三轮推理组混合统计 p95 690.806 ms，不作跨负载稳定达标声明。
│ │ │ │ └─────┤  仅缺证回 11 对应取证处，补齐后重过 12
│ │ │ └───────┤  仅说明偏差回 8，复验受影响交付物
│ │ └─────────┤  实现、评测或使用缺口回 6 对应批，复核所有受影响结论
│ └───────────┤  方案、容量或职责划分失当回 3
└─────────────┤  上游前提被推翻或同轨连退两次回 1，禁止降标
              ▼  终验明确通过
             [x] 13. 呈交同版实证，核对交付提交、合入、清理与终态记录提交的授权
              │     §2 产品与工程问题均有同版结论，列明交付实证及待执行操作。缺授权停在这里，用户调整目标回 1。
              │     用户已授权按计划完成所有本地提交与分支收尾。纳入主工作树全部 302 项，包含闭环技能 3 项。旧工作树 74 项差异已独立保存并核对可恢复，旧实现不覆盖正式版本。不推送。
              ▼  获相应明确授权
             [x] 14. 提交并快进合入本地 develop，在主工作区构建并隔离冒烟
              │     核对实际合入内容与受验版本一致。不能快进或冒烟失败时保留现场，按根因回退，禁止强行合入。
              │     第 23 轮 22 笔提交快进并入本地 develop，交付提交 c5ab5359e459b9d3c2ee772a52b630f33538a38b，Git 文件树 eff878bfe4af3e4936ce9a76f46ebac4b376cfa0。合入前核准 docs-6 和生产组合。合入后按原输入重建，程序写入干净提交身份，SHA-256 C91A62FD81F7DB2312F2871D4CAF17CF9D42C1DBC722CAFE5542D1FE74379E8F。其余 29 个载荷不变。merged-recovery、merged-line 和 deployed-clients 验证恢复、错误续接及多客户端。原验收数据对应上文终验二进制。
              ▼  合入及冒烟均通过
             [x] 15. 核实资源清理结果，按授权提交终态记录并核对 Git 状态
                    已保全旧工作树 71 个文件及 3 项删除，按原基线验证可恢复。差异包 SHA-256 为 a874d2363e4b8d7df92f010b69a2e3c4d8dc66be95273c88891fe71099a0cafa。
                    只保留主工作树。两条已合入的任务分支已回收，四处本轮临时目录已移入回收站，自有运行进程已退出。
                    保留原发布包、终验包、交付构建、验收记录及常驻架构师。最终三份记录的提交和工作树复核以本地 Git 回执为准。
```

#### 第 6 步如何展开

按实际批次在主图第 6 步下展开以下四项。逐批写明上游输入、验收场景、回执位置与局部回退轨，保留通往 1 和 3 的外轨。末批必须验收批次间实际调用组合，不能用若干局部通过代替整体成立。

1. **实施与快测。** 同批更新相互依赖的契约、实现、消费者与测试，清退被替代的旧实现，不留空壳、死表或过渡分支。可独立编译，受影响反例与正常对照均符合预期，实际变更与组合一致，才冻结送审。
2. **独立复核（本批独立子智能体）。** 对照冻结源码、契约与真实入口做黑盒复验，指出全部实质缺口或明确通过。缺口回本批实施，查错范围回 1，设计缺陷回 3。
3. **代码架构师独立履职。** 本批独立复核通过后，主责向代码架构师交付同版冻结材料。末批连同 B1–B4 的实际组合、跨层责任、异常恢复及残留清退一并审视。收到成果才进入职责判定。
4. **主责判定履职与放行。** 依 §3.2 区分偏离本职、履职到位但成果未过、同版双签通过。分别回本批架构师、退对应根因步骤、推进下一批或第 7 步。就地记录源码及组合 SHA-256，引用本批独立复核子智能体与代码架构师各自的回执。

#### 第 11 步终验与第 12 步放行依据

主责先核准小样本成本与硬超时，待相关改动和审查稳定后集中执行一次。保留可复查的输入、环境、冻结源码、组合、发布包及实录的对应关系。失败后只补验真实依赖受影响的部分，重新确认对最终组合适用。

- **交付与资源。** 按[构建说明](../../README.md#build)执行 `gofmt -l`、`go mod verify`、`go vet ./...`、`go test ./...`、`go build ./...`、组合封存及 `ownward-composition verify`、现役 Python 套件自检与历史夹具隔离。复用已验向量包，缺失或模型、运行时变化时用 `ownward-bundle` 重新组包验证。用 `ownward-release --build` 生成自包含发布包，在仓外净提取后使用隔离 `--data-dir`。从发布包确认 `sqlite_format=1`。用 `ownward-production-storage` 和 `product_resource/verify.py` 实测 §4 的首发格式、20,000 条存储、派生比、整树资源、前后台并发及冷暖时延，硬门槛沿用[第一版交付定义](../delivery/first-version-delivery-definition.md)的现行性能与资源数值，覆盖[关联信息验收要求](../product/related-information.md#验收要求)。离线门禁 `external_api_calls=0`。线上付费基准按[后续阶段](../workbench/engineering-backlog.md)独立开展。
- **真实使用。** 由独立于审稿人的零背景智能体在仓外空白工作区只接入 `<净提取包>/bin/ownward mcp --data-dir <隔离目录>` 与内建 `ownward_rules`。给目标与合成资料，不给源码提示、工具脚本或代查结果。验证即存即查、短事实单轮直取、显式关系与无外部组织器时的可用能力、跨场景换词查长文及核对更正、局部精准更新、降噪与移出找回、三类擦除和跨会话依据核验。新会话能用先前经验完成任务，变更后不沿用旧结论。留存完整调用、实际回答与结束状态。按 §4.2.2 记录正确依据、全部必要条件、等待与总成本。仅有进度、候选或工具返回成功不算完成。
- **异常与持久性。** 从同一候选验证 §2 的并发、拒绝、断连、重启及清理异常，覆盖 §4.4.1 跨批场景。验证语义作业通道及组织状态，三态资产干净备份，空白目录恢复即能检索导航。清空派生后仅凭权威资产跨派生契约重建，故障中断可恢复。核对保留内容、旧依据失效、已擦除信息不复活及本机分权。核实生产与评测实际输入输出一致，退役实现、死配置、死字段和误导说明已清零。

#### 第 13–15 步交付边界

- **授权与版本。** 第 13 步一次核清交付提交、本地快进合入、指定资源清理及随后的终态记录提交。只补缺少的授权，推送另需明确授权。依[提交规范](../engineering/commit-guidelines.md)核对范围，保留无关用户变更。冻结指纹按实际依赖计算，本单的执行状态和待办勾选不作为受测内容。版本号等制品输入有变化时重新判定受影响证据。
- **合入与冒烟。** 第 14 步在合入前比较候选、工作区与目标分支，确认提交准确且能 `--ff-only`。主工作区使用相同制品输入构建，隔离数据冒烟。不得提前勾完或清空待办。失败时停止清理，保留现场，依 §3.2 退回实质缺口处。恢复前先核实已生效的操作，不得重复执行已生效的操作。
- **资源与终态。** 第 15 步按[临时资源收尾](../engineering/temporary-resource-cleanup.md)核实归属和保留义务。确认合入及冒烟成功后，在授权范围内回收旧删除任务工作树 `E:/Dev/ownward-info-deletion-task/`、其临时分支、已合入的本轮工作分支、本轮临时目录和自有进程。保留正式交付物、必要实证和常驻代码架构师。清理受阻时保留待办及恢复位置。
- **最后一次落盘。** 实际清理及保留项核实后，才在本单写入合入、冒烟、清理实证与终态，核销[演进待办](../workbench/engineering-backlog.md)对应项，复原[工作待办](../workbench/work-todos.md)分隔线下方的空置提示。在本地 `develop` 上按授权只提交这三份文件的本任务收尾差异。核对提交范围、已合入版本、工作树及分支归属，确认本任务无未提交改动。以该提交和核对结果作为落盘回执，对用户报告，无须把回执再写入自身。缺授权、提交或核对失败时，按事实将未完项留在第 15 步及工作待办，恢复前先核对已生效的提交。

---

## 四、全局终局产品与架构总方案与拓扑分批

[§1](#一核心目标与产品架构边界)锁定用户结果与不可破坏的边界，[§2](#二全系统问题清单)记录待证与须解决的问题。本节是接续时的工程基线。按 §3 的同版决策更新受影响的设计，再据此实施。保留有效契约和验收下限。若一手证据推翻原假设或表明存在同等完整且负担更低的方案，必须重选机制。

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
| 11 | `ownward_read` | `true / false / true` | `id?`、`continuation?`（首包必须给 id；续包可只给 continuation，若附 id 须与游标绑定的来源一致，详见 §4.2.3）、`offset_runes?: int`（默认 `0`）、`max_runes?: int`（默认 `32000`，范围 `0..64000`；传 `0` 仅取前置元数据与更正说明而不读正文块）、`version_target?: "current" \| "original"`（默认 `"current"`，替代双正文倾泻的旧 `include_original`）、`include_archived?: bool`（默认 `false`，传 `true` 时正文 `OpenRange` 与留存原件 `OriginalRevision/OpenOriginal` 均支持按 `searchable_assets` 读取） | **按包预算前置交付** `{id, revision, created_at, updated_at, lifecycle_state, retrieval_tier, archived_at?, archive_op?, original?: {revision, original_ref}, contexts?, explicit_relations?, source?, organization: {status, revision?, error?}, clarifications, basis?, version_target, total_runes, offset_runes, returned_runes, has_more, next_offset_runes?, continuation?}`，最后流式输出单一目标版本的有界 `content`：只要留存原件存在即常驻返回 `original: {revision}` 供发现，传 `version_target="original"` 则按独立 `total_runes/has_more` 分页读取原件；**仅当 `version_target=="current" && lifecycle_state=="active" && returned_runes > 0` 时签发区间 `basis`**（读取 `archived` 或 `original`、`max_runes==0` 或越界空读均不签发活跃 `basis`） | `#2, #6, #13` |
| 12 | `ownward_check` | `true / false / true` | `bases: string[]`（1–64 项） | `{results: [{index, status, source_id?}], details?: [{index, clarifications?, has_unshown_clarifications?}]}`。`results` 按输入顺序完整列出每项的 `unchanged`、`changed`、`unavailable` 或 `unverifiable`，通过 `index` 对应输入。归档/擦除判 `unavailable`。整包 ≤48,000 字符，优先全部状态，额外更正按剩余空间附加，未读尽者以 `source_id` 经 `read` 有界续读。 | `#6, #11, #13` |

#### 4.1.2 受管语义作业通道隔离、单目录组织执行与本机运维 CLI 收敛

1. **语义作业协议物理分轨与单目录内聚执行（`/mcp/semantic` 与守护内置 `OrganizationExecutor`）：** `ownward_semantic_jobs`、`ownward_semantic_work`、`ownward_semantic_submit`、`ownward_semantic_submit_batch` 从默认 `/mcp` 彻底剥离，挂载至同一 `mcp-http` 守护的独立回环端点 `/mcp/semantic`（启动回执同步发布 `endpoint` 与 `semantic_endpoint`，另支持 `ownward mcp --role semantic-worker` 供外部工作进程或评测语义阶段同轨接入）。**在 `B2` 直接废除并删除在 `<data-dir>` 之外创建的 `os.UserCacheDir()/Ownward/organization/execution.sqlite` 与全局 `machine.lock`**（`B2` 同步删除 `internal/organization/journal.go` 与 `cmd/ownward/organization_{host,state,status,connector}*.go`，并在 `cmd/ownward/shared_mcp.go` 挂载守护内置跨平台 `OrganizationExecutor`），在主库 `ownward.sqlite` 的 `organization_execution` 表中**完整保留现役租约幂等、控制代次失效与后台单并发限流列（`request_id, token, system, principal, principal_revision, deletion_epoch, background` 及 `organization_execution_attempt` 索引）**，并扩展持久化外部调用额度、消耗与当前租约已交付连续前缀进度（`attempts, max_attempts, tokens_used, max_tokens, uncertain_state, last_block_reason, covered_end_rune`，外键关联 `assets(id) ON DELETE CASCADE`）：`claim(request_id)` 丢包重领直接命中原租约（保留 `covered_end_rune` 且不扣额度）；原租约过期后换新 `token` 接管同一 `(revision, generation)` 时，**重置 `covered_end_rune = 0`（要求新执行者从头连续覆盖原文）但严格保留并接续已耗额度（`attempts / tokens_used / uncertain_state / last_block_reason`）**；仅在资产升级新 `revision`、同版本收到新 `qualifies`/依赖失效重排 `semantic_jobs`（`assets.go:177`、`invalidation.go:67`）或切换新派生世代时重置额度，实现单目录 100% 物理自包含且 `ownward_purge` 零目录外残留。
2. **本机 CLI 命令收敛与在线委托版本强校验（精简至 8 个纯接入与运维子命令，彻底清退跨代迁移与草稿导出）：** 本机 CLI 精确收敛为 **8 个接入与运维子命令**：`ownward mcp`、`ownward mcp-http`、`ownward stop`（读取本机 `0600`/ACL `mcp-control.json` 核对 `DataIdentity + PID + Endpoint` 后持 `X-Ownward-Control-Token` 调 `/__ownward/shutdown` 优雅停服，支持正常关停旧版本守护；遇在途 `cleaning` 返 `409` 并清晰提示等待物理清零完成）、`ownward backup`（在线委托 `/__ownward/control/backup` 或离线持锁导出）、`ownward restore`（**强制要求目标 `<data-dir>` 为空白目录或同一备份未完结 `restore.json` 续接，且无在线守护**，绝不自动关停非空活动库守护）、`ownward maintain`（在线委托 `/__ownward/control/maintain` 或离线执行 `Maintain(ctx, false)` 增量排空封块与后台回收，不销毁现有分代不重嵌入）、`ownward rebuild`（在线委托 `/__ownward/control/rebuild` 或离线执行 `Maintain(ctx, true)` 派生全量从零重建，含 `--status / --cancel`）、`ownward version`。**修复 `discoverMatchingLiveService` 版本盲区：** `backup / maintain / rebuild` 在线委托时除校验 `DataIdentity` 外，**强制校验活动守护 `ServiceIdentity` 与 `CompositionIdentity` 均与当前 CLI 二进制匹配**——若检测到旧版本活动守护在线，立即拒绝静默跨版本委托并明确提示先运行 `ownward stop` 停止旧服务。**彻底删除** `migrate`（及 `--abort`）、`export-drafts`、`--drop-drafts`、`--draft-export`、`--new-system-id`、`codex-configure`、`codex-connect`、`forget`（含 `--approve`）、工作树 `lifecycle`（`--ack-archived`）及介入日常业务读写的旧 CLI 子命令（`create / update / read / evidence-read / check / search / navigate / rules / status`，同步更新 `cmd/ownward/main_test.go`）。
3. **内建协作规则统一（`ownward.product-rules/v6`）：** 废止 Codex 私有环境变量 `OWNWARD_INFORMATION_USE_PATHS=v1`、`information_use.txt` 与外围 `ownward_information_use.py` 编排；将以下核心契约浓缩入 `internal/productrules/rules.go`（同步注入 MCP `InitializeResult.Instructions` 与 `ownward_rules`）：
   - **取证与扩读。** 活跃命中 `usable_directly=true` 时可直接取用并保留 `basis`。长文的篇内定位先返回候选，优先用 `ownward_evidence_read` 批量读回原文、条件与更正；证据足够即结束，即使仍有未查范围。`incomplete=true` 表示覆盖尚未穷尽。确有未决问题且仍在本轮等待预算内才用 `cursor` 续查。到期停止自动接续，报告已核实证据与缺口。按 §4.4.2 补读未覆盖的更正。更正被截断或依据尚未签发时，保留原证据的来源、修订及所需区间，对该来源用正窗口 `ownward_read` 并沿其 `continuation` 扩读。每页返回后将来源、修订与原证据比对，按实收的非空区间累计覆盖。修订改变即舍弃旧偏移，在新版本重新定位和读证；同版所需区间与更正读齐后再使用对应依据。各次调用均计入必要取证总等待。超长全文或留存原件按其版本有界读取；默认角色用本地召回引导原文核验，显式关系表达明确采纳的含义。
   - **跨轮四态核对：** 接续或重用旧依据前调 `ownward_check(bases)`——`unchanged` 可继续沿用（仍须核对时效与适用条件），`changed` 按最新更正或正文补读，`unavailable`（已移出或已擦除）立即停用，`unverifiable`（错库或残损凭据）立即停用且不臆断已删除；归档记录仅作恢复或擦除核对对象，绝不直接充当活跃依据。
   - **修订与维护分工：** 局部改写优先用 `ownward_update(patches)` 免全文重传；保留历史并附加限定用 `qualifies`；日常降噪、可逆移出与核对 `archive_op` 恢复用 `ownward_curate`；仅当用户明确要求物理彻底抹除整项、历史残余或局部敏感片段时调 `ownward_purge`（一旦擦除完成严禁将已抹除敏感词反向复述写回）。

---

### 4.2 全链路核心机制与 `20,000` 条资源预算可行性证明

#### 4.2.1 瞬时沉淀、`<= 320B` 流式分窗保底向量与精确资源预算账本（`#2, #3, #14`）

1. **三态干净组织状态模型（含 `SubmissionUncertain` 确定性落点）：** 将对外 `organization.status` 收敛为确定性三态——`"indexing"`（刚提交词法已可查、本地嵌入排队中）、`"local_vector_ready"`（自带本地 `EmbeddingGemma` 已发布 `512` 维保底向量，混合语义+词法召回已完备可用）、`"organized"`（已完成深度语义单元切分、跨源关联与场景推导）；当 `ownward_semantic_submit(_batch)` 提交 `status: "uncertain"`（或后台执行器遇模型错误/触顶预算阻断）时，**绝不伪标 `"organized"` 亦不扩第四态**——保持或落入 `"local_vector_ready"`（若本地保底向量尚在排队计算中则为 `"indexing"`，保底向量完成后升为 `"local_vector_ready"`），将开放说明保留在受依赖保护的组织结果中，`organization_execution` 记录 `uncertain_state=1` 与执行器自身的固定阻断原因。对外 `organization.error` 只从仍有效的来源取得简短原因，同时从 `semantic_jobs` 出队避免死循环重跑（待新 `revision`、新 `qualifies`/依赖失效或 `rebuild` 时自动重排重置）；**彻底废止无条件 `"pending"`、`RequiredAction: "ownward_semantic_jobs"` 与 `ownward_search` 尾部 `16,000` 字符 `pending_organization` 刷屏**。
2. **适配 `512` Token 窗口的全长度流式分窗保底向量与精确预算算式：**
   - **严格契合 `llama-server` 上下文上限的流式累加与空派生自动就绪：** 捆绑 `llama-server` 固定运行于 `--ctx-size 512 --batch-size 512 --ubatch-size 512 --parallel 1`（`embedding/llama.go:382`），`semanticEmbeddingChunkBytes = 320` UTF-8 字节是保证字节回退分词下绝不越界 `512` token 的确定性硬上界。本次移除的是跳过长文的 `MaxRawEmbeddingBytes = 320` 门禁（`types.go:36`、`streaming_short_vectors.go`、`streaming_rebuild.go`），**保留单窗 `<= 320` UTF-8 字节不变量**：当 `OpenDeployment` 携带有效 `VectorSpace` 打开合法空派生库（如刚完成 `ownward restore`）或后台本地向量工作者检测到 `derived_state` 为空时，**自动幂等调用 `InitializeGeneration(space)` 初始化活动世代**；本地向量工作者在既有 `512 KiB` 工作子预算（隶属全后台共享上限 `3,840 KiB`）内，**独立于 `semantic_jobs` 直接扫描 `searchable_assets`（按 `lifecycle_state ASC, id ASC` 优先 `live_assets`、覆盖 `archived` 资产）**中尚未具备活动向量的记录，按不拆 UTF-8 字符边界流式切出 `<= 320` 字节窗口——全文 `<= 40,960` 字节（覆盖 `ProfileRealistic` 最大样本 `40,848 B` 在内的全部常规长文，三字节中文约 `129～130` 窗）**按实际 UTF-8 边界 `100%` 顺序无跳段扫描至该字节范围末尾**，超 `40,960 B` 的巨型数 MiB 资产按文首+文尾+全文均匀步长采满 `130` 窗——经 `boundedEmbeddingBatchEnd`（单次请求输入总字节 `<= 320 B`）逐微批调用 `s.Embedder`，在 Go 侧仅用固定 `float64[512]`（`4 KiB`）在线累加并归一化生成**该资产在 `vectors(organization)` 中的唯一一条 `512` 维向量**（单次 JSON 解码与切片峰值 `< 24 KiB`，稳居 `512 KiB` 子预算之内），原子发布 `organizations.status = 'local_vector_ready'`。当 `ownward_update` 未改动正文（`content` SHA-256 不变）时，存储层直接将上一版本已算好的基础保底向量结转至新版本基础组织行，免除重复推理。
   - **`20,000` 条存储派生比与 `20,480 KiB / 270 MiB` 内存并发精确账本：**
     - 对照 `production_storage.go:345-351, 973-984` 真实公式 $\text{derived\_storage\_ratio} = (\text{compacted\_full\_sqlite\_bytes} - \text{authority\_backup\_sqlite\_bytes}) / (\text{raw\_asset\_bytes} + \text{vector\_bytes}) \le 0.80$：`ProfileRealistic` `20,000` 条下 `raw_asset_bytes = 216,940,560 B`、`vector_bytes = 20,000 \times 512 \times 4 = 40,960,000 B`，分母为 `257,900,560 B`，`0.80` 门禁对应派生净额上限 `206,320,448 B`。本版易失定位方案沿用一资产一持久向量，`vecCount == memberCount == 20,000`、`blockCount == 21`、`filterPageCount == 646` 零变化；首发 `sqlite_format = 1` 权威表列（如 `explicit_links.rel_type`、`lifecycle_state`）同时存在于压实全库与权威备份中，在差值分子 `compacted_full - authority_backup` 中精确相消，`ownward.information/v1` 与 `ownward.derived/v5` 逻辑/导入摘要 `100%` 连续。若后续改选持久派生，须先按 §4.4.1 的例外回路重算本账及签收。真实 `llama-server` 推理下的 `<= 270 MiB` 进程树峰值工作集由 §3.3 第 11 步 `product_resource/verify.py` 实测把关（不以 `production_storage.go` 合成向量冒充推理内存证明）。
     - 进程共享上限 20,480 KiB。控制保留池 4,096 KiB，SQLite 页缓存 4,224 KiB，普通动态池 12,160 KiB，后台总占用不超过 3,840 KiB（含本地向量工作者 512 KiB）。双桥在这笔普通额度内为同时解析的复制和扫描缓冲保留总计 64 KiB：产品桥 4 个执行席位各 4 KiB、64 个等候席位各 512 B，语义桥 4 个执行席位各 4 KiB。语义等待者保留未读取的请求流。产品等待者在有界席位内只解析一次，正文及索引直接进入同一服务共享磁盘额度下的进程私有、关闭即回收的临时文件；解析工作区与内核执行额度分开计量，等待时不持有普通正文/索引内存缓冲或投影后的 SDK 信封。固定数量的描述符与请求控制对象计入整树实测。进入执行位的常规输入可用至多 96 KiB 数据/索引缓冲（64 + 32 KiB），内核工作区每笔 4,096 KiB。两笔满额前台工作与双桥解析保留合计 8,448 KiB，后台至 3,712 KiB 时在 12,160 KiB 内可同时准入。其他已持有材料按实际计量，满载时依原有前台等待/后台礼让机制接续；后台 3,840 KiB 时不虚报两笔满额同时准入。 复制和扫描必须实用上述缓冲；输入读取端定向核对实际切片长度，避免 io.CopyBuffer 经 ReaderFrom/WriterTo 另行分配大缓冲。
   - **交付范围预算。** 心跳大小与来源数无关。16 KiB 页的合成 SQLite 样例中，20,000 个标准 ID 以每批 256 行登记，含反向索引较空表增加 1,982,464 B；重开后按索引区分相关与无关目标。生产验收覆盖小范围日常交付及 6,800/20,000 来源的登记、真实重启、按 ID 续租和定向结案。多租约按实际临时空间、数据库与 WAL 容量准入，资源不足在发出材料前让渡或显式报忙，保留已授予的完整范围。到期和中断后回收，重测前台时延、20 MiB 预算、整树 RSS 与压实后占用，按 §3.3 终验要求核对既有硬门槛。
3. **公开语义组织契约内化、长文向量候选召回与有界可续取 `ownward_semantic_work`、及守护内 `OrganizationExecutor`：**
   - **补齐长文语义候选向量召回、有界 `ownward_semantic_work` 连续前缀续取与整篇覆盖门禁（根治 `#3, #14`）：** ① `streaming_semantic_work.go` 与 `streaming_embedding_batch.go` 移除 `m.ContentBytes <= 320` 候选嵌入限制——对任意长度目标资产，优先直接读取已发布的 `local_vector_ready` `512` 维向量（尚未生成时按同套 `<= 320 B` UTF-8 分窗流式累加器即时生成），完整执行 `s.Store.VectorSearch` 召回跨时期同义候选；② 为 `ownward_semantic_work` 施加 **`<= 64,000` 字符单包预算保护并增设可选 `passage_offset?: int`（默认 `0`）目标续取**：候选列表（最多 `12` 条，仅在 `passage_offset == 0` 首包携带）对已有有效 `OrganizationSnapshot` 的候选仅输出紧凑 `organization` 盘点（**不再重复 `OpenContent` 倾泻整篇候选全文**），对未组织候选流式截取 `<= 1,500` 字符代表片段；单篇超长目标从 `passage_offset` 起输出预算内编号 `passages` `[page_start_rune, page_end_rune)`——**`organization_execution.covered_end_rune` 严格定义为当前租约 `token` 下已连续交付的原文前缀上界：仅当 `page_start_rune <= covered_end_rune`（无中间跳页缺口）时才推进为 `max(covered_end_rune, page_end_rune)`（跳页取尾页绝不推进前缀，重读旧页绝不倒退；仅当 `covered_end_rune == total_runes` 时置 `target_complete: true`）**，并显式返回 `total_passages, covered_end_rune, target_complete, next_passage_offset?`（批量拉取多条 `work` 时若下一条超预算则在首条后截断剩余批次）；③ **未连续覆全超长目标严禁伪标整篇完成：** 凡当前有效租约 `covered_end_rune < total_runes`（含跳页未取中间页或换新 `token` 接管后未从头续取齐前缀），`ownward_semantic_submit(_batch)` **一律拒绝接受 `status: "complete"`**（提示按连续偏移补齐缺页或提交 `status: "uncertain"`；守护内 `OrganizationExecutor` 顺序取齐 `[0, total_runes)` 全篇后再综合提交 `complete`，超 `max_tokens` 预算则提交 `uncertain`），彻底杜绝盲截前文或跳页漏看中间限定冒充整篇 `"organized"`。
   - 每篇非空目标按确定性段落编号，过长单段以不拆字符的固定上限分成子段（每段至多 2,048 rune，绝对编号不随分页或候选改变）。`passage_offset` 表示下一段编号；编号映射的正文区间使用 rune 坐标，段落范围提交与同一编号表对应。构造 64,000 字符工作包时先为第一项的固定身份、覆盖状态、续页字段及至少一个完整目标子段保留序列化空间。候选盘点、`units`、摘要和先前分析只占剩余预算，省略时明确标出并给出正常资料定位能力。多目标超限从下一项接续。首包候选数量和内容均不得造成非空目标零前进；尾页和换租约的连续覆盖门禁沿用上条。
   - 在 `internal/semantics`（`work.go`、`organization_contract.json`、`internal/semanticstream`）公开契约内原生提供：① 确定性编号段落视图 `passages: [{index, start_rune, end_rune, text}]`；② 提交侧同时兼容整数段落区间（`passage_start / passage_end`，由内核确定性反算唯一 `TextSelector`）与 `{exact, prefix, suffix}` 子串定位；③ Schema 与指令显式纳入 `inferred_contexts`（仅对确属特定项目/环境/工具/时期限定的信息推导键值，通用事实留空 `[]`）；④ 定位或结构不合法时返回带精确 JSON Pointer 与候选段落提示的结构化校验错误供执行器单次修正。
   - 在 `internal/organization` 实现运行于 `mcp-http` 守护内的跨平台 `OrganizationExecutor`（`B2` 直接挂载入 `cmd/ownward/shared_mcp.go`），支持可选配置的 OpenAI 兼容 HTTP 结构化输出端点或外部命令工作进程（未配置时静默关闭后台外部调用，仅运行本地保底向量，彻底拔除 Windows Codex `app-server` 私有绑定）；`benchmarks/longmemeval_s/{run,prepare_materials,test_prepare_materials,test_run}.py` 及 `benchmarks/acceptance/suite/{binding,community,execution_community,preflight,test_binding,test_community,test_preflight}.py` 直接对接该公开原生契约，彻底剥离私搭外挂转换、修复与 `FRAME` 编排层（将历史 V2 `semantic_representation.py` 及最小 V2 `run/protocol` 兼容夹具封存至 `benchmarks/acceptance/suite/fixtures/kernel_iteration_v2/` 并将 `kernel_iteration*` / `test_kernel_iteration*` 改绑至该静态历史夹具，彻底解除对现役 `longmemeval_s` 的反向耦合，删净 `organization_repair.py` 及 `longmemeval_s` 旧转换单测）。

#### 4.2.2 统一有效场景与归档隔离、逐边续页导航与全覆盖篇内混合定位（`#4, #9, #16, #17`）

1. **候选准入前统一有效场景与三态 `scope` 过滤（根治 `#16`）：**
   - 在 `internal/boundedstore/context_filter.go` 建立统一有效场景判定语义：**同一资产上显式 `lexical_contexts` 覆盖同折叠键的推导 `organization_contexts`；查询未声明键视为兼容；查询声明键在有效场景中存在且无匹配值则判冲突剔除（若资产有效场景未声明该键，按既有开放兼容语义放行）**。
   - 将完整有效场景判定与精确 `scope` 过滤（`"active"` 仅 `lifecycle_state=0`、`"archived"` 仅 `lifecycle_state=1`、`"all"` 为 `IN (0,1)`）前置推入全部 5 条路径的候选截断之前（**`B1` 即在 `boundedstore` 全包完成旧 `deleted / forget_*` SQL 清退并一次性收口 `organization, vectors, maintenance_vectors(PackAllVectors/countPackableDelta/枯竭判定), lexical(pruneOrphanLexicalDataMode), lexical_rebuild(LexicalRebuildSession), range_reader(OpenRange includeArchived), effective_contexts, name_source, rebuild` 的 `searchable_assets` 可见性，确保 `maintain/rebuild` 绝不误删归档词法或归档向量**）：① `LexicalSource`；② `VectorSearch`（资产自身基础组织/向量封块与查询关联 `searchable_assets` 并按 `scope` 精确核对 `lifecycle_state`，而跨资产 `dependencies` 有效性、`semantic_jobs` 待办领取与 `VisitQualifiers` 仍严格限定 `live_assets`；`DeliveryBasis` 同步携带 `AllowArchived` 位——仅在 `scope IN ("archived","all")` 或 `ownward_read(include_archived=true)` 时允许 `AuthorizeDeliveryBasis` 对根 `UsedOrgIDs` 的归属资产关联 `searchable_assets`，递归跨资产 `dependencies` 仍强制关联 `live_assets`）；③ `NameSource` 对象线索召回；④ `streaming_search.go` 精确资产 ID 快径；⑤ 一跳关系扩展（**仅在 `scope != "archived"` 时从已通过有效场景过滤的 `live_assets` 命中选前 4 种子，扩展出的邻居节点与 `RelationEvidence` 目标亦严格限定为 `live_assets` 及有效场景兼容**）。`scope="archived"`（或带显式 `contexts`）传空 `query=""` 时走 `assets_browse_order` 复合索引（按 `archived_at DESC, updated DESC, id ASC` 前置过滤有效 `contexts`），并在仍有后续匹配记录时签发编码 `(last_archived_at, last_updated, last_id)` 键集锚点的 `srch2:` `next_cursor` 支持任意规模连续翻页到底。`retrieval_tier = quiet` 资产在宽泛召回与一跳扩展中乘降权系数（`0.35`），直接精准取用与主题恢复条件见 §4.4.2。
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
   - 本版定位材料只放在按库计量的易失缓存中。缓存与在建材料共用现有共享账本中的最高 512 KiB 准入额度，单目录只许一次构建；后台计入原 3,840 KiB 总上限，前台控制保留池继续专用。设计上界为读写缓冲 128 KiB、代表向量 64 KiB、位置/成员的定长切片 128 KiB、Top-K 小于 32 KiB、查询向量及累加器 8 KiB，余 152 KiB 用于临时解码、游标和分配容量开销。实际按同时存活容量扣账，闲置缓存可回收；超额先淘汰或分块，缓存与新构建不可各自再占一个配额。按实例、来源修订/纪元、向量空间和派生版本绑定，失效即停止复用并释放。定位材料的所有者在首次读入来源前，按同一准入顺序核对屏障并登记来源、版本及取消/完成句柄；在建、已就绪及正在使用的材料都受这一保护。屏障之后禁发旧结果，取消受影响的构建；在写锁和维护批次锁之外等待在途模型调用、读句柄及临时材料实际释放。迟到结果在交付或入缓存前重验，不能越过屏障重新发布。沿用现有相关材料清理与结案入口；占用未释放或清理失败时保持 cleaning。恢复后按未就绪计时。掉电无需恢复缓存，权威备份只依赖原有材料。现行方案不写新的持久派生。若此选择经实测不能满足冷态质量和时间，按 §3.2 回第 1 步重核前提，再依 §4.4.1 比较替代方案与受影响签收。
   - 服务在一次调用中执行确定性小批，沿用模型输入、资源让行、取消和交付校验。600 ms 可作内部让行参考。签名 `evsrch1:` 绑定实例、权限、原查询摘要、有效 `limit`、来源修订、模型/派生身份及已查位置；优先返回的离散证据不能推动水位跳过中间正文。需继续时，游标可定位下一个未查的组/成员或精确顺扫范围，覆盖只记录已实际核查证据的区域。缓存淘汰或服务重开后从可复核的同版位置重建必要部分或按确定的原文顺序接续。无法恢复且无法取得新的核查进展时，返回明确的失效或资源原因，停止自动重试；不得反复给出同位置空页。换查询或有效参数从首包开始，保留原合法请求的重试能力。未查尽时返回 `incomplete:true`，只在全部覆盖或能证明等价排除时报告 EOF。擦除、移出或撤权后按 §4.2.5 的首字节复核分界处理：准入前拦截；已准入的帧保留租约至该帧交付或关闭并释放材料，再完成物理结案。
   - 体验验收从同一取证意图的首请求起计，分列首个可用原文、必要证据和更正读齐、全篇穷尽。常规冷启动/热检索的既有 p95 3,500/600 ms 继续有效。约 200 KiB 同义取证的工程目标为就绪时首证 2 秒、必要取证累计 4 秒；进程冷且来源未就绪时分别为 6 秒、8 秒。8 秒同时是服务一次前台请求内自动计算、排队及重试的总上限；同一调用的重试沿用其截止。跨 `search/read` 等独立标准工具调用的 8 秒是智能体规则和端到端验收界限，服务无法控制两次调用之间的大模型思考。智能体在同一意图下累计已耗时间，读够即止，到期不再自动补页；仅有具体未决证据需更深核查时才主动沿原游标继续，无需人工审批。深查的新增与原累计耗时同时留证，不能靠重复请求重置原体验成绩。首包为空、超时、缺依据或仅返回候选均不计为取证成功。定向验证和 §3.3 第 11 步以同一查询组合验证非代表晚段、限定在问句之外、无字面命中、近似反例、公开游标重试与真实批读，覆盖更正超限回退、缓存被逐、更新/擦除和冷恢复。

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
   - 两版分别合并同一位置且处分一致的区间；重叠冲突拒绝。替换可为空串，或用一对 ASCII 方括号包住 1–30 个字符。括号内仅允许英文字母、数字、下划线、连字符、冒号、空格及 U+4E00–U+9FFF 汉字，例如 `[已隐去]`。对本笔所有获授权擦除的完整目标串 S，在**两版分别完成所有区间拼接后的候选正文**中检查新形成的匹配。凡匹配包含新写入字符，或跨过一次或多次编辑新形成的连接（包括空替换后两段原本不相邻的旁文接合），均属于本笔新造的匹配，拒绝整笔请求。完全映射到输入版本中同一段连续、未编辑旁文的原有无关匹配，按既有保全规则处理。这样可同时拦住标签原样写回、同批交叉写回、多个分别合法的标签拼回及标签与旧旁文拼回。比较只针对被改写的版本及本笔目标串；利用已有区间映射与有界流式匹配，跨块/超长目标保留必要的受控临时定位，不按单个标签长度截短目标串。校验完成后才允许原子发布。 目标串、邻文、选择器及命中片段仅可在本次受控工作区内比对；成功、拒绝或中断均不得将这些内容写入回执、错误文本、诊断或审计日志。拒绝仅返回目标序号、版本及冲突原因，拒绝和中断也须回收输入及比对临时资料。对已接受的执行，任何仍由 Ownward 保持可读的本次输入与临时比对副本均受下述结案门禁约束。
   - 以 64 KiB 块在写锁外只暂存确需改写的版本。各改写版本独立剔除与被擦区间重叠的显式关系，平移保留区间，按新正文重提 `part=1` 选择器。短事务内复核所有授权状态、两版载荷与纪元后原子提交，沿 §4.2.4 第 1 项按实际变更处理失效与物理回收。仅改原件时现行正文、修订及其有效依赖保留；现行载荷发生变化才推进正文修订并按活跃状态重排组织。回执按目标标明受影响版本。验收串起原件独有、现行独有、两版同一敏感事实、另一版仅含无关同串、版本漂移以及混合目标同事务清理。
   - **全载体实体清零完成门禁（`computePurgeScrubState`）：** `scope="history"` 对有无 `asset_originals` 均无条件保留现行干净 `assets.payload` 并清零 `asset_originals`、同资产全部历史 `payloads / reclaim_jobs` 及屏障前中断 `staging/ready` 载荷。三类 `purge` 统一要求后台在零外部模型依赖下将 **`scrub_payloads` 与屏障前 `reclaim_jobs` 分块/词法倒排、受波及旧派生组织与向量块（`invalidation_jobs(forget=1)`、`derived_reclaim`、屏障前 `lexical-rebuild-*` 工作库）、屏障前在途 `controlled_copies` 临时快照、以及涉及本操作目标资产的屏障前已准入交付租约（`inFlightDeliveriesForTargets == 0`）全部物理清零并完成 `WAL TRUNCATE + incremental_vacuum`** 后，方可将 `purge_operations.state` 从 `'cleaning'` 置为 `'completed'`。 对 B3 的易失定位材料，相关清理须确认受屏障影响的在建、缓存和在用持有者已实际释放，才可结案；核验在源窗已读入、模型尚未返回时提交擦除，确认结案顺序和迟到结果。 对含待删原文的 `span_redact` 执行，每一跳在接收阶段识别到完整合法帧的执行类型和目标后，先向唯一写者登记其仍可读的输入，再允许该帧成为等候执行、可回放或正在执行的材料。这也适用于直连、连接器、守护和独立内核入口收到的同键重试。登记与结案在唯一写者同一写序上裁决：原操作仍为 cleaning 时，已经识别、登记的同目标重试输入从排队起就参与结案检查，即使它不立新屏障或授予纪元等于、晚于原屏障。排队转执行沿用登记；转交另一跳时保持覆盖每份实际副本，各自关闭后释放。登记失败不让输入带入等待或执行，收回已解析材料；取消、拒绝或断连按同一责任回收。同步嵌套的解析与比对暂存可共用覆盖其完整寿命的持有者。使用现有 `verify-delivery` 的内部 `acquire` 分支，维护权限验证后只收有界的目标资产 ID（最多 64 个），与交付依据参数互斥。唯一写者在原租约/成员表登记随机 ID 和独立的“擦除输入”成员类别，沿用按 ID 续租、释放和重启观测。不采集选择器、匹配文本、正文或其副本；输入登记不能通过输出交付的 reverify，也不改变重试的操作身份、版本检验或业务状态。结案事务在原按目标索引的检查中纳入正在持有对应目标擦除输入的成员；任一同步比对或两跳输入仍可读时维持 cleaning，关闭失败保留责任并重试，最后一份输入实际释放后方可完成。若结案已先提交，随后新接纳的外部输入不得重新打开旧操作，回放完成回执前应先去除本次新增的可读原文。验收同时保留原调用和同键重试的两跳输入，让完整重试停在 FIFO 中；从另一会话查到 cleaning。只关原调用或只关一跳仍不能结案，最后相关副本及比对材料释放后方可完成，无关目标独立结案。
4. **保留整项删除墓碑的受控备份与目录锁内空白目录即刻恢复（根治 `#12`）：**
   - `ownward backup`：**若存在任何 `purge_operations.state = 'cleaning'` 在途擦除，直接拒绝备份请求**；拷贝前在 `controlled_copies(id, epoch, state, temp_path, destination_path)` 登记 `.backup-*.tmp`（异常中断或并发 `purge` 仅按 `temp_path` 销毁未发布的 `.backup-*.tmp` 临时文件，**绝不触碰或删除 `destination_path` 处用户既有文件**）；在私有快照 `stripArchiveDerived` 中清空全部派生表、`reclaim_jobs`、`scrub_payloads`、`staging_owners`、`reclaim_estimates` 以及 `scope IN ('history','span_redact')` 的已完成操作记录，并**按两层精确载荷边界清理残余明文与孤儿索引后再 `VACUUM`**：① `payloads / content_chunks` 严格仅保留 `searchable_assets.payload UNION (asset_originals.payload JOIN searchable_assets)`；② **`explicit_links`、`lexical_contexts`、`lexical_documents`、`lexical_payload_ids`（及失去文档引用的 `postings`）严格仅保留 `searchable_assets.payload`，并按 `searchable_assets JOIN lexical_documents` 重算对齐 `lexical_stats`**（彻底杜绝被覆盖旧载荷与历史原件的关系/词项摘要外泄或产生外键孤儿行——`B1` 由存储层单测直接断言两层边界与非空表白名单，`B4` 同步刷新 `adapters/core/{verify,test_verify}.py` 表列查询后全套联验）；③ **完整保留无明文的整项擦除墓碑 `purge_operations(scope='asset' AND state='completed')` 及对应 `purge_targets(operation, asset, revision)`**；发布前在互斥锁下复核 `access_header.revision` 与 `deletion_epoch` 均未变（与 `purge` 屏障严格互斥）后执行跨平台同目录禁覆盖原子重命名。
   - 所有已接受的 `execute` 均可凭服务端 `operation_id` 对账。完成操作在私有备份快照剥离过程行前固化一个无正文的终态回执。提供客户端键时沿用已有回执，未提供时用隔离于客户端幂等键的服务端操作身份。以操作号索引同一份终态回执，`status` 先取仍存在的账本，已剥离时在同一体系与权限范围读取该回执。三种 scope 恢复后均能返回同一操作的 `completed`，客户端重放沿用同一证明；未知操作号明确报未找到。不保留敏感串、定位串或原件内容。
   - `ownward restore`：**强制要求目标 `<data-dir>` 为空白目录（或含同一备份未完结 `restore.json` 幂等续接）且无活动服务**，**先获取目标 `<data-dir>` 独占目录锁**，暂存区严格建在 `<data-dir>/.restore-staging-*` 内部；只读校验首发 `sqlite_format == 1` 与 SHA-256/`integrity_check`（若备份 `derived_schema / derived_layout` 与当前程序不同则保持空派生并刷新 `store_compat` 为当前空派生契约），完成三态原子切换与实例游标签名密钥轮换后**立即返回成功**，移除前台同步全库向量重建。

#### 4.2.5 回环分权路由、跨进程交付准入租约与引用计数不断连传输（`#1, #19`）

1. **回环双桥的 FIFO 名额、分类与执行。** `/mcp` 与 `/mcp/semantic` 各有 4 个执行席位，独立等候上限为 64 与 16。先取得本桥名额，满队列直接答忙。语义请求按调用方取消或截止等待；产品请求须按真实工具区分时钟，兼容只在 JSON-RPC 正文中给出工具名及任意合法字段次序的标准客户端。对已排队的产品请求，按 §4.2.1 的固定缓冲及共享磁盘额度在接收阶段识别原帧，保留 FIFO 顺位；取得执行席位后复用同一份帧生成 SDK 信封，不重新解析或重新占位。仅 `ownward_evidence_search` 的服务截止取最初到达时间加 8 秒与调用方截止的较早者；识别前已经消耗的接收、解析和排队时间全部计入，识别时已到期立即结束，不进入内核或重算。普通写入、发现和其他工具沿用调用方生命周期。未收齐合法消息时按真实传输取消/断流关闭；过时或未取到正确证据不算时效达标。取消、超时、畸形帧及中途断开都要归还名额、文件与预算。后台长轮询不占用产品桥通道。
2. **连接器精确断连重连与引用计数会话退役：** 连接器仅在底层套接字/管道传输断开（EOF、连接拒绝/重置、管道破裂）时重连，对合法 HTTP/JSON-RPC 响应（含忙状态）绝不误重连；切换会话时采用原子在途计数 `retireSession(old)`，待 `old` 上在途调用归零后再 `old.Close()`，绝不误杀同 stdio 会话并行调用。
3. **全链路连续交付准入租约、心跳保活与唯一最终提交分界点（`B1` 存储契约 + `B4` 传输全闭环）：**
   - **B1 的交付范围由资料目录的唯一写者保管。** 守护根据生成材料时的依据核验直接资产、组织及递归输入，精确登记全部受保护来源。连接器只持有实例内不复用的随机 `lease_id`。四动作经现有常规凭据鉴权，`renew`、`reverify`、`release` 均按 ID 操作。成功回执含 ID、原授予删除纪元和到期时间，连接器可在守护重启后用同一 ID 续租。B1 到 B4 切换前保留无 `action` 的旧单次核验入口。B4 在守护内为刚生成的材料直接 `acquire`。
   - **授予。** 在同一读快照中按照原材料的依据求出去重的来源及核验版本，使用 SQLite 磁盘临时空间，有界分页。释放源读事务后，分批写入尚未生效的登记。最终短写事务核对体系、权限、资产及派生版本和删除屏障，原子发布完整登记。全局版本变化触发重新核验，允许无关变更后仍有效的材料交付。准备期间材料仍由守护保护；失败或中断的准备项交维护循环回收。全程不把整个依赖闭包复制到 Go 堆、HTTP 头、响应或心跳请求中。 登记分批期间缺任一来源均不可对外发放 ID。最终比较的是材料的原依据；全局戳一致可快行，发生漂移时须核对原来源版本、可见性和组织依赖。真实过期依既有最多三次重算及零字节错误帧规则处理。
   - **复核与替换。** 每份材料绑定一个已发布的登记。`reverify` 依据该登记复核原材料及现行访问权。复核失败时保留原保护直到材料关闭。重算产生新材料或新增来源时，在旧材料仍受保护时先取得完整的新登记，再交接、关闭旧材料并释放原租约。初次授予纪元及原材料范围不会随续租改变。释放幂等，未知或已释放的 ID 不能重建租约。
   - **重启与擦除结案。** 保留 5s 心跳与 15s TTL。旧代次已发布登记的来源仍在本机，存量库打开后保留启动观察窗，从守护实际可接收心跳起计满 15s 后才按失联规则处理；窗内续期直接接管原登记。离线独占操作不以自身运行时长认定连接器释放。擦除按索引核对屏障前授予且与目标相交的登记。已开始的写出、暂存及副本仍受保护，直至按 §4.4.2 核实各持有者已排空并完成受控残留清理；无关慢流不阻塞目标结案。恢复库使用新实例身份，旧 ID 无法在恢复库重新登记。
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
   - **跨重启交付登记属于本机运行态。** B1 在主库内维护 `delivery_leases`（数值主键、唯一随机 ID、准备/生效/回收状态、授予删除纪元、运行代次、到期时间和核验模式及版本戳）和 `delivery_lease_members`（租约主键、成员类别、资产或组织 ID、所需观测版本；复合主键去重，按资产 ID 和租约主键建交集索引）。成员表达材料涉及的资产及核验所需组织身份，保存既有活跃/归档可见性和递归依赖校验所需的事实。登记仅含标识和核验元数据。正文、摘要、来源文字与认证秘密均不入表。准备失败、释放及确认到期的登记由已有维护循环分批回收。导出剥离两表数据，恢复后两表为空，实例身份轮换。B1 建表即由四动作、擦除、备份恢复消费。B4 的局部擦除输入持有者复用原表和索引，以独立成员类别纳入同一目标结案事务；仅重核受影响的内部登记、交集与传输边界，表结构和对外工具面保持现行契约。 状态转换与材料可见性在同一写者处排序。未激活项不具有交付资格，已释放项立即不再接受续租；物理行由按租约键有界的清理批次回收。关停、备份与恢复均核对运行态归属，清理失败继续保留记录并重试。 租约写入按运行态记账，不推进资产、派生、删除或业务写入纪元。擦除收尾纳入屏障前相关登记的残余清理。

#### 4.3.2 极简二分支兼容门禁与 `ownward rebuild` 纯权威从零重建（根治 `#18`）

彻底删除 `migrate.go` 与一切跨版本格式转换分支后，在 `internal/assembly/compat.go`、`internal/boundedstore/compat.go` 与 `deployment_archive.go` 中收敛为清晰的百余行二分支门禁：
1. **权威契约硬门禁。** 首发 `sqlite_format = 1`、`storage_format`、`asset_schema` 以及资产、原件、明确关系、控制头/访问头、删除屏障、幂等回执等不可重建事实的实际结构与身份须匹配。未知权威格式、更高的不受支持布局、冲突身份、完整性错误及列明的旧审批/迁移废表均拒开并保留原库。正常运行还核对当前程序所需的派生与执行表形态；备份和离线重建先判断权威是否可读，再分别判断可重建结构。对原库中需要约束当前操作的控制状态（如在途擦除）必须能安全判定，不能据缺列推断“已完成”。
2. **派生差异与权威恢复。** 在权威契约、身份和必要屏障完整时，较旧的纯派生结构、派生契约或向量空间不符返回 `ActionUpgradeRequired`（`ChangesFormat=false`），允许离线独占 `backup`、`rebuild`。离线导出在持目录锁的只读权威连接上工作，无需先按现行派生 DDL 完成正常开库。备份使用明确的权威表列和 §4.2.4 两层载荷边界在私有快照生成本版干净归档；旧词法布局不兼容时，从权威文本在备份侧构建可立即查询的词法索引。备份不执行旧派生布局的现行生产查询。执行/交付租约是有生命周期的控制状态，只在确认原库在途义务处置安全后更换其结构；干净备份和新实例不接续旧实例的运行租约。离线重建只重建明确属派生域的表、索引和视图，使用当前 DDL、权威 `searchable_assets/explicit_links` 和有效性戳建立新世代，重排语义作业时只取 `live_assets`。重建中断保全权威事实、可恢复的进度及仍有效的旧代次；完成后原子激活候选并刷新 `store_compat`。同布局在线重建继续使用有界追赶与短切换。校验用真实不同列结构的向量/组织库走完离线备份、空白恢复、从零重建，并用损坏权威控制头做拒绝对照。
   - 两种重建模式的初始扫描和增量追赶均按同一 `(资产 ID, revision, payload)` 核验。分块读取或解析失败时，先核对调用取消及当前权威是否仍指向所选版本。已替换或擦除时，放弃旧版本并清理该次临时统计，按有界批次追赶；仍为当前版本时保留真实的完整性或 I/O 错误。最终短事务再次核对在线验证所依据的版本。

#### 4.3.3 隔离工作树 `67+6` 黑白名单、近七千行迁移/前朝兼容遗产清退与全仓文档收口（`#1, #2, #5, #6, #10, #15`）

旧工作树 `E:/Dev/ownward-info-deletion-task/worktree` 在 B1 仅作只读参考。复核时沿用以下取舍，严禁整包合入。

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
- **上下游误导源文档与挂起临时资产清盘闭环（根治 `#15`）：** 旧单第 5 步完成上游 `docs/product/*` 全 5 篇、`engineering-backlog.md` 以及两份历史/挂起任务单（`information-deletion-optimization.md`、`core-memory-foundation-convergence.md`）顶部归档止血双签净源；旧单第 13 步按授权取消暂存并删除 `first-three-modules-product-audit.md`、`temp-information-deletion-ux-issues.md` 及仓外 `isolated-env/{baseline-v2,specs/*}`；整体实现冻结后按 §3.3 第 8 步一次性同步校准 [overview.md](../architecture/overview.md)、`docs/modules/*`、[first-version-delivery-definition.md](../delivery/first-version-delivery-definition.md)、[engineering-backlog.md](../workbench/engineering-backlog.md)、[final-test-preparation-reuse.md](../engineering/final-test-preparation-reuse.md)、[information-use-exploration.md](../engineering/information-use-exploration.md)、[docs/README.md](../README.md)、`acceptance-system.md` 与根 [README.md](../../README.md)，确保跨代迁移与前朝废词在全部现行文档中 100% 零残留。

---

### 4.4 跨批实施边界

#### 4.4.1 从既有成果划分剩余工作

B1–B4 标识既有改动的来源。沿真实依赖确定重开范围，允许调整已签收的实现。涉及持久状态、契约或工具变动时，查全消费者和失效传播，核算构建、恢复、擦除、20,000 条派生比、20 MiB 工作预算与 270 MiB 进程树。按 §3.3 第 3–5 步重选并核准受影响的设计和分批。无关签收按 §3.2 复用。

| 既有范围 | 核对起点 | 跨批必须保住的结果 |
| --- | --- | --- |
| B1 持久化与信息控制 | `boundedstore`、`informationcontrol`、装配与 CLI | 首发 `sqlite_format=1`、唯一写者、原件独立锚点、幂等回执与即时停用。恢复后凭操作号取终态，真实派生表结构变化下仍能导出权威资产并从零重建。 |
| B2 向量与组织 | `core` 向量工作者、`organization`、语义契约及存储 | 长短文保底向量、三态就绪、连续前缀与已交付页面一致。未挂载执行器、执行失败、重试及交接不损伤原文，不阻塞前台，额度不重置。 |
| B3 检索与使用 | `core`、`retrieval`、`derived`、工具契约与内建规则 | 场景过滤、局部修订、全批回执预算、元数据和更正有界续读、无关写入下的归档浏览。无正文依据不可标可直接使用，相关更正与失效贯穿全部交付入口。 |
| B4 接入、交付与评测 | `cmd/ownward`、`mcpserver`、`rpcstream`、`streamjson`、内核与存储登记、评测适配器 | 标准入口与语义通道分离，真实连接器和直连都遵守分权、重试与交付边界。按 §4.2.4、§4.2.5、§4.3.1 贯通排队输入、在途输出、按 ID 续租、重启观察与目标结案，覆盖 6,800 和 20,000 来源。 |

#### 4.4.2 本轮实施安排

**接续决策（2026-12-12）。** 沿用首发存储、原文与派生边界、单一写者、操作身份、按目标登记和交付前复核。重开 B4 影响的 B1–B3 接口与实际调用，不增加表、宿主通道、常驻进程或新的使用步骤。首轮对照见 `collab/threads/20261212-alignment-run/start.log`。以下决定替换相应旧实现，其他 §4 契约继续有效。

- **一次写入只绑定一次正文。** 连接器传稳定操作号与代次，重试复用同一身份。适配器只核对请求身份来源，内核对实际参数统一计算一次规范摘要并核对已有声明，存储同事务对账。进程内调用也走该入口。对比三处计算与单次计算，不以省略权威端核验省时。
- **输入、输出和实际持有期限。** 各进程按仍持有的材料登记，实际副本分别确认关闭再释放。区分已关闭、可恢复失败及仍然持有，保留首次错误，不能缓存失败并反复读旧结果，也不能吞错提前释放。某份清理失败仍尝试其余副本。保持原来的有界 FIFO、双时钟、心跳、重启观察和首字节裁决。能识别调用且尚未写出时只回一条对应错误帧，串行写帧，不因本次登记或清理失败杀掉其他调用。已经断流或无法可靠定帧时不拼接第二帧。
- **一次导航共用一次遍历。** 存储负责有界邻接遍历及可核验的路径位置，内核负责证据分段与整包预算。页内沿同一位置推进，不逐边往返压缩签名游标。只在公开续读边界封装所需状态。多起点从入边与出边看到同一关系须去重，不能把同端点不同依据合并。保留无状态、可重试、相关变化拒止与无关写入接续。对照 48 边单、双起点，记录整包、分配、耗时及实际交付关系。
- **按需构建取证材料。** 保留可淘汰的单目录定位额度和可复核的顺扫保底。按同一来源版本与查询复用词法线索，消除占槽前的额外全文副本与 1 MiB 预留。完整覆盖和已知晚段优先须同时成立。场景键值按请求有界复用，超出常用规模仍流式处理。后台组织补向量和提交复用既有后台让行通道，同版在算与已算结果按真实所有者、修订、空间和失效条件核查。若实测跨源串行或重复推理使质量、预算和等待不能同时满足，退回重核，禁止加大预算或省略覆盖。
- **同一公开契约。** 评测在发出前落实明示预算，以服务端 Schema 为上限，续读保持原调用条件。正确计入直取、批读、分段、更正引用与重放，区分尝试和实际交付。核准专项工具子集的适用范围，不能以受限专项替代完整真实使用。冻结来源不完整直接失败。

- **相关性与更正（#1、#6、#16）。** 降噪只减弱泛查和关系扩展。精确 ID、词法唯一完整命中、词法和语义一致首选，以及请求明确匹配资料已声明的有效主题时，直接候选按正常分数参加排序。未声明键兼容但不能单凭兼容恢复权重。以相同资料前后切换 quiet/normal，分别核对精确、主题、宽泛、邻居及冲突场景。所有入口的未覆盖更正须按引用或来源补读原文并核对修订，即使有 basis、未截断或上次核对 unchanged。追到适用条件，已读区间按版本复用，循环或缺证不得自证，核实跨会话最终回答。
- **单一关联与场景事实（#9、#10、#16、#17）。** 显式边只由 explicit_links 提供。删去组织与造数写入的显式副本和 graph_explicit，以当前权威关系判断无依据推导是否被覆盖，保留独立有据关系。显式及推导场景的键、值统一用 Unicode 简单折叠，删除仅供另一种大小写语义的 lower_key、lower_value。生产写入、查询、展示、造数、重建及校验同改，核对 σ/ς 同键多值和未知键。只精简首发派生布局，资产、控制和格式标识不变，实测异构派生重建和恢复。消除一张派生表及三列，不增加常驻配额，既有容量上限原额复验。
- **按同一关系决定展示（#9、#17）。** 以现行快照中的有效声明为准。显式关系按来源、目标、类型和定位取首条。普通推导先统一方向，再按两端、类型和证据认同一条。两端分别推导时只显示最先有效的声明，另一端的有效依据不因原声明失效丢失。有据语义关系按确定方向、端点、含义及条件的规范关系 ID 识别，提交者不构成第二条边。保留相反方向、其他类型和独立依据。先裁有效性，再决定归属，最后取限及续页。导航、选父和一跳扩展共用判断，不把页内集合或不断增长的游标当作全图记忆。双端同证、异证、同侧重复、失效接替分别对比单条分页和整页。
- **按实际交付物决定清理（#1、#8、#19）。** 只有带资料的输出由内核跟踪真实来源，复用同一份有界登记清单判定关闭失败影响的目标。准入并取得持有保护后交给传输方，关闭失败保留持有保护。页内试放未接纳的资料不注册，当前路径和实际展示内容的完整依赖仍受保护。纯规则、等待状态、操作回执不包含原文或可读副本，复用直接响应，去掉全库版本依赖与无范围的资料登记。仍在交付点核验访问资格，领取和续租还须核验原作业身份。输入按原责任独立释放，不能因输出简短跳过。对照无来源输出暂停与关闭失败、凭据失效、真正的资料副本以及相关和无关目标。
- **跨页遍历（#9、#17）。** 同一有效图内以稳定边身份和确定的首次可达路径决定展开归属，保留相反方向、不同类型和独立证据。对二跳交汇按有界邻接核对最先可达的起点与父边，不能持久保存全图已见集。边仅展示一次，展开下游的判断与是否展示分离。导航与一跳候选均在取限前处理，验证三角图与菱形图、双起点、每页一条和整页的结果集合及巨型边连续性。
- **区分超时与排空（#1、#8、#19）。** TTL 只终止使用资格。材料在库内按真实持有期限保护，跨进程使用同资料目录内由操作系统持有的互斥锁，按随机登记身份精确核对。持有者先取得保护并经唯一写者确认登记有效，才可入队或接收正文。交接覆盖两跳，锁不含原文且不得提前释放。回收与登记按同一写序裁决，超时、重启窗满或收到单侧释放都不能越过仍活跃的持有者。锁占用或无法确认时保留保护，跳过该项继续无关回收，失败可重试。以进程暂停、失联叠加关闭失败对照实际关闭与持有者退出；后两种确认排空后回收失效登记和锁文件。

**长文成本复核。** 对照 `20261212-alignment-run/` 的 tracing、sha、four/six、source-2/3 和 paired2/3 实测。权重校验与预热重叠，校验和模型推理支配冷起。减到 2 或 3 个代表没有稳定收益，且减少早期方向覆盖。增至 6 线程或强制 1 MiB 读缓冲也没有可重复收益。保留四代表与原线程上限、整模型校验、完整查询和逐窗实查。复用前四个查询向量，超过四窗时只补算剩余部分；不复用其他问题的分数。

两源交替时，每源保留至多 4 个代表与 12 个精算向量，按资产、修订、有效纪元、空间和世代隔离，仍只有一个构建者和一份位置表，向量合计不超过 64 KiB，共用原 512 KiB。解除整篇暂存后，篇内查询单次工作区改为 2 MiB，避免四个并发等候者挤掉可复用的向量；不扩大任一预算。测同源、两源四路、第三来源淘汰、失效清理和重开续查。

保留所有不达标样本。核查期间 Ownward 测试与模型进程均已停止时，整机 CPU 仍有 73%–83% 负载。将构建与测量分开，预先记录外部负载、固定已编译的同版测试及输入，分别报告空闲和竞争条件，禁止以竞争态代空闲、挑最快样本、跳过校验或放宽时限。未取得满足 §4.2.2 的正式实证仍须阻止放行。

**按最终结果收口（#1、#4–6、#8–10、#17、#19）。** 依据 arch-impl-4.md、items、withheld、links、p5、cold-02。同一组合一次实施并按原子图复核，未变路径保留证据。以下取代只在导航处理试放、执行期间统一等待及依赖双套关系写入的做法。

- **按接纳的单元登记。** 同一读快照中区分搜索候选、试放、过滤与最终接纳。导航、搜索、批读和语义工作复用同一个按单元收集、随最终接纳合并或随放弃关闭的机制。搜索只为实际结果保留促成分值、关系信号与展示的来源，保留完整有序排名指纹供续页复算。整包缩减、试读超限和工作包剩余项不牵连未用来源。依赖范围仍含真实路径、语义工作引用、更正集合及递归输入。验证未用来源可单独擦除、已用来源更新后拒绝、整包回退和跨页接续。只有实际给出覆盖区间的正文才置 covered，补验自指和外部更正同时出现。
- **所有权覆盖最后一跳。** 连接器沿已有控制通道将作业身份核验与最后一次交付复核相接。作业被释放、替换或到期时不得交付旧领取、续租或工作页面。匿名单项及批量工作也按最终接纳的每项复核可领状态，纯状态和空结果不借用无范围资料登记。直接连接与转发分别验证，只有完整成功页能确认覆盖，错误帧、关闭失败或断流均不确认，不扩大权限。解析、关系暂存及脱敏比对副本失败要保留首错和重试责任，所有副本都尝试关闭，确认关闭后方可解除对应输入或输出保护。不得用关闭失败当作材料仍可读的证据，也不能因报过一次错误就失去持有者。
- **按来源隔离长计算。** 先获得预算，长时间的模型等待不占住无关擦除必经的全局闸门。沿执行读锁、前台准入和定位清理三条等待分别核查。计算接触来源前确定保护范围，覆盖使用中的定位、工作输入及重建材料，到结果接管或释放后才解除。短事务、快照和发布屏障保留，不能简单放开单写或让清理越过尚在使用的材料。反例为模型持有 A 时仅擦除 B 以及同时擦除 A/B，B 先完成，A 释放后收尾。前后台、取消和重建均有对照。
- **复用有限推理。** 并发中的相同查询和相同版本材料避免重复推理。原 512 KiB 定位额度、64 KiB 向量总量及 2 MiB 工作区不变。查询只按实际窗口、模型空间和有效身份精确复用，不保留问句正文，不把上一问的得分或位置带入另一问。失效和淘汰一并释放。冷起、两源交替和四路必须各自核对正确原文，预热四路逐笔断言首证 2 秒，不放宽 4、6、8 秒目标。保留全部超限样本。
- **去重实现。** 创建、替换、结转、擦除共用有界的关系流和批量暂存，移除额外 关系 JSON 副本及逐条事务。对比 0、64、256 条和跨批失败。二跳只在至多 16 个公共起点中按原顺序查可能的父边，保留有效性、定位、判重和稳定顺序。用高扇入首包、小图遍历和跨根续页核准。存储只给遍历位置，前沿工具直接消费首包，测试用真实产品游标或类型化位置，不另维护第二套签名协议。仅测试消费的另一邻接入口也收归相同的遍历。两类依据走同一格式分派，旧依据按原规范直接计算指纹与纪元，保留同版更正和外来、无效依据的拒止。
- **冻结语义工作在原身份下恢复。** 批内分页后即使单项足以整包返回，也按原分页工作身份先恢复领取，再核对实际输入、版本、纪元、工作 ID 和完整前缀。未变化能续，变化须拒，不能把匿名单读的新身份塞回旧分析，或以新身份继续旧提交。

**持有边界复核（#1、#9、#19）。** 本次只改 arch-impl-6.md 指出的接管、归还与依赖缺口，仍用同一组合和原第 6 步子图。
- 只在实际取得材料后保护。定位排队不占来源，拿到定位器后、查用材料前接管，释放时随材料退场。后台向量覆盖取得正文、推理、等候发布额度、暂存、校验及发布或确认废弃的全过程。共享向量的使用者接管后仍需持有自身来源，废弃失败不能被吞掉。现行和归档都在暂存前重查版本、来源纪元与可见性。检查排队 B 不被 A 拖住，向量已生成的 A 须阻止相关结案而 B 可以先完成，丢弃后无残留。
- 语义工作生成、提交、重放、补向量与重建按实际使用的输入区分。单一正文只保护所属来源，涉及组织和补充来源时在读取快照内复用现有有界来源收集及递归核验，释放快照前完成交接，保持到所有临时材料排空。阻塞推理不占公共清理闸门。覆盖三跳依赖、中间来源失效、后台重建和无关对照。
- 搜索在选边时保留关系本身的来源事实，用于排名、简卡、续页和交付。显式关系核对两端和权威版本，不从端点自动扩大到派生组织。推导关系核对实际发布者及方向，使用组织筛选场景或提供内容时仍保护相关依赖。比较 A 显式指向 B 与真正依赖 B 组织，两种情况下 B 的上游 C 改动与擦除的影响。
- 结果原件、构造失败、封页失败、语义比对和重建原件的所有消费者共用确认关闭、返回首错和重试责任。开始输出或确认已读前完成必要的原件交接，失败不发成功帧、不确认、不丢失保护。原执行器的登记在交接失败后要释放。纯控制回执传递绑定原实例、主体与控制修订的资格标识，复用现有通道在直连与中继输出前验原资格，撤回须拒绝，覆盖规则、等待、空领取、释放、空工作、维护和仅含身份及状态的回执，不建立无来源资料登记，不改变外部 API。语义提交按实际字段分流，保留原有简短原因。凡携带不确定性说明等可读材料的成功项，在同一读快照重新核对来源、修订与当前组织结果，按真实来源及递归输入交付。批量只合并含资料项的实际范围。校验失败仍返回必要反馈，不能回显原文。用单项、批量、同键重放中的引文对照纯状态，验证两跳停写与关闭失败只阻碍相关目标。保留语义作业末跳、持有者失联、独立清理和内存上限对照。

**开放说明与失败退场（#1、#8、#14、#19）。** 取代原来的开放说明双写。组织结果是开放说明的唯一来源，读取、单项和批量、重放、归档与恢复均以当前有效组织及其真实输入为准。执行账目仅保留不确定状态、额度和执行器自身的固定阻断原因。来源停用时失效说明立即不可读，清理覆盖失效派生及关联执行记录，排除旧记录中的开放文本再暴露。保留不确定状态和有效原因，不重启无效重跑。批量提交只装入成功交接的结果，任何失败含关闭失败均只留工作身份和必要反馈，不能回显引文或授予进度。验证活跃和归档 A 引用 B 时，擦除 B 在屏障后和结案后均不可再读引文，独立 C 可用。

组织暂存退场与文件关闭分开。数据库清理有确定的时间和次数上限，存储已关、无法开始写入或写入已经终止时直接返回真实错误。可恢复时保留首错、有限重试。仍失败时沿现有持久归属和维护队列交接，重开可回收，不能假定已经清空或等待永远无法成功的写入。用暂时故障、持续不可写、关闭后调用及重开清理作对照。其余沿用已核准方案和原第 6 步子图。

**批次。** 剩余工作以一个标准调用从接收、执行到证据交付及评测消费的完整候选收口。受影响的调用共享流式请求、同一批生产组件、资源账本和故障清理，分层只验局部会漏掉两跳交接及契约差异。内部按上述责任与对照定向验证，统一重封、独立复核及跨批总审。最终门槛和依赖失效规则见 §3。

已审子图见 §3.3 第 6 步。

## 前序证据

以下按旧单编号索引历史材料。原件位于本地 `collab/threads/` 各轮目录。缺原件时重新取证。审查对象以当轮冻结内容为准，任何旧签收均不得直接用于本轮放行。

- 旧 1–7 步从 `dd1f0c8` 核实 #1–#19。上游五篇产品文档、演进待办及两份历史单的八篇同版核验见 `20261206-core-alignment-step5-a1f4/10-from-codex-step6-2-r3.md`，冷读回执 `7955f662-0689-41a9-a9c1-3835582de67c`。原暂存 16 项、旧临时单与未结义务仍按原始记录查去向。
- 旧 8–13 步的设计和定案依据见 `20261207-core-alignment-b1-v2/45-design-same-version-acceptance.md`、`20261210-core-alignment-b3/` 的 31–33 号回执及 `20261211-core-alignment-b4/` 的 16、17 号回执。R27 第四节[原件及原分批清单](../../collab/threads/20261211-core-alignment-b4/r27-section4.md) 的 SHA-256 为 `498688ce1de624661c15d7ec3001a50aa41db1cb3a45eb57b63f85ba7bb25e0d`。当轮 10.1、10.2 为用户认可的主责自审，10.3 由搭档独立复核。仅记录当轮事实。
- 旧 B4 第二轮的 717 文件指纹为 `8c2b1473848c80656e5eee61e030d48fe0139c022d6894d1b3211603d001322e`。同目录 04 号为搭档签收，05 号为架构退回，06 号为第三轮交接。新候选须重新取得有效签收。旧 15–22 步尚无终验或合入结论。

<details>
<summary>历次取证、授权范围、原始签收与反例摘录（仅供追溯）</summary>

下列摘录中的步骤、角色、时态与指纹均指当时版本。当前状态只查 §3.3。

**问题调查和上游核对**

- 第 6 轮升轨校准 §1 未发版零跨代迁移边界，完成全仓 50+ 篇现行/历史文档与源码穿透排查，锁定 core-memory-foundation-convergence.md 等 15 篇误导扩散链
- 第 7 轮按 R6 盲审反馈补全 #1/#18（缺 CLI stop 与在线委托漏验守护版本）、#3/#14（semantic_work 长文跳过向量候选召回与 1+12 篇无预算倾泻）、#10（写路径 v1 三遍哈希、control 层 frozen/retired 与 streaming_preview.go 死代码）
- 第 7 轮逐行核验 #1–#19 全部源码与文档锚点 100% 精准有效、基线口径一致（零错行、零表象重复、零误伤现役评测模块），全量标注 [已核实]
- R7 全新零背景盲审员（6786572c-49f4-4766-9dfb-e0c29c6ba5eb）冷读 L1–L155（整文 SHA-256: 774350A4...）穿透全仓核验显式签“结论：通过”，#1–#19 零漏项零伪问题，正式封账
- R3 按 08-owner-sheet-r3.md 单步落盘完成受波及 5 篇洗净与归档止血、保持未变动 3 篇原 SHA-256，405 处本地链接与 4 组反例自审通过
- R3 全新零背景盲审员（7955f662-0689-41a9-a9c1-3835582de67c）通读全 8 篇显式签“结论：通过”（0 项真问题）
- R3 协作搭档（10-from-codex-step6-2-r3.md）独立核验全 8 篇最新 SHA-256 与 133 处内联链接显式签“结论：通过”（附记 #15 L128 行号偏移归入后续校准）
- 6.1 R3（7955f662）与 6.2 R3（10-from-codex-step6-2-r3.md）在同一组 8 篇 SHA-256 上均显式签通过

**设计反例、定案及授权记录**

- R25 同类有效帧时钟反例及真实解析资源小样本见 [R25 主责单](../../collab/threads/20261211-core-alignment-b4/07-owner-sheet-design-r25.md)。
- 第 8 轮：3840 KiB 后台上限、批量逐项回执及保护至材料释放均是 §4 已定约束。受控交错与批量实测推翻了 R7 的局部假设。保持总方案，按实际资源取得顺序、唯一提交裁决、租约覆盖集合成批修正，双模式沿同一重建切换原则。
- B1.3 R4 升轨重核通过——保留 R1–R4 已验证有效成果，针对 R4-1..R4-3 将最后三处局部近似彻底更换为根因解法：① 删除 collectAssetPayloadsTx 与 collectRedactScrubPayloadsTx 内存切片及动态 IN (?,...) 拼参，asset/history/span_redact 三种擦除与 Curate 级联及 scrub_payloads 入队全部改为固定参数纯 SQLite 集合子查询（零 Go 切片、零 SQL 变量膨胀）；② 保留关系优先核验并原样保留仍唯一命中新正文的已接受 (prefix, exact, suffix)，邻文被编辑或直接调用 ExtractMinimalSelector 时改用按 UTF-8 字符边界对齐的指数倍增字节窗（0→16B→64B→…→全文首尾）流式消歧，彻底消除固定 256 字符上限；③ 对 writeDurableJSON 首份持久日志（restore.json 与 .init.json）建立基于严格结构+身份校验（DisallowUnknownFields + Archive==meta / validStoreID）的未发布临时日志核验晋升与清理闭环，贯穿 RestoreArchiveWithOptions、OpenDeployment 与 InspectDeployment，严禁按前缀盲删未知文件
- 第 10 轮实测：6,800 个合法 36 字节 ID 的续租 JSON 为 265,328 B，超过 256 KiB。递归来源可继续增长；永久拒绝宽依赖或让无关资产等待都会改变 §1 的体验。保留四动作、首次授予纪元与精确交集；须修订内存登记加客户端全量重新登记的既定机制。
- B2 第 5 轮：R4 实测否定了“一项错误即可重开整轮、定向任务的租约涵盖全部阻挡”的实现假设。按 §1.3 独立推进健康资料；共同扫描器区分当前项失败与批次不可执行，全局后台名额同时参与等待和领取，等待监听同一占用者到期。储存权威、分窗聚合、三态、单名额与全部预算原额保留，§4、同版三路设计签收及用户定案继续有效。
- B3.1 合成实测：通过真实写入、语义提交及导航取得一条边，16 个条件连同源、目标共引用 18 个单元。只算 288 个互异上下文引用就有 78,244 个字符。保留 48,000 整包、全部可核验证据与无状态续页；超出空页的单边须可分段读完。见 B3 协作目录 nav-evidence-floor.log。
- B3 设计 R19 的范围取自三项合成入口实测。48 个真实关系类型的游标为 48,749 字符，合法关系说明的限定句可在 600 字符以后，100 个非空检索结果在无关写入前后身份、修订、顺序、评分相同但旧游标仍拒绝。查询可重传既有筛选，结果必须读全实际说明，排名是否相同可从原有有限候选核验。见 nav-input-contract.log、search-unrelated-control.log。
- R20 已沿用 B2 公开词法入口实测，330 字节无命中，346 字节含唯一尾词时命中正确原文；不能把单次模型输入上限倒推为公开查询上限。篇内定位需要从同一查询的实际扫达位置继续。见 evidence-long-query-control.log。
- R20 三路均需修正。15 号回执顶部已撤回原“通过”，16、17 号均指出长查询仅词法会漏掉后部同义证据。合成定时器只作约束反例。真实锁定模型的全正文 776 窗仅推理耗时 229.753 秒；正确原文、冷/热等待及完整成本见 B3 协作目录 18-evidence-wait-recommendation.md。主责按首次有效证据、必要取证累计、完整扫描及硬总截止分别核验，数值为实测支持的工程目标。用户已委托总控代表，目标与既有资源义务内通过第 9–11 步后直接继续，不设准备页或总控审批门。 R22 补证：210,351 B 未组织来源中，预定第 778 窗既非代表也未入首批；两种实际候选均用公开游标找回。耗时与质量各按实测记录，详见同一建议及 real-wait/nonrep*.log。
- 第 16 轮指纹 c41aded750ca8c8c8c48fd66153ed205f7a48b99d5f3562918f6f80bda598c3e，交接记录 43-owner-sheet-design-r16.md；前版 10.2 与 10.3 已通过。
- 第 17 轮候选及容量试验见 collab/threads/20261210-core-alignment-b3/02-owner-sheet-design-r17.md。 第 18 轮见 06-owner-sheet-design-r18.md 及 nav-unrelated-control.log。 第 19 轮见 10-owner-sheet-design-r19.md，源码仍为 B2 双签对象。 第 20 轮见 14-owner-sheet-design-r20.md；新增范围只在篇内检索。 R21 主责建议、前提及成功和失败证据见 B3 协作目录 18-evidence-wait-recommendation.md。 R22 版本及补证见 22-owner-sheet-design-r22.md。 R23 主责接续单 26-owner-sheet-design-r23.md。 R24 单行校正见 30-owner-sheet-design-r24.md。
- R8 全新零背景盲审员（ffb6d622-efed-4760-9c9b-ee1a4ed179b6）冷读冻结终稿（SHA-256: 7604d33f...）显式签“结论：通过”（0 项未决问题） R17 的 05 号回执需修正，无关写入或无关后台组织不应使同边分段反复从头开始。 R27 实际核验人及依据见 [17 号主责自审](../../collab/threads/20261211-core-alignment-b4/17-owner-self-review-r27.md)。
- 第 16 轮 ux_r16_isolated 仅依据隔离原件复核同版，通过，见 45-design-same-version-acceptance.md。
- R8 全新零背景盲审员（0842b333-275b-4cc4-bdd8-0f9fd4a38aac）穿透全仓源码与工作树核验冻结终稿（SHA-256: 7604d33f...）显式签“结论：通过”（0 项未决问题） 第 17 轮 source_r17 签 f33d2c2a…b41aab 通过，回执 04-from-source-design-r17.md。 R27 实际核验人及依据见 [17 号主责自审](../../collab/threads/20261211-core-alignment-b4/17-owner-self-review-r27.md)。
- 第 16 轮 source_r16 核实仅一段末尾增补，受控材料及授权边界成立，签 c41aded7…da598c3e 通过。
- R8 协作搭档（26-from-codex-step10-3-r8.md）独立核验冻结终稿（SHA-256: 7604d33f...）与 96 行拼轨显式签“结论：通过” R17 搭档对 f33d2c2a…b41aab 签收，回执 03-from-codex-design-r17.md，含合法边及有界游标容量对照。 R18 搭档签收 7cf764d7…6fae24，见 07 号回执。08、09 号冷核及补证确认超长筛选、说明截断及无关写入中断排名续页的缺口。 R19 搭档 11 号回执对 a4f5cfe4…678205 通过；12、13 号冷核共同指出篇内续页未绑定查询，13 号另指出长查询边界。 15 号对 R20 的原通过已由搭档撤回，适用性以回执顶部更正为准。 R21 三路回执 19、20、21 号，均需修正。 R22 的 23、24 号分别签收搭档与体验门，25 号来源门退回两处。 R23 的 27、28 号签收搭档与来源门；29 号体验门要求内建规则明确每页返回后比对。 R24 三路签收见 B3 协作目录 31、32、33 号回执。 R27 完整第四节已由 [16 号搭档回执](../../collab/threads/20261211-core-alignment-b4/16-from-codex-design-r27.md)同版签收。
- 第 16 轮搭档 44-from-codex-design-r16.md 已独立核对完整指纹与增量，显式通过。
- 第 10 轮：32-from-codex-design-r10.md 对 9f601a8a…d23b5 显式通过。随本轮修改重新核对受影响内容及同版签收。
- 主责复算第四节 c41aded750ca8c8c8c48fd66153ed205f7a48b99d5f3562918f6f80bda598c3e，10.1、10.2、10.3 均对该指纹明确通过，见 45-design-same-version-acceptance.md。 R24 复算 e0dd85dfd6f8286cc74adfa928f0ef3df60b627f9c2845699de6fa5cead640ca，与冻结原件、31/32/33 三份通过回执一致。 R27 同版 498688ce1de624661c15d7ec3001a50aa41db1cb3a45eb57b63f85ba7bb25e0d，10.1/10.2 实际为用户认可的主责自审，10.3 为搭档独立签收。
- 用户明确同意本轮三路同版审查通过的第四节作为后续实施基准，要求沿用现有分支与成果，从 B1 受影响部分接续，完成双签后推进 B2–B4 和最终验收。Git 仍依原授权边界。 总控按用户委托明确，本次在 §1 范围及既有安全、质量、资源边界内依实测修订，三路同版通过后沿用原开发授权；只有真实改变目标或不能满足硬义务时提交总控。 R24 已满足该继续条件，沿用第 13 步既有分支与有效成果。
- 继续复用 feature/core-product-and-architecture-alignment 分支、完备向量包与展开的 B1..B4 子图

**B1 · 20261207-core-alignment-b1-v2**

- 本轮范围与验证见 collab/threads/20261207-core-alignment-b1-v2/21-owner-sheet-r7.md 第 1 门。
- R5 在保留 R1–R4 有效成果基础上，成批落地固定参数 SQLite 集合子查询擦除与级联（全态覆盖 payloads+reclaim_jobs 并在 Publish 禁发已入 scrub_payloads 暂存）、已接受 selector 原样流式保留+UTF-8 字符对齐指数字节窗无上限消歧、严格内容身份核验的首份未发布 restore.json/.init.json 与中途临时文件接续清理、以及在线 rebuild 并发擦除快照中断安全重试，跑通整包与搭档 overlay-r4.json 及 R5 全套反例，ownward-composition verify（27df560a48d0da3409a269bb638e913d56a4f7908f3324dd8f3f4a520431da45）通过
- 第 9 轮源码、增量实证与基线复用范围见 28-owner-sheet-r9.md。
- 本轮主责同版依据见 collab/threads/20261207-core-alignment-b1-v2/25-owner-sheet-r8.md。
- 第 17 轮候选依据见 46-owner-sheet-b1-r17.md，源码 7576abca…c50972，含未跟踪新增源码。全仓构建与测试、组合验证已通过，等待本轮独立签收。 已收到 47-from-codex-b1-r17.md：三项实测缺口需修正，16 项正常及规模用例有效。
- 第 18 轮主责单 48-owner-sheet-b1-r18.md 与冻结指纹 412c7fe9…a28157，搭档原件反例、规模对照及全仓构建测试已通过，待独立复核。 49-from-codex-b1-r18.md 已对同版签收，11 项定向与组合校验通过。
- 第 19 轮 51-owner-sheet-b1-r19.md、r19-final-boundaries.log、r19-suite.log 绑定 e7f571fe…b783d2，已验证三个架构回执问题及正常对照，待本版搭档签收。 52-from-codex-b1-r19.md 确认三项原缺口已闭合；元数据单改对合法空正文的结转尚未通过。
- 第 20 轮 53-owner-sheet-b1-r20.md 与 r20-body.log 记录准确来源结转及独立原件复验，等待此冻结指纹签收。 54-from-codex-b1-r20.md 对本版明确签收，F19-1 闭合，版本冲突及失败后状态也通过独立实测。
- R5（15-from-codex-b1-r5.md、review-evidence-r5.md）针对冻结提交 a35c649854cf1c0e22ceb07de488e95a76d74f25 与 316 文件源码 SHA-256 64bcd6b0da4c0af8c3da8c82d8c9759147b57bb0d6e3ff8cfa994eef1959f039（0 差异）及组合 27df560a48d0da3409a269bb638e913d56a4f7908f3324dd8f3f4a520431da45 独立跑通 17 项定向与回归实测（0 失败），显式签发“通过”
- 本轮按 23-from-codex-b1-r7.md 独立签收通过。搭档核对了 316 文件指纹 12bf77eb112b87a4d1ed99d6035fa4d10baead6a765f996878c048f99a1d2a27，22 项定向用例及组合校验通过，详见同版回执与所引证据。
- R8 搭档对 479f05a0…eac121 显式通过，15 项定向用例、组合核验通过，见 26-from-codex-b1-r8.md。
- 第 9 轮通过：29-from-codex-b1-r9.md，13 项定向及组合校验通过，签收 d5daf245…b951dd。
- 历史输入：2026-12-09 Codex 架构师 01a25638-ab81-7b70-9839-a341491f784a（职责确认回信 01a2587f-1650-7a33-8175-268275c3f051）已在旧机制下交回 collab/threads/20261207-core-alignment-b1-v2/18-from-architect-b1-r1.md；旧回信不等于本次职责判定通过。
- 本轮实际成果见 24-from-architect-b1-r7.md，现任会话 01a25638-ab81-7b70-9839-a341491f784a，绑定 R7 指纹 12bf77eb…1d2a27。
- 第 8 轮成果见 27-from-architect-b1-r8.md，绑定当轮源码与组合身份。
- 第 9 轮成果见 30-from-architect-b1-r9.md，绑定 d5daf245…b951dd。
- 第 20 轮 55-from-architect-b1-r20.md 从用户资料归属、存储/派生可替换和完整使用链确认结构，独立核对租约身份、两版逐字恢复与回收账，并准确区分 B3 读检边界。主责判定实际履职到位。
- 50 号 R18 回执核对资料归属、交付身份与换代后的状态一致性，从整体职责确定保留的结构，区分复现和并发推论。B1.5 对履职判定到位；架构不签本版，进 B1.1。R16 定案后这是架构首次退回本版，非 R9 旧前提重复失效。
- 第 6 轮职责判定到位：20 号回执从用户持有可迁移资产推演模块归属，区分应保留的事务、视图与交付重验，以及多处裁决带来的维护负担。架构师对 R5 判定未过，B1.6 待最新同版双签。18 号回执及原 R6 返修单仅作历史。
- 第 7 轮职责判定到位：24 号回执核对完整批次，从跨模块并发与使用契约说明可保留的设计和真实阻断，区分运行验证与静态证据；架构未签，按外轨回第 8 步核查。
- 第 8 轮职责判定到位：按进程内外状态归属和提交阶段核查已证实的关闭项与剩余跨阶段门槛，使用实际 JSON 回执及并发生产路径证伪。实现仍未获架构签收。
- 第 9 轮职责判定到位：30 号回执从端到端资源归属与版本边界复现未决问题，区分存量成果与新证据；同版未签，返回第 8 步检验设计前提。
- B1 冻结 321 文件 SHA-256 397891d2e5f976e45dca8bab0fda229c8b6f59385500bb3d1cf799f3ab83c9ea，202 生产文件组合 e3e8fd200f1e8a13ccbd00687f55045a21c7ac1735945822186660185e226b1f。依据 54-from-codex-b1-r20.md、55-from-architect-b1-r20.md；交接前已重新核实完整实际字节。

**B2 · 20261209-core-alignment-b2**

- B2 第一轮已完成退役，真实工作区全仓构建、测试及组合校验通过；303 文件指纹 32339af5…677c4c。主责单和冻结原件见 collab/threads/20261209-core-alignment-b2/。 R2 的原始反例和全仓验证已通过，见 03-owner-sheet-b2-r2.md，等待本版签收。 R3 主责单 06、架构原件复验、正常/失败两跳与串行全仓均通过。 R4 的 08 号单记录 07 号反例三例自动恢复及全仓结果。 R5 的 11 号单记录后台及两种同步消费者、定向名额到期与全仓证据。
- 04-from-codex-b2-r2.md 对 303 文件 9f2fe1fd…44e5e9 签收通过，补验执行器、额度及失败恢复，188 文件组合与结束指纹一致。 R3 的 07 号回执确认仅余一项 P1，运行时阻断、直接释放及控制修订后补向量可能停滞。 R4 的 09 号回执对 304 文件 15fd53d4…6b4db3 显式通过，10 项定向复核通过。 R5 的 12 号回执对 304 文件 1990d64e…5c5dc8 签收，11 项定向测试通过。
- 05-from-architect-b2-r2.md 已交回第 2 轮架构结论。 第 4 轮正式回执见 10-from-architect-b2-r4.md。 第 5 轮同版签收见 13-from-architect-b2-r5.md。
- R2 主责判定到位。架构师从原文交付与费用事实的归属、后台工作与维护的协作、总账与子预算的一致性独立核验，并从真实入口区分已闭合和未闭合义务。本版架构未通过，回 B2.1。 R4 履职到位。10 号从资产可独立检索和后台名额的时间边界验证全批，就关键历史事实给出对照，区别首次超时和可复现阻断。第二次架构未签，返回第 8 步。 R5 履职到位。13 号从资料权威、策略独立性、发布时的权限与版本、后台资源和健康资料的可用性把关，并用混合活跃/归档、故障恢复、真实交付与跨派生恢复场景核验，18 项独立用例通过。
- B2 第五轮 12、13 号同版签收，主责结束前再次复算 304 文件 SHA-256 1990d64ed0eb25c3dcfec7581126bbf6e036c5007e9c58ec05d53cecef5c5dc8 与 189 生产文件组合 95a1669678541d74eeedcfc509e9f265c67a49dfa6e1eb63d4fe7462ccf203d9

**B3 · 20261210-core-alignment-b3**

- B1 架构回执 55 的 B3 实测交接：零字节或不交付正文时不得签可用 basis，按 ID 检索不得把无可用依据的结果标记 usable_directly=true；纳入读、检、核验的端到端用例。
- collab/threads/20261210-core-alignment-b3/01-owner-sheet-b3-r1.md，322 文件 d3cf63dc593a7eaff66bc57230a6c2cd08978a6b2d5237bb947c1d75cad4127f，全仓构建测试及 201 个文件组合通过。 第二轮 35 号主责单及 fingerprint-r2.json，091c8a3d78bc01d3979584e5c80defd249f600e4e5db5f4394cc8e0728a3fe3c。 第三轮 37 号与 fingerprint-r3.json，3b51f8e14296fe5295af4711851bafabd517b34adf2b2aa26d66bf9cfa8ddd83。 第四轮见 40 号及 fingerprint-r4.json，44c33078388a70a9ea38672cc70e82962d492dc058cfbe4e9755aa4bef23c4f3。 第五轮见 42 号及 fingerprint-r5.json，b144d47ef355faf40ee74f1b366827f619940dae5164032bd35707b170bac46c。 第六轮见 45 号及 fingerprint-r6.json，2a0f66ddbfc5868381919af71aa358fcdf2ff19f904cb487d97901c6cc08987f。 第七轮见 47 号及 fingerprint-r7.json，3072919e3150223b9b691d95efbd8a9953927b5f1e11f463d636f24392b9720d。 第八轮见 50 号及 fingerprint-r8.json，de63dc207d8b7513e1ebb4de850568ba39c2c51f169870e006e849b07fb7b7d5。
- 34-from-codex-b3-r1.md 对首轮同版判定需修正，退 B3.2。 36 号确认仅余首次输入预算等待，退 B3.2。 38-from-codex-b3-r3.md 已签同版完整批次。 41 号保留四项返修，固定真实非代表冷态未达标，退 B3.2。 43-from-codex-b3-r5.md 对第五轮同版完整批次签收通过。 46 号正式确认跨条带已知依据的优先取证未达，退回 B3.2。 48 号对第七轮完整候选签收通过。 51 号对第八轮同版完整批次签收通过。
- 39-from-architect-b3-r3.md 绑定第三轮 323 文件，架构审查未通过。 44 号绑定第五轮冻结候选，未通过。 49 号绑定第七轮实物，架构未过。 52 号签收第八轮完整成果。
- 第三轮已履行架构师本职。39 号以实际资产、组织、查证和分页职责为据，核对了上下游及同因工作量；该版本未过，回 B3.1。第 4 轮需重新交审及判定。 第五轮已按本职工作。44 号从取证覆盖归属复核全批，前轮阻断已实证收敛；仍有局限于线索通道的一项实现缺口，按 R24 原定完整区间义务退 B3.1。 第七轮履职到位：49 号对前序承诺和依赖作了整体判断，并用标准入口交错读证与实际缓冲量定位两项独立缺口。源区间和覆盖已通过，回 B3.1 重核状态归属及资源责任。 第八轮履职到位。52 号从来源与查询状态归属、资源寿命及不同智能体的真实交付复核完整 B3，自设正负游标交错和缓冲对照，辨明签收与第 18 步边界。
- 51、52 号针对 327 文件 de63dc207d8b7513e1ebb4de850568ba39c2c51f169870e006e849b07fb7b7d5 同版通过，204 文件生产组合 d4e2166158a55b79e32eaf542c88c7fc3cb432df4cbfa46e204dddc3cc97ff8d 已复算。

**B4 · 20261211-core-alignment-b4**

- 见 B4 第一轮 01 号主责单。
- 见 [B4 第二轮主责单](../../collab/threads/20261211-core-alignment-b4/03-owner-sheet-b4-r2.md)。公开历史 CLI 在空工作目录、无 PYTHONPATH 下启动正常；未变证据按依赖复用。
- [B4 第二轮搭档签收](../../collab/threads/20261211-core-alignment-b4/04-from-codex-b4-r2.md)。717 文件 8c2b1473848c80656e5eee61e030d48fe0139c022d6894d1b3211603d001322e；该轮搭档通过。
- [05 号正式架构回执](../../collab/threads/20261211-core-alignment-b4/05-from-architect-b4-r2.md)已收到，同版未通过。
- 05 号从系统职责、真实入口、失败状态及跨进程材料归属独立审视完整候选，已履职；结论未过，回 B4.1 汇总修正。

</details>
