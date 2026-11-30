# Ownward 架构概述

本文描述当前生产实现的全局架构，涵盖同心单向分层、职责与状态归属、关键运行机制及演进边界，是进入各模块设计的总入口。[愿景](../vision.md)与[架构演进方向](evolution-direction.md)说明长期追求和取舍，[产品需求](../product/requirements.md)说明产品应满足什么。本文只描述已落地的当前生产架构（第 1 层核心记忆引擎），远期能力登记见[长期能力渐进支持需求](../product/future-capabilities.md)。

## 核心结构与职责

Ownward 是由用户持有、供外部智能体共同使用的个人信息基础设施。当前生产架构严格收敛为**两圈同心单向依赖结构**：内层**纯粹记忆内核（Core Memory Engine）**仅依赖文件系统、SQLite 与向量能力端口，对网络拓扑、多主体审批队列、图形工作台及特定宿主私有协议完全无知；外层本地适配与装配层单向调用内核公开契约，不读改内核私有表。开放语义理解与用户任务推理由外部智能体承担，Ownward 内核绝不内置代答任务的通用大模型。

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ 正交外层适配与装配层（单向调用内核公开契约，不读改私有表）                  │
│  ├─ 本地入口与共享守护：cmd/ownward (CLI + ownward mcp stdio + mcp-http)    │
│  ├─ 标准协议桥接：internal/adapter/mcpserver + internal/rpcstream           │
│  ├─ 单机控制与装配：internal/config + internal/informationcontrol + assembly│
│  └─ 可选宿主协作端口：internal/organization + hostmaterials + codexplugin   │
├────────────────────────────────────────────────────────────────────────────┤
│ 纯粹记忆内核 Core Memory Engine（仅依赖文件系统、SQLite 与向量能力端口）    │
│  ├─ 领域与稳定契约：internal/domain + internal/contract + productrules(v5)  │
│  ├─ 权威资产与单库控制基座：internal/boundedstore（资产/原件/词法/遗忘屏障）│
│  ├─ 流式检索、导航与异步组织内核：internal/core + retrieval + derived       │
│  ├─ 有据语义与流式预算：internal/semantics + semanticstream + streamjson    │
│  └─ 可替换本地向量端口：internal/embedding + internal/resourcebudget        │
└────────────────────────────────────────────────────────────────────────────┘
```

| 组成 | 承担的职责 | 与其他部分的关系 |
| --- | --- | --- |
| 产品装配（`assembly` / `composition`） | 校验构建期封存的 7 个核心组件角色（接入、权威基座、内核、产品规则、语义、向量与向量空间）及存量库兼容契约，打开资料库并装配服务 | 所有本地入口走同一装配校验，不在请求中动态热替换内核或向量空间 |
| 单机权威控制（`informationcontrol`） | 维护体系身份（`SystemID`）、本机双令牌运行隔离、两阶段可信 TTY 遗忘屏障与备份恢复隔离 | 在准入、提交与最终交付点执行控制状态校验；普通 MCP 连接不持有破坏性控制令牌 |
| 信息执行内核（`core` / `retrieval` / `semantics`） | 执行确定性瞬时写入、短文本向量微批与语义工作调度、混合检索单轮直取、无状态图导航与来源核对 | 消费权威资产与当前有效派生世代；结构与定位校验不代替外部智能判断开放语义真伪 |
| 有界持久化存储（`boundedstore`） | 在同一 SQLite 库（`sqlite_format = 2`）分表隔离保存长期权威资产、来源原件接缝、控制账本与可重建派生索引 | 共用单写者短事务与 `20,480 KiB` 进程内四分块内存预算，杜绝全库驻留内存 |
| 本地向量能力（`embedding`） | 管理随包交付的 `EmbeddingGemma-300M Q8` 模型与 `llama.cpp` 子进程，支持前台高优查询抢占后台微批 | 与语义理解解耦；向量子进程异常或查询超时仅降级向量通道（`vector_degraded: true`），不阻塞读写与词法检索 |
| 外部智能体及可选宿主组件 | 主导用户任务推理、按需多步取证，并通过统一契约提交带原文依据的语义组织结果 | 标准 `capabilities: {}` MCP 宿主开箱直连；可选 Python 信息使用层与 Codex Hook 插件运行在宿主侧 |

<a id="运行与部署"></a>
## 运行与部署

主程序由 Go 编译，正式发布包内聚可执行文件与锁定摘要的本地 CPU 向量包（`bin/embedding/`）。Windows 发布二进制采用标准控制台子系统以原生支持终端交互确认，同时对 Ownward 派生的后台守护（`mcp-http`）与本地模型子进程（`llama-server.exe`）启用隐藏窗口与独立进程组（`HideWindow` + `CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS`）及 Job Object 退出联动，确保 GUI 智能体宿主调用零黑框弹窗。

```mermaid
flowchart TB
    subgraph Host["外部智能体宿主（含知行、Codex 等标准 MCP 客户端）"]
        Agent["任务推理与语义组织"]
        Use["可选宿主信息使用与核对组件"]
        Connector["ownward mcp（stdio 连接器，仅持 bearer_token）"]
        Agent <--> Use
        Agent <--> Connector
        Use <--> Connector
    end
    CLI["本机 CLI（透明委托或直连；TTY forget / backup / maintain 持 control_token）"]
    subgraph Service["同目录唯一活动 Go 守护（ownward mcp-http, 127.0.0.1:0）"]
        Access["回环流式 HTTP 接入与双令牌鉴权"]
        Engine["Core Memory Engine（20 MiB 四分块预算）"]
        Store["SQLite v2（46 持久表 + 11 按需 TEMP 表）"]
        Access <--> Engine
        Engine <--> Store
    end
    Vector["受管本地向量子进程（llama-server.exe, <= 270 MiB 整树 RSS）"]
    Connector <-->|回环 HTTP + bearer_token| Access
    CLI <-->|在线委托或独占 .ownward.lock| Access
    Engine <-->|前台优先抢占 / 后台 <=2 条微批| Vector
```

- **免 `setup` 双令牌回环直连与 OS 权限边界：** 首个连接某资料目录的 `ownward mcp` 自动拉起单实例回环守护 `ownward mcp-http --listen 127.0.0.1:0`，在 `<data-dir>/runtime/` 下以显式权限（POSIX 目录 `0700`/文件 `0600`、Windows 当前用户受保护 DACL，清零继承 ACE）分别写入：
  - `mcp-service.json`（常规 `bearer_token`）：授予常规读写、检索导航、语义工作、非删除遗忘提议（`ownward_forget_request`）及进度查询（`ownward_forget_status`）；`ownward mcp` 连接器物理不读取控制令牌。
  - `mcp-control.json`（控制 `control_token`）：仅限本机 CLI 交互式遗忘裁决（`ownward forget --approve/--decline`）、备份导出（`backup`）与维护重建（`maintain / rebuild`）调用 `/__ownward/control/*`。
- **CLI 在线透明委托与停机独占直开：** 目标目录已有活动 `mcp-http` 时，常规 CLI 命令自动通过回环接口透明委托，不争抢 `assets/.ownward.lock`；无活动守护时直接持独占锁在进程内执行并干净退出。

## 信息与状态归属

`SQLiteFormat = 2` 主库精确创建 **46 张持久非 `TEMP` 表**（16 张权威与控制表 + 30 张可重建派生与维护表）、`live_assets` 视图、17 个触发器及按需连接级 11 张 `TEMP` 表（另独立词法重建工作库按需 4 表、离线容量播种暂存 1 表）。

| 状态类别 | 持久化与运行态对象 | 崩溃恢复与失效边界 |
| --- | --- | --- |
| 长期权威资产 | 7 表：`assets`、`payloads`、`content_chunks`、`asset_originals`、`explicit_links`、`source_epochs`、`operation_receipts` | 唯一不可重建真相；64 KiB 分块流式落盘，`KeepOriginal` 原件接缝受同一回收与遗忘保护；仅经本机真实 TTY 确认的整项 `forget` 物理擦除 |
| 单库权威控制、迁移与遗忘屏障 | `storage.json`、`assets/manifest.json`（含 `migrating-v2`）、`migrate.json`；9 表：`store_meta`（`instance_id`）、`storage_migration`、`authority_header`（`confirm_secret`）、`access_header`、`forget_operations`、`forget_targets`、`controlled_copies`、`staging_owners`、`scratch_files` | 承载体系身份、遗忘全周期账本（`proposed → declined \| cleaning → complete`）及受控副本屏障；只要 `controlled_copies`、`migrate.json`、旧源目录或屏障前词法库尚存，严禁将遗忘标为 `complete` |
| 可重建派生数据 | 30 表：词法 5 表、分代与组织 10 表（`organizations` 与 `dependencies` 含持久 `source_epoch`）、向量 5 表、图与游标 5 表、回收与重建 5 表 | 可随时清空并仅凭权威资产全量重算；任一目标或依赖资产修订、组织快照或 `source_epochs`（含新增与遗忘撤除 `qualifies` 更正）变化，提交事务与读/交付路径零窗口同步屏蔽旧组织，后台经 `invalidation_jobs` 级联退役 |
| 本机运行锁与临时态 | `assets/.ownward.lock`、`runtime/mcp-*.{lock,json,log}`、`scratch/*`、宿主材料工作集 | `InspectDeployment` 纯只读不改磁盘；持锁打开时清扫遗留 `scratch/`；运行态文件不承载持久业务权威 |

进程内 `resourcebudget` 总上限硬锁为 **`20,480 KiB`（`20 MiB`）**，划分为四块互不越界的配额：控制保留池 `4,096 KiB`、开库常驻 SQLite 页缓存 `4,224 KiB`、后台动态硬子上限 `3,840 KiB`（含短向量微批、`maintain` 及收敛为 `3,584 KiB` 工作区的流式 `rebuild`，且 `foregroundWaiters > 0` 即主动让渡），使前台普通池恒留 `>= 8,320 KiB`——在任何后台满载下均保证至少两个并行 `4,096 KiB` 前台流免竞争获批。

<a id="六信息内核与产品运行"></a>
## 信息内核与产品运行

<a id="保存与组织"></a>
### 瞬时确定性落盘与优先级异步组织

新建、批量创建与更新采用唯一确定性前台写主链：流式分块暂存与词法预建后，在单写短事务 `Store.Publish` 内原子提交权威资产、可选来源原件、显式关系、词法统计、`source_epochs`、`invalidation_jobs`、`semantic_jobs` 与幂等回执（支持显式 `client_operation_id` 跨进程重放及单次调用内闪断对账），**`0 ms` 立即可经词法检索查到，前台绝不等待本地模型推理或候选扫描**。

- **`<= 320` 字节规范短文本向量三条接续路径：** ① 活动 `mcp-http` 守护后台协程按每次 `<= 2` 条微批低优先级补齐向量；② 无守护 CLI 直写退出后，由下次守护启动自动扫描、`ownward maintain` 同步排空，或无守护 CLI `ownward search` 首包按 `<= 400 ms / 8 条` 软时间窗有界追平。前台查询向量在 `llama.go` 优先抢占后台微批。
- **有据语义组织与全依赖有效屏障：** 长文摘要、线索与跨资料有据关系通过 `ownward_semantic_jobs` / `ownward_semantic_work` / `ownward_semantic_submit(_batch)` 按需或经租约异步完成；未挂载外部执行器时核心读写、词法、显式更正与短文本向量完整可用，待组织状态在 `ownward_status` 与 `ownward_search.pending_organization` 中透明可见。新建/更新更正及 `CommitForget` 撤除更正在同一写事务推进受影响目标的 `source_epochs`，并在预检、发布事务与同步读路径三端统一阻断过期组织。

### 单轮可核验直取、主动探索与交付点递归重验

- **自适应单轮直取与整包预算（`MaxSearchResponseChars = 48,000`）：** `ownward_search` 在 `<= 256 KiB` 分块内部缓冲中构造整份 JSON 响应（总长严格 `<= 48,000` UTF-16 码元，适配 `100,000` 字符宿主截断线）。当命中完整正文 `<= 512` 字符且 `<= 1,536` UTF-8 字节、位于当前页前 8 名且无外部 `qualifies` 更正时，直接输出 `usable_directly: true`、完整权威正文、`revision` 及与 `ownward_read / ownward_check` 逐字符同构的 `basis`，实现简单记忆 **1 轮工具调用闭环**；超预算或带外部更正的命中退回紧凑/最小定位项（`usable_directly: false`，携带 `clarifications` 或 `has_unshown_clarifications: true`），并以同时绑定库快照纪元与 `(retrieval_mode, vector_space_id, query_vector_sha256)` 的无状态签名游标 `srch1:` 翻页（纪元变化或向量降级/恢复双向切换均返回 `ErrSearchSnapshotChanged` 要求重查，杜绝静默漏项或重项）。
- **无状态零写库导航与按需核对：** `ownward_navigate` 采用签名压缩游标 `nav3:` 全程零 SQLite 写入；长文证据通过 `ownward_evidence_search` / `ownward_evidence_read` 与 `ownward_read` 按需扩读，旧依据通过零模型 `ownward_check` 批量复核（协作规则 `ownward.product-rules/v5`）。
- **对外交付前递归有效性重验：** `ownward_search` 与 `ownward_navigate` 在向宿主写出任何字节前，于 `AuthorizeDeliveryWithOrganizations` 内同步复核直接来源纪元及本次消费全部派生组织的递归依赖闭包 `organizationInputsCurrent`，当场拦截直接更正、多跳传递更正与子组织快照替换交错并重算。

## 信息使用与宿主协作

<a id="信息使用层的运行边界"></a>
### 信息使用层的运行边界

信息使用层运行在外部智能体宿主一侧，协助智能体将原始需求、已获原文依据与未决条件组织为结构化结论，并通过有界近期材料工作集在会话恢复或新轮次前自动调用 `ownward_check` 核对来源变化。标准 MCP 宿主仅连接 `ownward mcp` 即可通过 `productrules/v5` 与工具契约完整完成主动存取与按需核对；Python `UseSession` 组件与 Windows Codex 原生插件在此基础上提供可选的宿主侧流程编排与自动 Hook 核对。详见[信息使用协作](../modules/information-use/README.md)与[信息变化](../modules/information-change/README.md)。

## 用户控制、恢复与存储迁移

- **两阶段本机可信 TTY 遗忘：** 智能体仅能通过 `ownward_forget_request` 提交非破坏性删除提议并获取服务端权威预览；用户须在真实交互式终端运行 `ownward forget --approve <op_id>` 核对正文预览并输入动态核验码。命令先核实或自动拉起后台 `mcp-http` 守护接手，再原子提交停止使用屏障并立即返回，由守护后台擦除正文、原件、派生索引与受控副本，直至同事务落盘 `state='complete' & status='completed'` 后方允许空闲退出。
- **备份、恢复与在线流式重建：** `ownward backup` 在线或离线导出权威资产、控制账本与确定性词法索引（剥离世代语义与向量）；`ownward restore` 向空白目录恢复时无条件重生成随机 `(instance_id, confirm_secret)` 使旧确认码失效（冻结/退役历史归档须显式传 `--new-system-id` 分叉新体系身份）。`ownward rebuild` 以 `3.5 MiB` 后台工作区在线流式重算全部词法与本地向量索引并复用仍有效的已接受语义结果，原子切换世代。

<a id="当前替换与研发边界"></a>
## 组件替换与演进边界

构建期通过 `cmd/ownward-composition` 封存全部核心组件身份与数据契约。跨存储格式演进（`v1 → v2`）由单目录独占锁命令 `ownward migrate` 驱动：在创建任何候选副本前先原子落盘 `assets/manifest.json = migrating-v2` 双向隔离旧版程序，于 `stores/<target_id>` 写时复制完成格式转换、旧组织来源回执核验（无正常发布回执或曾受更正影响的旧组织保留原文并保守退役重排）与完整性校验，以原子替换 `storage.json -> target_id` 作为唯一不可逆提交点，确认双指针就位且目标激活后物理擦除源副本再解除遗忘完成门禁；含未发布历史草稿的 `v1` 库默认只读阻断，须先经 `ownward export-drafts` 导出并在持锁复核摘要一致后显式转换。

跨组件变更与证据复用边界遵循[架构变更约束](../engineering/architecture-change-rules.md)、[内核持续演进体系](../engineering/kernel-evolution-system.md)及[验收体系](../delivery/acceptance-system.md)。

<a id="模块设计入口"></a>
## 模块设计入口

| 需要深入的问题 | 现行设计入口 |
| --- | --- |
| 资产持久化、有界读写、`20 MiB` 预算、索引回收与 `v1 → v2` 迁移 | [存储入口](../modules/storage/README.md)、[存储架构](../modules/storage/architecture.md)、[有界存储实现](../modules/storage/bounded-runtime-design.md) |
| 瞬时写入、短向量微批接续与异步语义组织 | [存取与派生处理](../modules/storage/ingestion-and-derived-data.md) |
| 语义理解边界、持久 `source_epoch` 依赖屏障与关系图组织 | [语义理解](../modules/semantics/README.md)、[关系组织](../modules/semantics/graph-organization.md) |
| 混合召回、单轮可核验直取（`usable_directly`）与游标续页 | [检索体系](../modules/retrieval/README.md) |
| 本地向量模型、前台抢占调度、超时退化与表示空间 | [向量能力](../modules/embedding/README.md) |
| 本机双令牌隔离、可信 TTY 遗忘与备份恢复边界 | [用户控制](../modules/information-control/README.md) |
| `qualifies` 明确更正、同构 `basis` 按需核对与宿主接续 | [信息变化](../modules/information-change/README.md) |
| 宿主侧信息使用编排与快慢取用接续 | [信息使用协作](../modules/information-use/README.md) |
| 远期多模态原件摄入、细粒度授权、跨设备共享与可视化空间 | [长期能力渐进支持需求](../product/future-capabilities.md) |

单模块的具体契约与实现设计见上述对应文档；凡涉及跨模块的全局职责划分、运行关系与兼容边界，以本文为准。
