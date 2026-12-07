# 回归核心长期记忆底座：产品收敛与架构重整

> 类型：产品定位回归与核心架构重整（已完成历史阶段档案 · 现行统一归口见 [core-product-and-architecture-alignment.md](core-product-and-architecture-alignment.md)）
>
> **归档与归口声明：** 本文为早期 `develop@e8b5af3 → dd1f0c8` 清退第 3/4 层外围重实现时的阶段性重整记录，已关闭归档，仅供历史溯源审计，**不再承载任何现行产品、存储或运维契约**。文中当时遗留或阶段性引入的旧机制——包括未发布阶段 `v1 → v2` 七切点 `ownward migrate` 状态机、`owner_drafts / ownward export-drafts` 草稿导出守卫、`frozen / retired` 历史归档 `--new-system-id` 分叉、`desktop.json` 与平文件 `control.json` 旧目录寻址、两阶段交互式终端 `ownward forget --approve` 核验码审批、`<= 320` 字节短文本本地向量上限、搜索默认尾随 `pending_organization`、以及 Windows Codex 私有插件/执行器与外围 Python 信息使用编排——均已由 [核心产品与架构全局校准](core-product-and-architecture-alignment.md) 统筹纠偏并清退替代（定型表结构直接作为首发 `sqlite_format = 1`），严禁后续设计、编码或审查将本文旧条款当作有效约束。

## 一、定位回归、现状症结与重整方向

**`Ownward` 的核心定位是与个人智能体配合的长期记忆与信息底座：将人在真实工作与生活中积累的事实、避坑经验、领域知识及现实变化沉淀为归属用户本人的持久资产，让智能体在后续任务中快速、准确且不受旧信息误导地取用。** 本项目最初正是为承接个人智能体剥离内置记忆后的长期复利需求而立项（[需求起点](../origin/user-requirements-original.md)）。本任务对 `Ownward` 开展战略收敛与架构重整——清退过早塞入首版的远期重型外围功能，聚焦第一层核心长期记忆引擎，把日常接入、写入、组织与检索探索链路打磨至顺手可靠的一流水平，并以清晰的单向分层边界承接未来扩展。

### 1.1 第一性原理下的产品四层递进关系

个人信息体系并非平面功能集合，而是必须自下而上逐层夯实的四层结构；**底层高频能力尚未做到顺畅稳固之前，跳层叠加重型上层机制只会制造阻塞核心体验的系统负重**：

| 层级 | 核心职责与用户价值 | 成立前提与检验口径 | 本次重整裁决 |
| :--- | :--- | :--- | :--- |
| **第 1 层（核心基础层）**<br>核心长期记忆引擎 | 本机智能体低摩擦直连；前台资产落盘与后台语义组织解耦；底座检索与导航高效响应（待验证设计目标为前台落盘几十毫秒级、单步检索导航百毫秒级），支撑简单记忆单轮直取、复杂问题由智能体多步主动探索且防过期误导，同时守住不可逆遗忘的用户控制边界 | 独立成立；长期产品目标是第一用户在知行及主力智能体中高频顺畅使用，本任务交付以隔离环境下真实构建产物与宿主接口的可复现任务闭环验证为准 | **唯一聚焦目标：收敛打通并做到一流质量** |
| **第 2 层（输入扩展层）**<br>富格式与存量资料摄入 | 本地文档目录、Markdown、PDF 及多模态原始证据的低摩擦批量摄入与原件无损留存 | 第 1 层低摩擦写入、异步组织与主动探索已稳固顺畅 | **暂缓建设**：保留来源原件等最小资产扩展接缝，不进入本次范围 |
| **第 3 层（可视与多方治理层）**<br>独立工作台与多主体细粒度权限 | 面向人类的图形化知识浏览/长文写作界面，以及面向不可信第三方智能体的多主体分级审批与受限协作 | 第 1、2 层已积累高价值日常资产，且出现真实多主体隔离诉求 | **清退现行重实现**：剥离出核心底座 |
| **第 4 层（网络与多端层）**<br>跨设备同步、远程托管与异地迁移 | 多台电脑、移动终端与远端环境之间的低门槛安全组网、共享访问与位置交接 | 单机核心底座已稳固成型，且与宿主智能体跨机职责边界清晰 | **清退现行重实现**：剥离出核心底座 |

### 1.2 现行症结：跳层建设导致“外围过重、核心受阻”

核查当前生产实现可见，项目陷入“外围机制庞大复杂、充当日常基础记忆模块却摩擦重重”的根源，是**第 1 层高频连、存、拿链路仍存结构性断点，而第 3、4 层的重型状态已提前侵入底层存储与核心执行主链**：

1. **第 1 层高频连、存、拿全链路存在阻塞与额外往返。** 接入侧，本机首次连接与管理操作默认依赖 MCP 表单弹窗确认，在不支持该协议特性的客户端中若未切去本机浏览器网页批准即直接受阻；写入侧，首版单篇长文样本实测保存确认耗时 `1.64s`（含服务启动）、完整组织就绪耗时 `117s`，50 段批量导入超 `10` 分钟仍未完成（[首版沉淀实测](../delivery/first-version-delivery-definition.md#信息沉淀)）——现役默认连接路径未开启 `OWNWARD_DEFERRED_WRITE`，`Publish` 写入回执后仍在前台请求内同步执行短文本嵌入与待组织工作准备（[流式执行主链](../../internal/core/streaming.go)），且返回 `ownward_semantic_work` 待办后常由当前前台对话智能体继续领取上下文并生成结构化语义候选（[流式语义提交](../../internal/core/streaming_submit.go)），拉长交互等待并侵占前台上下文；读取侧，`ownward_search` 虽返回至多 240 字符的正文前缀或派生摘要（[流式检索](../../internal/core/streaming_search.go)），但未携带当前有效 `basis` 与完整 `qualifies` 更正定位，且协作规则规定“搜索、导航用于定位，实际使用须核验原文”（[协作规则](../../internal/productrules/rules.go)），致使简单明确的短记忆查询也必须二次调用 `ownward_read` 才能安全使用。
2. **第 3、4 层超前机制倒灌底层，形成高昂耦合成本。** 在单机核心记忆尚未理顺的情况下，代码库与同一套 SQLite 存储、锁及恢复链路中已混入四块重型上层实现：① 跨地点 TLS 系统服务托管、连接邀请审批与源端冻结退役异地迁移；② 本机多主体注册、三级权限审批队列与所有者恢复口令链；③ 内嵌五面浏览器富状态文稿编辑器与“单篇草稿 1 小时受邀协作者”授权状态机；④ 面向不停机切换的在线双副本预热与跨组合升级状态机。这些低频或远期机制在表结构、事务门禁、归档恢复与发布校验中交错耦合，制约底层存取与索引演进。

依据：[连接器写入控制](../../cmd/ownward/connector_operation.go)、[宿主连接与确认](../../cmd/ownward/host_connector.go)、`cmd/ownward/owner_decision.go`（历史提交 `c4650b2`）、`cmd/ownward/service_install.go`（历史提交 `c4650b2`）、`cmd/ownward/remote_access.go`（历史提交 `c4650b2`）、`internal/ownerview/draft_work.go`（历史提交 `c4650b2`）、`internal/assembly/upgrade.go`（历史提交 `c4650b2`）、[有界存储实现](../../internal/boundedstore/store.go)、[存储耗时与容量实测](../modules/storage/ingestion-and-derived-data.md#累计容量与启动成本评估)。

### 1.3 重整方向与拟采取的核心做法

以宏观[愿景](../vision.md)、[项目哲学](../philosophy.md)与[架构演进方向](../architecture/evolution-direction.md)作为唯一顶层指引，按“清退超前上层包袱、打穿第 1 层核心能力、立住单向正交扩展边界”三步推进：

1. **彻底清退第 3、4 层重型实现。** 从生产组合根、存储表结构、命令行/协议入口、随包插件、构建制品与验证绑定中移除跨地点远程服务托管与异地迁移交接、本机多主体分级审批与弹窗确认界面、内嵌网页工作台及文稿限时协作状态机、以及双副本在线预热升级状态机；不留禁用开关、空壳接口或兼容死代码，同时完整保留单机基础备份恢复、单写者锁、来源原件接缝与崩溃恢复能力。
2. **强化核心护城河，根治第 1 层接入、存取与安全控制痛点：**
   - **坚守资产与派生分离，打通“简单直取 + 复杂主动探索”：** 保持**长期信息资产与可重建派生世代严格分离**（原文、显式场景条件、明确更正关系与来源原件作为权威资产独立持久化；词法倒排、由随包可替换本地向量能力［现役 `ownward.exe` 与 `llama-server.exe` 完整进程树工作集峰值约 `198 MiB`，受 `270 MiB` 门禁约束］计算的向量表示及多维语义关系图归入可清空重建的派生层）；优化**智能体检索与主动探索链路**——以单步检索、图导航与读取百毫秒级响应为设计目标（具体冷热条件、输入规模、分位与工具轮次边界于第三节界定），对短小明确且有效的命中支持单轮交付可用正文、当前 `basis` 与有效更正提示（免除无谓二读），对跨时期、多跳关联或长文局部求证的复杂问题，保留混合检索、多维关系导航与局部证据读取原语（自动穿透携带 `qualifies` 更正定位，配合跨轮零模型开销 `basis` 变化核对与协作规则），由智能体按证据缺口自主多步探索。
   - **兼顾本机低摩擦读写与不可逆操作控制边界，解耦前台落盘与后台语义建图：** 遵循“读写信息不隐含管理权”与“用户保留重要边界决定权”，本机常规读写、检索探索与语义组织工作采用免注册低摩擦接入，让知行及主流 MCP / CLI 宿主无需本机多主体建档弹窗即可顺畅存取；不可逆的整项资产遗忘仍严格校验用户明确意愿、目标资产与修订版本、防重放回执，并保持“前台立即停止使用、后台清理受控原文与派生副本”两阶段屏障（跨宿主轻量确认机制于第三节设计）。写入侧将“权威资产 + 确定性词法索引”前台事务落盘（以几十毫秒级即刻返回并支持词法命中为设计目标）与耗时的向量计算、大模型语义关系抽取彻底解耦，后者统一转入后台异步或按需机制完成。
3. **重塑“纯内核 + 正交外层”单向架构，同步收敛上位文档体系。** 将最内层收敛为对网络拓扑、多主体审批队列和图形编辑器无知的纯粹记忆内核（`Core Memory Engine`），外层当前仅挂载轻薄的本地 MCP、CLI 及宿主协作适配层；未来第 2～4 层扩展一律作为外层独立模块单向调用内核公开契约，不再反向侵入存储与执行核心。代码重整后，同步修订或归档[产品需求](../product/requirements.md)、[第一版交付定义](../delivery/first-version-delivery-definition.md)、[现行架构概述](../architecture/overview.md)、[架构与工程待办](../workbench/engineering-backlog.md)及根 [README](../../README.md)，使全仓文档与第 1 层产品定位及真实实现一致。

依据：[更正定位读取](../../internal/core/streaming_read.go)、[来源依据变化核对](../../internal/core/streaming_check.go)、[遗忘提交与清理屏障](../../internal/boundedstore/forget.go)、[宿主信息使用组件](../../integrations/python/ownward_information_use.py)。

---

## 二、全仓存留清盘与边界裁决

### 2.1 审查标准

> **全仓存留清盘审查标准（定稿）**
>
> 1. **全仓代码、存储与跨语言/打包/评测面无遗漏盘清。** 覆盖全部生产与辅助入口（`cmd/*`）、内部包（`internal/*`）、SQLite 表/触发器/日志锁与本机配置缓存路径、MCP 工具与 CLI 子命令契约，并完整追踪跨出 Go 目录的 Python 宿主组件（`integrations/*`）、随包插件与 hooks（`internal/codexplugin/plugins/*`）、组合与内核封存清单（`manifests/*`）、发布组包（`internal/releasebundle`）、CI 工作流（`.github/workflows/*`）、验收套件绑定（`benchmarks/*`）及现行文档（`docs/*`、`README.md`）与知行调用衔接面。按真实装配与构建链路核实职责，不凭目录名或引用计数为零草率判闭环。
> 2. **按用户能力与状态职责精准裁决，守住核心护城河与安全控制边界。** 以第一节四层定位及[愿景](../vision.md)、[项目哲学](../philosophy.md)、[架构演进方向](../architecture/evolution-direction.md)为准绳，对各能力与状态明确给出**保留强化 / 简化重整 / 彻底清退**裁决：① 完整保留长期资产与可重建派生分离、本地可替换向量与多维语义关系图、主动探索原语（混合检索、图导航、局部证据读取、`qualifies` 更正穿透、`basis` 变化核对与协作规则）及第 2 层来源原件（`asset_originals`）最小扩展接缝；② 单独厘清访问与控制职责——区分本机低摩擦常规读写、不可逆遗忘的授权表达与目标/修订校验、防越权/防重放回执、以及前台立即停用与后台异步清除两阶段屏障，清退多主体注册队列与弹窗审批界面时不得连带抹除遗忘控制边界（具体轻量机制留交第三节设计，不预设恢复旧审批体系）；③ 凡属跨地点远程托管与异地迁移交接、内嵌网页工作台与草稿限时协作、多主体审批队列及双副本在线预热升级状态机的实现与专属状态一律彻底清退，不留禁用开关、空壳接口或半截死表。
> 3. **拆透混合模块、共享表、存取四时点与存量状态去向，严守清盘与设计分界。** 每项裁决均须绑定当前基线（`develop@e8b5af3`）的一手源码、表定义或配置依据。对存取主链，分别核清现行实现中**保存回执返回、词法可命中、向量与关系组织就绪、简单查询单轮取得含版本依据与有效更正的可用内容**四个时点的真实行为与止步位置；对混合职责模块与共享表（如同时含草稿与来源原件的 `owner_schema.go`、共用于普通备份与异地交接的归档路径、同时检查基础材料与升级副本的遗忘收尾、含主体字段的操作回执与事件记录等），逐项写明消费者、保留义务与去向、上下游切点，并给出**“上层清退后，首启/存量库兼容或迁移边界、普通备份与恢复、单写者锁、修订与幂等回执、未完成遗忘、组织待办仍独立完整成立”的正反核对判据**；对清退所涉既有数据状态（草稿、来源原件、主体登记、未完结恢复或升级日志）明确处置边界（验证仅用隔离夹具，严禁触碰真实库）。严格区分本节核实的现状事实/存留边界与第三节待设计的具体新方案。
> 4. **按能力与状态层次收敛成文，精炼自足。** 围绕“核心资产、控制屏障与派生检索内核 → 接入、组织与单机生命周期编排 → 第 3/4 层清退闭包与混合切点 → 构建、插件、CI、验收绑定与文档收敛面”组织正文，不按文件字母序罗列流水账；读者仅凭本节即可零歧义掌握全仓存留全貌、混合切口与数据去向边界。
>
> 以上四项须同时满足，共同构成全仓存留清盘的优秀通过标准；经双方独立审查确认后固定，后续执行不得放宽。

### 2.2 清盘与裁决正文（定稿）

#### 清盘总览与全仓可复核分母

以下清盘基于 `develop@e8b5af3` 生产源码、静态 DDL、封存组合定义、验收支撑脚本及同机知行（`E:/Dev/longxia/zhixing`）MCP 客户端源码双向核查得出。全仓存量分母与三类裁决归口如下：

| 盘点维度 | `develop@e8b5af3` 精确分母 | 保留强化 / 简化重整范围 | 彻底清退 / 历史封存范围 |
| :--- | :--- | :--- | :--- |
| **可执行入口（`cmd/*`）** | **7** 个命令目录 | **7 个入口目录均保留或简化对齐**：`ownward`（剥离桌面/远程/多主体/在线升级子命令）、`ownward-bundle`、`ownward-composition`、`ownward-release`、`ownward-production-storage`、`ownward-frontier`、`ownward-kernel-version` | 无整目录删除的 `cmd/*`，但 `cmd/ownward` 下 `service_*`、`remote_*`、`desktop_*`、`owner_*`、`draft_work*`、`upgrade*` 子命令文件清退 |
| **内部包（`internal/*`）** | **30** 个顶层目录（其中 `internal/informationuse` 无跟踪文件；`internal/adapter` 下含 4 个适配子包） | **27 个顶层目录保留或简化重整**：`domain`、`boundedstore`、`retrieval`、`derived`、`semantics`、`semanticstream`、`embedding`、`core`、`productrules`、`resourcebudget`、`streamjson`、`contract`、`informationcontrol`、`organization`、`hostmaterials`、`config`、`assembly`、`composition`、`adapter`（仅保留子包 `mcpserver`）、`rpcstream`、`codexplugin`、`releasebundle`、`performance`、`systemmetrics`、`candidate`、`kernelcatalog`、`kernelv2candidate` | **清退 3 个顶层目录 + 3 个 `adapter/*` 子包**：`internal/desktop`、`internal/ownerview`、`internal/informationuse`（空目录），以及 `internal/adapter/{remote,ownerwindow,localowner}` |
| **`boundedstore` 非测试 SQLite DDL** | **66** 张非 `TEMP` 表、**12** 张 `TEMP` 表、**1** 个视图（`live_assets`）、**17** 个触发器 | **保留 51 张非 `TEMP` 表 + 11 张 `TEMP` 表 + 1 个视图 + 17 个触发器**：<br>① 生产主库权威/控制/副本屏障 **16** 张表 + `live_assets` 视图；<br>② 生产主库派生/组织/回收/单库重建 **30** 张表 + **17** 个触发器；<br>③ 词法重建独立工作库（`stores/<id>/lexical-rebuild-*`）**4** 张表；<br>④ 容量门禁播种暂存（`seed_production.go`）**1** 张表；<br>⑤ 查询/评分/向量重排 **11** 张 `TEMP` 表 | **清退 15 张非 `TEMP` 表 + 1 张 `TEMP` 表**：<br>① 第 3 层草稿与活动时间线 **9** 张（`owner_draft*` 5 张、`owner_event*` / `owner_operation_times` 4 张）及 `TEMP` 表 `owner_find_terms`；<br>② 第 3 层多主体与旧平文件控制 **3** 张（`access_principals`、`authority_items` 多主体/交接队列、`control_records`；注：遗忘操作状态职责并入核心控制/遗忘账本）；<br>③ 第 4 层双副本在线升级与预计算 **3** 张（`upgrade_sessions`、`upgrade_progress`、`precomputed_vectors`） |
| **仓内文档（`docs/**/*.md`）** | 基线跟踪 **102** 篇（另含根 `README.md`、`AGENTS.md` 及本任务新增文档 1 篇） | **4 篇**顶层指引与起点原样保留（`vision.md`、`philosophy.md`、`architecture/evolution-direction.md`、`origin/user-requirements-original.md`）；**26 篇**现行入口/架构/产品/交付/模块文档按第 1 层收敛改写或归并；**25 篇**工程与工作台规范保留并同步清理失效命令引用 | 在上述 26 篇中，第 3/4 层专属文档（`product/cross-location-access.md`、`modules/access/README.md`）移出现行基线并入 `product/future-capabilities.md`；其余 **47 篇**历史与研究资料（`tasks` 基线 22 篇、`research` 16 篇［含 `architecture-direction-foundations.md`］、`incidents` 7 篇、`records` 2 篇）原样保留，不充当现行产品契约（`tasks/owner-window.md` 增补顶部归档说明指向本任务） |

---

#### 1. 核心资产、控制屏障与派生检索内核（保留强化 + 存取四时点现状核实）

##### 1.1 保留强化的内核包与 SQLite 精确映射

| 内核域 | 现行代码包与关键实现 | 保留的 SQLite 对象与职责边界（合计 51 非 `TEMP` 表 + 11 `TEMP` 表 + 1 视图 + 17 触发器） | 裁决与边界要求 |
| :--- | :--- | :--- | :--- |
| **生产主库：权威资产、控制身份与删除/副本屏障（16 表 + 1 视图）** | `internal/domain`、`internal/boundedstore`（`store.go`、`deployment.go`、`compat.go`、`assets.go`、`payload.go`、`range_reader.go`、`links.go`、`invalidation.go`、`backup.go`、`forget.go`、`control_authority.go` 及原位于 `owner_publish.go` / `owner_forget.go` 的原件段） | 部署与兼容：`store_meta`、`store_compat`、`storage_migration`（激活存储身份对账）；控制头：`authority_header`（单库体系与组合控制头）、`access_header`（保留 `system`、`revision`、`deletion_epoch`、`stopping`，剥离 `frozen/retired`）；权威资产：`payloads`、`content_chunks`（`64 KiB` 分块）、`assets`、`asset_originals`（第 2 层来源原件接缝）、`explicit_links`（含 `qualifies` 与 rune 区间）、`source_epochs`、`operation_receipts`、`reclaim_jobs`；遗忘与快照屏障：`forget_operations`、`forget_targets`、`controlled_copies`（追踪 `ExportArchive` 私有临时快照，物理删净前阻断遗忘提前结案）+ 视图 `live_assets`（另含写路径辅助 `TEMP` 表 `work_keys`） | **保留强化**：剥离对 `owner_events` 与 `access_principals` 的依赖；将 `asset_originals` 表定义、`OriginalRevision`/`OpenOriginal` 流式读取、`AssetWrite.KeepOriginal` 事务写入接缝及遗忘擦除正式收归核心资产层；保留 `controlled_copies` 承接普通备份临时副本追踪与遗忘完成屏障。 |
| **生产主库：可重建派生、异步组织与维护重建（30 表 + 17 触发器 + 10 `TEMP` 表）** | `internal/retrieval`、`internal/derived`、`internal/semantics`、`internal/semanticstream`、`internal/embedding`、`internal/boundedstore`（`lexical*.go`、`vectors.go`、`maintenance_vectors.go`、`graph*.go`、`navigation.go`、`organization*.go`、`semantic_work.go`、`effective_contexts.go`、`context_filter.go`、`name_source.go`、`query.go`、`text_scorer.go`、`summary.go`、`compact_encoding.go`、`rebuild.go`） | 词法（5）：`lexical_documents`、`lexical_payload_ids`、`postings`、`lexical_contexts`、`lexical_stats`；分代与组织（10）：`generations`、`derived_state`、`organizations`、`organization_headers`、`organization_chunks`、`dependencies`、`organization_contexts`、`organization_heads`、`semantic_jobs`、`organization_execution`；向量（5）：`vectors`、`vector_delta`、`vector_blocks`、`vector_members`、`vector_filter_pages`；关系图与游标（5）：`graph_links`、`graph_explicit`、`graph_units`、`graph_names`、`navigation_cursors`；暂存回收与重建（5）：`staging_owners`、`reclaim_estimates`、`invalidation_jobs`、`derived_reclaim`、`rebuild_state` + `maintenance_schema.go` 全部 **17** 个计数/保护触发器 + **10** 张查询/评分/向量重排 `TEMP` 表（`query_terms`、`query_scores`、`evidence_choices`、`name_seen`、`source_names`、`source_name_scores`、`summary_clues`、`text_seen`、`text_terms`、`vector_order_v7`） | **保留强化**：保持 `16 KiB` 页、增量 `auto_vacuum`、紧凑整型组织号与两级向量筛选页不变；清退仅供双副本在线升级预计算/追平消费、无核心单库业务消费者的 `precomputed_vectors`（`upgrade_ops.go`、`assembly/upgrade.go:1893`）；清理 `navigation_cursors` 与 `organization_execution` 对 `access_principals` 的外联校验。 |
| **独立工作库与压测播种暂存（4 + 1 表）** | `internal/boundedstore/lexical_rebuild.go`、`internal/boundedstore/seed_production.go` | ① 词法重建独立工作库 `s.directory/lexical-rebuild-*`（部署目录下为 `stores/<id>/lexical-rebuild-*`，见 `lexical_rebuild.go:236-239`，共 **4** 表：`expected_payloads`、`verified_assets`、`pid_accum`、`doc_terms`）：先在主库 `staging_owners(kind='lexical_workspace', epoch=run_epoch)` 登记并受限于 `live_assets` 载荷；遇 `CommitForget` 时，屏障前（`epoch < curRunEpoch`）会话经 `evictLexicalSessionsBeforeEpoch` 协作让出，遗忘仅等待屏障前登记、`derived_reclaim(kind='lexical_workspace')` 及磁盘未清理工作库清净，允许屏障后新建且不含已遗忘材料的干净会话继续运行（`forget.go:234-278`）；<br>② 生产容量门禁播种暂存表（**1** 表：`seed_postings_stage`）：仅在 `SeedProductionItems` 构造 `20,000` 条基准库期间创建并销毁 | **原样保留职责**：词法工作库在 `stores/<id>/` 下的登记、屏障前驱逐与清理核对及屏障后干净会话豁免规则必须完整保留，既防漏删旧词项，也不让无关新重建拖住遗忘收口。 |
| **流式执行、主动探索与防误导原语** | `internal/core`（`streaming*.go`、`types.go`）、`internal/productrules/rules.go`、`internal/resourcebudget`、`internal/streamjson`、`internal/contract` | 不另建表；基于 `Store` 提供 `create`、`create_batch`、`update`、`search`、`navigate`、`evidence_search`、`evidence_read`、`read`、`check`、`status`、`semantic_work`、`semantic_submit(_batch)`、`rules`、`Maintain/Rebuild` | **保留强化**：守住 `20 MiB` 共享内存预算与磁盘溢出（`scratch`）机制；解除前台写入对短文本嵌入和语义工作准备的默认同步等待，并在第 3 节设计短小明确命中的单轮可核验交付契约。 |

##### 1.2 现行存取链路四个关键时点的源码实证与指标归属

核查 `cmd/ownward/connector_operation.go`、`internal/core/streaming*.go`、`internal/boundedstore/assets.go`、`internal/productrules/rules.go` 与 `benchmarks/acceptance/suite/adapters/product_resource/verify.py`，现行实现的真实行为与各指标来源严格区分如下：

1. **时点一：调用方拿到保存回执（`ownward_create` / `ownward_create_batch` / `ownward_update`）。**
   - **源码事实：** `Store.Publish`（`internal/boundedstore/assets.go:30-204`，基线提交 `e8b5af3`）在单写事务内完成分块正文发布、`assets` 与 `explicit_links` 更新、`source_epochs` 递增、`semantic_jobs` 登记及 `operation_receipts` 落盘；但事务提交后，`ExecuteStream`（`internal/core/streaming.go:204-228`，基线提交 `e8b5af3`）在默认未开启 `OWNWARD_DEFERRED_WRITE=1`（`cmd/ownward/connector_operation.go:19-21`，基线提交 `e8b5af3`）且调用方未显式传 `organization_mode: "deferred-v1"` 时，**仍阻塞在当前工具请求内同步执行 `prepareStoredWork`**（对 `<= 320` UTF-8 字节短文本调用 `llama-server` 计算向量，并为新增资产扫描词法/向量候选组装 `SemanticWork` 快照），跑完后才返回 `MutationResult`。注：既有文档引用的约 `264 ms/份` 来自 `product_resource/verify.py`（第 `326–343` 行）热态批量 `ownward_create_batch` 总耗时除以文档数的均值，约 `1.6 s` 为独立冷启动场景指标，二者分属不同测量口径，不直接相加充当单条写入耗时。
2. **时点二：确定性词法检索可命中。**
   - **源码事实：** `Store.Publish` 先在发布写事务前调用 `prepareLexical`（`internal/boundedstore/assets.go:44-48`，基线提交 `e8b5af3`）预建载荷词法倒排，再在发布写事务内原子提交资产载荷指针（`assets.payload`）与 `lexical_stats`。因此**一旦发布事务提交，新资产即刻进入 `LexicalSource` 词法候选集**，在相关性与有界分页限额内可被 `ownward_search` 主结果及 `pending_organization` 待组织分页返回（`internal/core/streaming_search.go:104-148`，基线提交 `e8b5af3`）。普通备份 `ExportArchive`（`internal/boundedstore/archive_assets.go:20-49`，基线提交 `e8b5af3`）同样保留确定性词法表，恢复后无需等待模型即可立即执行词法检索。
3. **时点三：向量表示与语义组织状态推进（须区分“有向量”“语义状态”与“外部模型执行负担”）。**
   - **源码事实：** 正文 `<= 320` 字节的资产可在无语义分析时生成原始短文本向量；正文 `> 320` 字节的向量及全部资产的摘要、推断场景、证据单元与跨资产关系图，须经 `ownward_semantic_work` 领取与 `ownward_semantic_submit(_batch)` 提交。且提交并非一概变为 `ready`（`internal/core/streaming_submit.go:180-204`，基线提交 `e8b5af3`）：① 仅当提交状态为 `complete` 且成功生成聚合向量（`len(record.Embedding) > 0`）时 `status = "ready"`；② 若提交声明不确定（`SubmissionUncertain`），即使已有向量也记为 `status = "uncertain"`；③ 若向量服务未就绪或嵌入失败导致 `len(record.Embedding) == 0`，即使语义回执已验收，状态仍停留在 `status = "pending"`（附 `"向量仍待生成"` 或具体错误）。默认连接器在 `OWNWARD_ORGANIZATION_PROFILE` 为空时不装配后台执行器，待办回落给前台对话智能体；现役唯一后台执行器实现强耦合本机 Codex `app-server` 协议与 Windows 作业对象（[organization_windows.go](../../internal/codexplugin/organization_windows.go)）。
4. **时点四：宿主智能体拿到“正文、修订依据与更正链齐备”的可直接使用内容。**
   - **源码事实与止步点：** 索引就绪不等于检索结果可直接作为最终事实使用。现行 `ownward_search`（`internal/core/streaming_search.go:18-43`，基线提交 `e8b5af3`）主结果 `results[]` 每条命中仅返回 `id`、`kind`、至多 240 字符的截断前缀或模型摘要、`contexts`、`score`、`signals`、不含片段正文的局部 `evidence` 引用及至多 2 条图关系摘要——**主结果项不携带资产 `revision`（仅 `pending_organization.assets[]` 附带 `revision`，见第 `345` 行）、不计算 `basis` 指纹，也不执行 `VisitQualifiers` 返回 `clarifications` 更正链（后者仅在 `ownward_read` 与 `ownward_evidence_read` 中计算，见 `internal/core/streaming_read.go:174-289`，基线提交 `e8b5af3`）**；加之 `internal/productrules/rules.go:13`（基线提交 `e8b5af3`）规定“搜索、导航用于定位，实际使用须核验原文”，致使短小明确且无歧义的命中也必须再发一轮 `ownward_read` 才能合规使用。

---

#### 2. 接入、权限控制、语义组织编排与单机生命周期（简化重整）

1. **本机接入与知行（`Zhixing`）宿主契约衔接面（简化重整）：**
   - **源码事实：** `ownward mcp`（`cmd/ownward/shared_mcp.go:80-145`，基线提交 `e8b5af3`）复用同数据目录本机回环 `mcp-http` 守护服务的单写者与常驻 `llama-server` 架构合理有效；但 `hostConnector.call`（`cmd/ownward/host_connector.go:98-263`，基线提交 `e8b5af3`）首次调用非 `ownward_rules` 工具时强制经 `awaitOwnerDecision`（`cmd/ownward/owner_decision.go:14-55`，历史提交 `c4650b2`）发起 MCP `session.Elicit` 弹窗，CLI 子命令在未跑 `ownward setup` 写 `localowner.Vault` 时也直接拒绝（`cmd/ownward/main.go:213-221`，基线提交 `e8b5af3`）。双向核查同机知行生产源码（`E:/Dev/longxia/zhixing/packages/mcp/src/{connect,mapping,result}.ts`）确认四项硬事实：① `connect.ts:66-76` 以 `capabilities: {}` 建链且忽略 `InitializeResult.instructions`，无 Elicitation 支持导致首次调用立即因 `awaiting_approval` 报错终止；② `mapping.ts:18-20,60` 将每个工具 `description` 截断在 **`2,048` 字符**以内，并将工具结果上限设为 `100,000` 字符；③ `mapping.ts:54-80` 依据 `annotations.readOnlyHint === true` 将工具归为 `query`（经分类器自动 `observe` 放行且允许并发），凡未标或标 `false` 的写入/删除工具均归为 `external-service: invoke`，**仍受知行自身 `SecurityPipeline` 宿主侧写入确认策略管辖**（清退 `Ownward` 内部注册弹窗只消除 `Ownward` 自身建档阻塞，不绕过也不会消除宿主自身的写入确认管线）；④ `result.ts:18-38` 仅拼接 `type === "text"` 文本块（非文本块降级省略）。
   - **重整边界：** 保留回环单服务守护、`ownward mcp` stdio 连接器、直接 CLI 与 `rpcstream` 流式转发；清退本机多主体建档、`localowner.Vault` 凭据链与 MCP Elicitation 依赖，使同 OS 用户下连接免 `setup` 可达；全部 MCP 工具严格按真实副作用标注 `readOnlyHint`、控制单工具描述 `<= 2,048` 字符并输出标准 `text` 文本块（工具描述与 `ownward_rules` 的具体协同组织方式于第 3 节比较选定）。
   - **宿主衔接正反判据：** **正例**——知行标准 `capabilities: {}` 客户端零弹窗直接连通，只读工具（`readOnlyHint: true`）按 `query` 自动放行并在 `text` 结果块中向宿主完整呈现可用正文、修订、`basis` 与 `clarifications`；**反例**——任何会改写或遗忘资产的工具绝不伪标 `readOnlyHint: true` 逃避宿主写入确认，未满足明确遗忘确认条件的调用无法删除资产。
2. **不可逆遗忘与控制状态边界（简化重整，严守“读写不隐含管理权”）：**
   - **源码事实：** 现役获准遗忘经 `ControlAuthority.CompareAndSwapControl`（`internal/boundedstore/control_authority.go:548-619`，基线提交 `e8b5af3`）在控制写事务内执行 `publishAuthorizedForget`（原子暂存并提交 `forget_operations / forget_targets`，存储行进入 `state='cleaning'`，递增 `deletion_epoch / asset_epoch / run_epoch / operation_generation`）、将控制操作记录持久化至 `authority_items(kind='operations')`（公共操作状态为 `stopping`）并置 `access_header.stopping=1`，提交后立即调用 `evictLexicalSessionsBeforeEpoch` 通知屏障前词法重建工作库协作让出并唤醒维护协程；待存储行收敛为 `complete` 后，`informationcontrol`（`internal/informationcontrol/forget.go:147`，基线提交 `e8b5af3`）将同一操作标识下的公共操作回执更新为 `completed`，调用方凭原操作标识可贯穿查询 `stopping → cleaning → completed`。同时，`operation_receipts` 当前按 `(system, principal, id)` 主键去重并拒绝同键异参（`internal/boundedstore/assets.go:231-249`，基线提交 `e8b5af3`）。
   - **重整边界：** 清退多主体注册表（`access_principals`）、`authority_items(kind='principals' | 'cancelled')` 与多主体待批队列；**完整保留单库权威控制头（`authority_header` / 精简 `access_header`）、原操作标识贯穿存储行（`staging → cleaning → complete`）与公共操作回执（`stopping → cleaning → completed`）的幂等状态接续、两阶段删除屏障、屏障前词法工作库驱逐（`evictLexicalSessionsBeforeEpoch`）及目标相关受控材料清净校验**。历史库中不同旧 `principal` 已写入的 `operation_receipts` 记录不得就地粗暴改写合并同一 `principal` 列以免同 `id` 静默串单或误报冲突（本机统一权威域下操作回执键命名空间/世代衔接与跨宿主轻量遗忘确认契约于第 3 节比较确定）。
3. **语义组织编排与宿主侧信息使用组件（简化重整）：**
   - **源码事实与重整边界：** 清除连接器远程组织路由分支（`remoteOrganizationCall` / `refreshOrganizationRoute`）；将前台落盘与语义/长文向量准备解耦收归默认主路径（告别依赖 `OWNWARD_DEFERRED_WRITE` 环境变量的双轨分支）；保留通用 `contract.OrganizationExecutor` 端口、有界 `ownward_semantic_work / submit(_batch)`、带租约待办队列（`semantic_jobs / organization_execution`）、零模型 `basis` 核对（`ownward_check`）及可选本地宿主辅助层（`integrations/python/ownward_information_use.py`、`internal/hostmaterials`），具体异步/按需调度与工具面收敛于第 3 节设计。
4. **单机默认目录发现、备份恢复与单库重建生命周期（简化重整）：**
   - **源码事实：** `config.Load`（`internal/config/config.go:17-57`，基线提交 `e8b5af3`）当前按 `--data-dir` > `OWNWARD_DATA_DIR` > `desktop.StatePath()` 返回的 **`desktop.json`**（位于 `~/.ownward/desktop.json` 或 `%APPDATA%/Ownward/desktop.json`，含已绑定 `Binding.{System, Data}`，见 `internal/desktop/state.go:41-87`，历史提交 `c4650b2`）> 旧默认 `%APPDATA%/Ownward/{storage.json, authority/control.json}` > `AccountRoot()/Library`（Windows 下为 `~/.ownward/Library`，规避包虚拟化目录）解析数据位置。
   - **重整边界：** 清退 `internal/desktop` 的桌面快捷方式、窗口状态与安装器写入逻辑，但 **`config.Load` 必须完整保留对既有 `desktop.json` 中 `Binding.Data`、旧默认目录与 `AccountRoot()/Library` 的只读发现兼容**，绝不能因移除桌面模块而把已绑定用户静默导向空白新库；保留只读 `DataContract` 预检、`assets/.ownward.lock` 单写者锁、`storage.json ↔ assets/manifest.json ↔ storage_migration(activated=1)` 三重活动身份对账、含确定性词法的普通资产备份恢复（`backup / restore`）以及清空/重算全部派生的单库重建（`maintain / rebuild`）。

---

#### 3. 第 3、4 层彻底清退闭包、混合切点与存量状态处置边界

##### 3.1 四块彻底清退清单

| 清退域 | 清退的 CLI / MCP / HTTP 入口 | 清退的代码文件与目录 | 清退的 SQLite 对象与磁盘运行态 |
| :--- | :--- | :--- | :--- |
| **① 跨地点远程服务托管与异地迁移（第 4 层）** | CLI：`service-install`、`service-invite`、`service-approve`、`service-recover`、`service-run`、`connect`、`codex-configure --connection`；MCP：`ownward_connect`、`ownward_migrate`；HTTP：`/remote/*` | `cmd/ownward/service_*.go`（7 个文件及测试）、`cmd/ownward/remote_*.go`（3 个文件及测试）、`internal/adapter/remote/`、`internal/assembly/handoff.go`（及测试）、`internal/boundedstore/deployment_retired.go`、`internal/contract/remote_access.go`、`internal/informationcontrol/remote_access.go`（及测试） | 表/字段：`access_header.{frozen,retired}`、`ControlState.Access`（`Handoff`）、`authority_items(kind='cancelled')`；归档与交接实现：`ExportDeploymentArchive`、`RestoreArchive(..., preserveConnection=true)`、`ActivateDeploymentHandoff`、`AssessHandoffCompatibility`；托管服务根与连接运行态：机器保险库 `protected/`（`installation/{settings,identity,receiver}`）及 `protected/service-upgrade.json`、`runtime/service-probing.flag`、`transfers/<id>`、`%APPDATA%/Ownward/codex-connection.json`、系统服务注册项（只读预检按 `3.3` 区分托管根安装状态与合法启动壳 `runtime/service.lock`）。 |
| **② 内嵌五面网页工作台与草稿限时受邀协作（第 3 层）** | CLI：无参桌面模式、`install`、`owner-window`、`draft-work`；MCP：`ownward_draft_work`；HTTP：浏览器静态面与 `/__ownward/control/draft-work` | `cmd/ownward/desktop_*.go`、`cmd/ownward/owner_window.go`、`cmd/ownward/draft_work.go`（及测试）、`internal/desktop/`、`internal/ownerview/`、`internal/adapter/ownerwindow/`（含 `static/*` 前端及 `*_test.mjs`）、`internal/adapter/mcpserver/owner_work.go`、`internal/informationcontrol/owner_view.go`、`internal/contract/owner_view.go`、`internal/contract/owner_work.go`（草稿与活动部分）、`internal/boundedstore/owner_{view,work,collaboration,upload,source,access_history,events}.go` 及 `owner_publish.go` 草稿发布段 | SQLite 表：5 张 `owner_draft*`、4 张 `owner_event*` / `owner_operation_times`、`TEMP` 表 `owner_find_terms`；元数据键：`owner_event_floor`、`owner_work_epoch`、`owner_history_seeded`、`store_compat.owner_work_schema`；桌面产物：开始菜单/桌面快捷方式、`window.json`（保留 `config` 对既有 `desktop.json` `Binding.Data` 的只读解析）。 |
| **③ 本机多主体三级注册队列与弹窗确认链（第 3 层）** | CLI：`setup`、`recover-owner`；MCP：`ownward_connections`、`ownward_manage`（多主体权限分支）、`ownward_management_status`；HTTP：`/__ownward/control/{enroll,reissue,decide,recover,self}` | `cmd/ownward/owner_decision.go`（及测试）、`internal/adapter/localowner/`、`internal/adapter/mcpserver/{management,streaming_management}.go`、`internal/informationcontrol/management.go` | SQLite 表：`access_principals`、`authority_items(kind='principals')`、`control_records`；本机凭据箱：`localowner` OS DPAPI/权限目录（`.ownward/connections`、`owner-recovery`）。 |
| **④ 双副本在线预热与跨组合升级状态机（第 4 层）** | CLI：`upgrade`、`mcp-http --probe-gate`；HTTP：`/__ownward/control/{admit,inspect,upgrade/*}` | `cmd/ownward/upgrade.go`（及测试）、`internal/assembly/upgrade.go`、`internal/boundedstore/{upgrade_journal,upgrade_ops}.go`（及测试） | SQLite 表：`upgrade_sessions`、`upgrade_progress`、`precomputed_vectors`；切换运行态：`upgrade.json`、`upgrading-v1`、`runtime/handover.json`（本机程序/服务切换日志）、`runtime/mcp-service.probing.json`；内存门禁：`DeferForgetCompletion`、`DeferProbingMutations`、`OpenForVerification`（只读预检仍识别未完结切换日志并安全拒开）。 |

> 另：无跟踪文件的空目录 `internal/informationuse/` 随本次整理一并清理。

##### 3.2 五大混合模块与共享表的精细切分及正反闭环核对

| 混合对象 | 清退部分 | 保留部分与持久数据去向 | 上下游代码切点 | 上层清退后基础能力正反核对判据 |
| :--- | :--- | :--- | :--- | :--- |
| **1. `owner_schema.go` / `owner_publish.go` / `owner_forget.go` / `assets.go`** | 5 张 `owner_draft*` 表、4 张 `owner_event*` / `owner_operation_times` 表、`PublishOwnerDraft`、`OwnerPublication`、`expireOwnerHistory` 及草稿遗忘分支 | **`asset_originals` 表及索引 `original_payload`**、`OriginalRevision` / `OpenOriginal` 流式读取、`assets.go` 中 `AssetWrite.KeepOriginal` 事务写入接缝、`reclaimPayload` 对 `asset_originals` 的引用保护、以及遗忘清理对 `asset_originals` 与原件分块的擦除，迁入核心资产存储。区分两类场景：① 既有库/备份中已留存原件 100% 保留可读可擦除；② 草稿发布清退且第 2 层批量摄入暂缓期间，存储层保留 `KeepOriginal` 写入接缝（外部更新工具是否暴露原件保留选项或仅留作第 2 层摄入接缝于第 3 节确定） | 上游：`core/streaming_read.go:29`（`include_original`）、存储层 `AssetWrite.KeepOriginal`；下游：`assets.go:138-145,180`、`forget.go:206`、`maintenance.go:97,246` | **正例：** 含来源原件的资产（既有夹具或经核心 `KeepOriginal` 接缝写入）更新正文后，`ownward_read(include_original=true)` 准确流式读回原件且 `reclaimPayload` 不误删原件分块；遗忘该资产后，`asset_originals` 行与原件分块彻底物理擦除。<br>**反例：** 新建库 `sqlite_master` 中不存在任何 `owner_draft*` 或 `owner_event*` 表。 |
| **2. `deployment_archive.go` / `backup.go` / `archive_assets.go`** | 携带向量/关系与冻结状态的异地交接包 `ExportDeploymentArchive`（`derived=true`）、`RestoreArchive(..., preserveConnection=true)`、`ActivateDeploymentHandoff`、`exportArchive` 对 `owner_work_epoch` 的校验（`deployment_archive.go:123`）以及仅供在线升级消费的 `precomputed_vectors` | **普通备份恢复与临时副本屏障保留并补齐草稿预检**：① `ExportArchive` 调 `Snapshot` 在 `controlled_copies` 记账并生成 `snapshots/<id>.sqlite`，经 `stripArchiveDerived` 剥离向量、语义组织与关系图（置 `derived_state_mode='empty'` 并重入队 `semantic_jobs='restored'`），**同时保留确定性词法表**，物理删除临时快照成功后 `releaseTemporaryCopy` 才销除 `controlled_copies`；② `RestoreArchive` 在现役摘要、完整性与活动存储 ID 校验基础上，**本次重整新增未发布草稿（`owner_drafts > 0`）预检拒绝分支**（现役基线 `deployment_archive.go:205-238` 尚无此分支），经 `restore.json` 幂等落盘；③ 另由独立 `Maintain/Rebuild` 承担“清空全部派生（含 `stores/<id>/lexical-rebuild-*` 工作库）后全量重建” | 上游：`cmd/ownward/main.go`（`backup` / `restore` / `maintain`）；下游：`backup.go:47-239`、`archive_assets.go:20-49`、`forget.go:205`、`rebuild.go` | **正例：** ① `ownward backup` 归档恢复至空白目录（含中断同包重试）后，资产、显式关系、`asset_originals` 完整无损，**立即可执行确定性词法检索**，且 `semantic_jobs` 处于待组织状态；② 对照执行全量 `rebuild` 时，词法（经 `stores/<id>/lexical-rebuild-*`）与本地向量从权威资产完整重算。<br>**反例：** 备份导出中途强杀或 `snapshots/<id>.sqlite` 被占用未删净时，`controlled_copies` 保留记录，正在进行的 `forget` 绝不提前报完成；含 `owner_drafts > 0` 的旧备份在暂存校验期即拒绝覆盖目标目录。 |
| **3. `control_authority.go` / `forget.go` / `lexical_rebuild.go` / `informationcontrol/forget.go`** | 多主体审批队列、`authority_items(kind='principals' \| 'cancelled')`、`revokeUpgradeSessionsTx`、`deferForget` 延迟门禁、`cleanUpgradeCopiesForForget` 及 `upgrade_sessions / precomputed_vectors` 清理分支 | **完整保留获准遗忘全链路与精确完成判据**：控制事务原子发布遗忘（`StageForget → CommitForget`，存储行置 `cleaning`，递增 `deletion_epoch / asset_epoch / run_epoch / operation_generation`，并持久化控制操作记录 `stopping`）→ `live_assets` 立即屏蔽 → 提交后触发 `evictLexicalSessionsBeforeEpoch` 驱逐屏障前（`epoch < curRunEpoch`）词法工作库并唤醒维护 → **仅当目标相关或无法证明无关的受控材料全部清净**（`assets / asset_originals / invalidation_jobs(forget=1) / reclaim_jobs / derived_reclaim` 排空、`controlled_copies` 为空、且无 `epoch < curRunEpoch` 登记或磁盘未清净的 `stores/<id>/lexical-rebuild-*` 工作库，允许屏障后新建且仅含可见资产的干净词法工作库继续打开，见 `forget.go:234-278`）并完成 `TRUNCATE` 检查点后，存储行置 `complete`、公共操作回执置 `completed`，原操作 ID 贯穿全周期 | 上游：独立遗忘控制入口与操作回执查询；下游：`live_assets`、`LexicalRebuildSession`、`cleanCopies`、WAL 截断检查点 | **正例：** 提交遗忘后 `read / search / navigate / check` 即刻不可见，屏障前词法工作库立即协作让出；**即便屏障后新启动的无关词法重建工作库仍打开运行，遗忘仍能正常收敛为存储 `complete` / 公共回执 `completed`**，凭原操作 ID 全程幂等可查。<br>**反例：** 屏障前 `stores/<id>/lexical-rebuild-*` 或 `snapshots/<id>.sqlite` 文件仍被占用未清净时，遗忘必须等待而绝不提前报完成；修订号不匹配或缺少明确遗忘确认的请求被拒绝。 |
| **4. `assets.go` / `access.go` / `control_authority.go`（操作回执与并发读门禁）** | `access_principals` 权限位表、`frozen / retired` 冻结位、`Publish` 内的 `recordOwnerEvent`（`assets.go:183`） | 整库控制头（`SystemID`、`DeletionEpoch`、`ActiveComposition`、`ActiveKernelGeneration`）、单写者串行门与 `deletion_epoch` 变更中断保护、`source_epochs` 与 `AuthorizeDelivery` 流式脏读拦截、以及 `operation_receipts` 幂等去重（保留既有库历史 `(system, principal, id)` 行不就地混写合并，新本机操作域命名空间/世代规则于第 3 节确定） | 上游：`core/streaming.go`、`assembly/bounded.go`；下游：`Store.Publish`、`lookupReceipt`、`Store.AuthorizeDelivery` | **正例：** 同一操作重试幂等返回原回执、同键异参报错；包含多个旧 `principal` 相同调用 `id` 历史回执的旧夹具库打开后不串单、不报主键冲突；流式读取期间并发更新或遗忘被 `AuthorizeDelivery` 准确拦截。<br>**反例：** 写入不再写 `owner_events`，也不依赖 `access_principals`。 |
| **5. `store.go` / `compat.go` / `assembly/compat.go`** | `verifyFirstVersionSQLiteShape` 对 `owner_drafts` 与 `upgrade_sessions` 的必填校验、`DataContract.OwnerWorkSchema`、`AssessCompatibilityForOpen` 的 `UpgradeJournal` 12 分支状态机 | 纯内核 SQLite 物理与核心表校验（`page_size=16384`、`auto_vacuum=INCREMENTAL`、核心资产/控制/派生表与 `storage_migration(id,activated=1)` 校验）、精简后 `DataContract` 兼容判定、以及派生布局或向量空间变化时的单库 `rebuild` 指引 | 上游：`assembly.Open`、`boundedstore.Open`、`InspectDeployment`；下游：`store_compat`、`store_meta`、`storage_migration` | **正例：** 不改资产与派生契约的接入/规则演进直接秒开存量库；向量空间或派生布局升级时保留权威资产通过单库 `rebuild` 切换。<br>**反例：** 未知高版本 `sqlite_format` 或结构损坏库只读预检直接拒绝，零字节改写原库。 |

##### 3.3 五类目录与存量状态的权威识别、准入与安全出路

所有状态识别与阻断分支**仅通过隔离临时目录下的真实格式夹具验证**，严禁触碰任何受保护用户目录：

| 目录 / 存量状态场景 | 权威识别来源（源码依据） | 允许动作与拒绝边界 | 可安全结束的终态与出路（具体选型留交第 3 节） |
| :--- | :--- | :--- | :--- |
| **1. 无参数首启 / 已有本机绑定库及旧备份草稿** | `config.Load` 读取的 `desktop.json`（`Binding.{System, Data}`）、旧默认 `%APPDATA%/Ownward`、`AccountRoot()/Library`；目录内 `storage.json` ↔ `assets/manifest.json(active-v1)` ↔ 库内 `storage_migration(id, activated=1)`，以及旧库或旧普通备份包内 `owner_drafts` 表 | 空白目录允许初始化纯净第 1 层新库；已绑定且 `owner_drafts` 为空的兼容存量库允许打开并 **100% 保留权威资产、`asset_originals`、`semantic_jobs` 与未完结 `forget_operations`**；**若旧库或待恢复旧普通备份包内 `owner_drafts` 行数 `> 0`，只读预检与新增的恢复预检均拒绝直接转换或恢复** | 原备份包与原库保持只读（仅做只读导出不会改变原备份包内仍有草稿的事实，不能直接拿原包重跑普通恢复）：安全终态须由原版本在隔离副本处理/发布/丢弃草稿后重新导出无草稿备份，或经第 3 节明确定义的带显式用户授权受控转换完成 |
| **2. 新库初始化中断或普通备份恢复进行中** | 根目录 `.init.json`（尚未发布 `storage.json` 的初始化意图，`deployment.go:277-319`）；根目录 `restore.json`（记录 `Archive.{Format,ID,SHA256}`，`deployment_archive.go:267-295`） | `.init.json` 未发布 `storage.json` 时持锁安全清理半成品后初始化；存在 `restore.json` 时**拒绝一切普通读写打开**，仅允许持完全相同身份与摘要的可受理备份包幂等续接 `ownward restore` | 重新运行指向同一可受理备份归档的 `ownward restore` 完成收尾，或由用户确认清空未完成的目标空目录 |
| **3. 本机程序/服务切换或双副本升级未完结** | 根目录 `upgrade.json`、`assets/manifest.json(upgrading-v1)`、`runtime/handover.json`（本机兼容组合切换日志，`upgrade_journal.go:231`）、`runtime/mcp-service.probing.json` | 只读预检（`InspectDeployment`）识别任一未完结本机切换/升级标记时，**一律拒绝读写打开，零字节修改 `stores/*` 下任一副本** | 明确报告所处未完结切换阶段与当前活动 `storage.json` 指向，由原版本完成切换/回退，或在确认唯一活动副本后导出可受理备份恢复至干净目录 |
| **4. 跨地点网络交接已冻结或已退役** | **库内** `authority_header` 中 `ControlState.Access.Handoff.Phase` 为 `"frozen"` 或 `"retired"`（`assembly/compat.go:262`）、`access_header.{frozen,retired}`，以及磁盘 `assets/manifest.json(retired-v1)`（注：现役普通恢复 `control_restore.go:65-90` 虽清除 `Handoff` 与 `frozen/retired`，但保留原 `SystemID`） | 只读预检同时核查磁盘标记与库内 `ControlState` / `access_header`，凡处于 `frozen` 或 `retired` 的旧源库**严禁重新作为活动读写库打开**，且不能仅靠换目录普通恢复绕过唯一活动权威约束 | 已退役/冻结源允许只读取证；若要将其转为可写部署，必须具备“交接目的地已确认取消/停用（保持单写者唯一性）”的明确依据，或采用第 3 节明确定义的独立新体系身份语义，严禁与仍在服役的远端同 `SystemID` 并行双写 |
| **5. 托管系统服务根与异地接收状态（区分服务根、资料目录与合法运行壳）** | 区分**托管服务根**（`installation.Root` 下的机器保险库 `protected/`［含 `installation/{settings,identity}` 及早于文件传输即持久化的 `installation/receiver` `Status="prepared"`，`service_runtime.go:133,483`］、`protected/service-upgrade.json`、`transfers/<id>`）、**系统服务注册/存活事实（`service-run`）与原服务报告的接收状态**、以及**资料目录（`DataDir`）**；单独区分 `deployment.go:46-56` 允许的合法启动空壳 `runtime/{service.lock,mcp-service.lock,mcp-service.log}` | **正反对照边界**：① **阻断（反例）**——凡目录存在托管服务安装/接收记录（`protected/` 保险库，含仅 `prepared` 尚未传 `transfers/<id>` 文件的情形、`protected/service-upgrade.json`、`runtime/service-probing.flag`、`transfers/`）或存在活动系统服务注册/进程时，新程序拒绝直接当普通单机库接管读写（不要求新程序解密真实机器保险库或保留远程协议）；② **放行（正例）**——无任何托管安装/接收目录与活动服务、仅残留合法启动壳 `runtime/service.lock` 的空白目录（`isBlankDeploymentRoot`）正常允许初始化使用，绝不误拦 | 对新程序无法单凭本地明文核实接收/切换是否已收口的托管目录，保持现场只读并指引通过原版本确认状态、取消未完结接收或停用系统服务后，再导出干净备份迁入独立单机资料目录 |

---

#### 4. 构建封存、验收支撑与文档收敛的硬依赖清单

1. **组合封存与编译期契约目录（必须四处同步收敛后重封）：**
   - 仅修改 JSON 无法通过封存校验：必须同步收敛 ① `internal/contract/catalog.go` 及契约源文件（移除 `OwnerViewContract` 与 `owner_view.go`，剥离 `OwnerWorkContract` / `owner_work.go` 中的草稿与活动契约并将 `read_original` 原件能力归入核心资产契约）、② `internal/composition/manifest.go` 第 `69–94` 行硬编码的 `roles` 契约要求（从 `authority-substrate` 移除 `OwnerWorkContract`、从 `access` 移除 `OwnerViewContract`）、③ `internal/assembly/{compat,verify,bounded}.go` 对 `owner_work_schema` 与旧控制契约的强校验、④ `manifests/compositions/v1/current-collaborative.json` 组件文件清单与配置，最后由 `cmd/ownward-composition seal` 重新生成确定性摘要。
   - `cmd/ownward-bundle` 与 `third_party/llama.cpp` 原样保留；`internal/releasebundle` 移除桌面图标（`icons.go`）及 `PlatformRequirements` 对图形会话、`default web browser`、`zenity`、`xdg-open` 的依赖（Windows 控制台/子系统编译标志对 CLI 与 stdio 子进程流的具体影响在第 3 节核实选定）；`internal/codexplugin` 同步收敛 `.mcp.json` 与本地 `hooks.json`。
2. **CI、容量/资源验证分工与验收客户端引导改造（严守 `external = 0`）：**
   - **测量职责精确区分：** `cmd/ownward-production-storage`（`internal/performance/production_storage.go:400-405`）负责校验 **`20,000` 条记录规模、向量维度、活动 SQLite/派生格式代次以及派生存储比上限（`<= 0.80`）**（输出 `ownward.production-storage-report/v1`）；冷启动耗时、热态批量与查询 `p95`、空闲 CPU 及 `ownward.exe + llama-server.exe` 完整进程树工作集（`<= 270 MiB`）由 `benchmarks/acceptance/suite/adapters/product_resource/verify.py` 采集验证。
   - **必须同步改造的客户端引导与绑定：** 现役 Python 验收客户端 `benchmarks/support/ownward_mcp.py`（第 `66–278` 行 `_bootstrap_local_owner`）硬依赖读取本机 DPAPI `.ownward/connections` 中的 `owner-recovery` 密钥并请求已清退的 `/__ownward/control/{recover,self}` 与 `X-Ownward-Principal` 头！清退 `localowner` 与多主体控制路由时，**必须同步简化 `benchmarks/support/ownward_mcp.py`、`product_resource/verify.py`、内核候选观察器（`cmd/ownward-frontier`、`internal/{candidate,kernelcatalog,kernelv2candidate}`）及 `benchmarks/acceptance/suite/{binding,evidence_identity}.py` 的连接引导与组合身份绑定**，使 `.github/workflows/ci.yml` 的 `gofmt / go vet / go test / go build` 与离线 `run.py check`、`run.py self-check`（绑定离线夹具 `fixtures/external-intelligence-runtime.json`，`external_api_calls = 0`）全链路闭环通过。
3. **102 篇基线仓内文档（`docs/**/*.md`）与根入口的分类去向：**
   - **原样保留（4 篇顶层与起点 + 47 篇历史研发/研究/事故记录）：** [愿景](../vision.md)、[项目哲学](../philosophy.md)、[架构演进方向](../architecture/evolution-direction.md)、[需求起点](../origin/user-requirements-original.md) 保持原样作唯一顶层准绳；`docs/research/*`（16 篇，含[架构演进方向研究依据](../research/architecture-direction-foundations.md)）、`docs/incidents/*`（7 篇）、`docs/records/*`（2 篇）及 `docs/tasks/*` 既有历史任务记录（22 篇，其中 `owner-window.md` 增补顶部归档说明指向本任务）作为历史与研究证据原样保留，不逐篇重写。
   - **随代码收敛同步改写或归并（根 `README.md` + 26 篇现行权威文档 + 25 篇工程/工作台文档中的受影响项）：** 修订根 [README.md](../../README.md)、[docs/README.md](../README.md)、`docs/architecture/*` 其余 3 篇现行架构文档（更新 `overview.md` 等现行结构）、`docs/product/*`（6 篇，其中 `cross-location-access.md` 远期有效设想并入 `future-capabilities.md` 后移出现行需求入口）、`docs/delivery/*`（3 篇，对齐第 1 层交付定义与零外部额度验收口径）、`docs/modules/*`（13 篇，移除 `modules/access/README.md` 现行入口地位并更新其余 7 个核心模块目录文档）以及 `docs/workbench/engineering-backlog.md`（同步清理 `docs/engineering/*` 14 篇与 `docs/workbench/*` 其余 10 篇中的已清退命令引用）。

---

## 三、核心记忆引擎架构与无感存取设计

### 3.1 审查标准

> **【通用原样必留·高权重】** 跳出“为解决当下问题而解决问题”的局部视角，站在宏观与长时间尺度审视：只做直击本质、经得起时间检验且长期有价值的设计；凡当下看似自洽强大、长期反而成为系统负担的，坚决不做。
>
> **核心记忆引擎架构与无感存取设计审查标准（定稿）**
>
> 1. **纯内核单向分层与状态归属零模糊。** 严格遵循[愿景](../vision.md)、[项目哲学](../philosophy.md)、[架构演进方向](../architecture/evolution-direction.md)与[架构变更约束](../engineering/architecture-change-rules.md)：最内层 `Core Memory Engine`（权威资产与控制基座 + 可重建派生与流式检索内核）对网络拓扑、多主体审批队列、图形工作台及特定宿主私有协议完全无知；设计中涉及的每一类持久与运行状态（长期权威资产、单库权威控制与遗忘账本、可重建派生索引、本机运行锁与宿主临时态）均须明确保存位置、恢复规则与失效边界。本地 MCP、CLI、可选后台组织执行器与宿主辅助层仅通过稳定契约单向调用内核，为未来第 2～4 层保留清晰扩展接缝（含存储层 `KeepOriginal` 原件接缝），坚决不预建空壳接口、禁用开关或通用热插拔插件框架。
> 2. **本机低摩擦直连、知行标准契约自足与不可逆遗忘控制边界并立。** 本机同 OS 用户下常规读写、检索探索与语义组织免 `setup`、免多主体注册与 MCP Elicitation 弹窗开箱直通，同时守住本机回环服务的同机调用隔离（防非授权本地跨用户/跨网页请求误调）及多客户端共享单写者 SQLite 与单常驻 `llama-server` 的并发安全。完整适配知行等 `capabilities: {}` 标准宿主硬约束（不依赖 `InitializeResult.instructions` 或宿主专有 hooks 即可正确协作；单工具 `description <= 2,048` 字符与 `ownward_rules` 分工明确；如实标注 `readOnlyHint`，只读工具按 `query` 放行、写与遗忘工具保持非只读以尊重宿主自身写入确认管线；统一输出标准 `text` 块）。对不可逆整项遗忘，设计跨 MCP / CLI 通用的轻量明确用户意愿确认契约，严格校验 `(id, expected_revision)`、保持原操作 ID 贯穿存储行 `complete` 与公共回执 `completed` 的幂等接续、保留屏障前词法工作库驱逐与屏障后干净会话豁免及 `controlled_copies` 临时快照清净屏障，并明确 `operation_receipts` 本机域键规则以确保与旧库多 `principal` 历史回执零冲突、零静默串单。
> 3. **前台确定性落盘与后台/按需向量及语义组织彻底解耦，严守跨资产依赖时效。** 废除 `OWNWARD_DEFERRED_WRITE` 环境变量双轨开关，将“权威分块正文 + 显式关系（含 `qualifies`）+ 预建词法倒排与事务统计提交 + 待组织登记”定为唯一默认前台写主链，事务提交即刻返回耐久保存回执并进入确定性词法候选集，不在前台请求内同步阻塞等待向量计算或 `SemanticWork` 候选扫描。完整定义后台/按需本地向量生成（现役以 `<= 320` UTF-8 字节为原文直嵌分界［`types.go:31`］，仅作基线对照，允许 `3.2` 在保全权威原文前提下比选更优向量分段与调度边界）及有界语义组织（`ownward_semantic_work`、`ownward_semantic_submit(_batch)`、`semantic_jobs` 租约队列、通用 `OrganizationExecutor` 端口）的状态转移（区分有向量、`ready / uncertain / pending` 与错误留痕）、失败重试与进程崩溃恢复；**明确默认安装在无外部语义执行器可用时由谁消费待办、何时按需接续，并保证无外部模型时原文完整可读、确定性词法立即可用、待办清晰可见，绝不把外部模型持续在线当作核心可用前提**。同时严守**全依赖有效发布与级联失效屏障**：不仅目标资产 `A` 自身并发更新或遗忘时旧结果作废，**组织 `A` 所引用的全部候选、已记录及提交输入资产（`B`）与目标组织快照在发布时刻均须保持当前有效（`ReferencesCurrent`）；若任一依赖 `B` 在 `A` 结果落盘前或已发布后发生更新、更正或遗忘，必须拒绝旧提交或通过 `invalidation_jobs` 退役过期组织并重排待办，严禁过期关系或摘要继续经搜索直取或 `navigate` 图导航对外交付**。严守进程内 `20 MiB` 共享内存预算与完整进程树工作集门禁（`<= 270 MiB`）。
> 4. **“简单命中单轮可核验直取 + 复杂问题多步主动探索”按宿主真实可见结果与并发条件闭环。** 在不削弱原文真实性、修订依据与更正防误导保证的前提下，精确界定 `ownward_search` 单轮内联交付权威正文、`revision`、可跨轮复核 `basis` 与 `clarifications` 的触发条件、单命中上限及**整次工具调用总载荷上界（显式受限于知行 `MAX_RESULT_CHARS = 100,000` 字符宿主结果截断上限，与单工具 `<= 2,048` 字符描述上限分别约束，严禁多条命中叠加或宿主截断导致 `basis` / `clarifications` 丢失却仍被当作可直接使用）**；同步对齐 `productrules` 协作规则，使短小明确且无未决更正的命中单轮工具调用即可合规使用，而超界、长文、含需核验外部更正或多跳关联问题平滑退回定位线索并经 `navigate`、`evidence_search / evidence_read`、`read` 与零模型 `check` 继续深探。时延与可用性设计目标不仅覆盖空闲态，还必须明确**后台语义组织或派生重建与前台读写并发运行时**的资源让渡与响应界限（防共享预算或写锁饥饿），写明冷热前提、库规模（含 `20,000` 条基准）、输入长度、分位与工具轮次口径。
> 5. **存量兼容、受阻终态、备份重建与编译封存全链路自洽。** 逐项承接并闭合第 `2.2` 节（尤其 `3.3` 五类目录/存量状态场景与 `4.1–4.2` 硬依赖）移交的全部事项，严格继承[架构变更约束](../engineering/architecture-change-rules.md)关于状态追平、准备失败保旧与唯一活动写入权威的要求：明确收敛后 SQLite 表结构与 `DataContract` 演进、`config.Load` 对既有 `desktop.json`（`Binding.Data`）与 `AccountRoot()/Library` 的只读发现兼容、既有原件 100% 保留与更新原件接缝策略、含非空 `owner_drafts` 旧库与旧普通备份的预检阻断及安全终态、已冻结/退役源的唯一活动权威保护、托管服务根（含 `protected/` 接收预备态）阻断与合法启动壳 `runtime/service.lock` 放行、含确定性词法的普通备份恢复与清空全部派生后的单库 `rebuild`（延续 `20,000` 条派生存储比 `<= 0.80` 门禁口径），以及 `contract / composition / assembly / current-collaborative.json` 四处同步重封、Windows 子系统编译策略与 `benchmarks/support/ownward_mcp.py` 无 DPAPI 引导改造。
> 6. **关键机制经一手依据比选，两组离线预期对照在零外部测试额度下可证伪。** 对存在真实权衡的核心设计点（不可逆遗忘轻量确认、前后台向量分段与语义调度及无执行器退化、搜索单轮直取与整包上限控制、含草稿存量库/备份终态及本机操作回执键衔接等），须结合代码事实与必要的定向一手调研做方案对比并写明取舍依据。正文末尾除覆盖异常恢复、跨资产依赖失效（用确定性延迟执行器构造“组织 `A` 期间依赖 `B` 更正/遗忘”）与安全拒绝反例外，**必须给出两组带预先声明预期结果的离线对照验证设计（无须另建重型评测框架）**：① **空闲态与后台组织/重建并发态端到端时延对照**——从默认宿主入口发起计量收到耐久写入回执、词法查到新写资产、拿到可用证据的耗时，列明输入、库规模与不达标判据；② **宿主实际可见文本与整次调用预算下的防误导事实对照**——覆盖短偏好、带更正旧记录与跨来源核对问题，预先写明应取得的当前事实与严禁采信的过期事实，在宿主投影后的实际可见文本及整包预算下核验，超界或依据不全时验证可继续深探闭环。全部验证严格满足 **`external_api_calls = 0`** 与受保护现场隔离硬约束。
>
> 以上高权重准则与六项具体判据须同时满足，经双方独立审查确认后固定为 3.2 设计的唯一准绳。

### 3.2 设计正文（定稿）

#### 1. 同心单向架构与全系统状态归属契约

##### 1.1 纯内核与正交外层单向依赖结构

重整后的 `Ownward` 严格收敛为两圈单向依赖架构，内层对网络拓扑、多主体队列、浏览器界面与特定宿主协议完全无知：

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

- **未来第 2～4 层扩展边界：** 第 2 层富格式/目录批量摄入未来仅作为外层摄入器调用内核写入与 `KeepOriginal` 原件接缝；第 3 层可视化界面与多主体治理、第 4 层跨端同步与远程网关未来均在外层包裹内核契约，绝不重新侵入 `boundedstore` 与 `core` 事务主链。

##### 1.2 全系统状态归属、恢复与失效表

| 状态类别 | 具体持久化 / 运行态对象 | 权威持有者 | 崩溃恢复与失效边界 |
| :--- | :--- | :--- | :--- |
| **长期权威资产** | 主库 7 表：`assets`、`payloads`、`content_chunks`、`asset_originals`、`explicit_links`、`source_epochs`、`operation_receipts` | `boundedstore` 主库 | 不可凭派生重建；写事务原子提交，WAL 独占恢复，`reclaim_jobs` 仅在无活动资产与无 `asset_originals` 引用时回收分块；仅经本机可信确认的整项 `forget` 物理擦除。 |
| **单库权威控制、迁移切换与遗忘屏障** | 目录指针 `storage.json`、`assets/manifest.json`（含迁移前隔离标记 `migrating-v2`）、离线迁移台账 `migrate.json`；主库 9 表：`store_meta`（含每次恢复重生成的 `instance_id`）、`storage_migration`、`authority_header`（含每次建库/恢复独立随机生成的 `confirm_secret`）、`access_header`、扩容后的统一 `forget_operations`、`forget_targets`、`controlled_copies`、`staging_owners`、`scratch_files` | `boundedstore` + `informationcontrol` | 承载 `SystemID`、`instance_id`、`confirm_secret`、`deletion_epoch`、遗忘全周期账本（存储 `proposed → declined \| cleaning → complete` 对应公共状态 `awaiting_owner_confirmation → declined \| stopping → cleaning → completed`，含授权回执 `request_json`）与备份/迁移受控副本台账；只要 `controlled_copies` 非空或 `migrate.json` / `stores/<source_id>` / 屏障前词法库尚存，严禁将遗忘标为 `complete`。 |
| **可重建派生数据** | 主库 30 表：词法 5 表、分代与组织 10 表（`organizations` 与 `dependencies` 新增 `source_epoch`）、向量 5 表、图与游标 5 表（`navigation_cursors` 保留空表结构供契约计数连续，运行期改走无状态签名游标零写库）、回收与重建 5 表 + `live_assets` 视图 + 17 触发器 + 按需连接级 11 张 `TEMP` 表；独立词法重建工作库 `stores/<id>/lexical-rebuild-*` 4 表；容量播种工具暂存 `seed_postings_stage` 1 表 | `boundedstore` + `core` | 空白生产主库 DDL 精确创建 **`46` 张持久非 `TEMP` 表**（`16` 权威控制 + `30` 派生维护），连同独立词法重建库 `4` 表与离线播种 `1` 表合计 `51` 张保留非测试表；可随时清空并由权威资产全量重算；任一依赖资产版本、组织快照或 `source_epochs`（含新增与遗忘撤除 `qualifies` 更正）变化，提交事务与读路径零窗口同步拦截，后台经 `invalidation_jobs` 级联退役旧组织。 |
| **本机运行锁与宿主临时态** | `assets/.ownward.lock`、`runtime/{mcp-service.lock,mcp-service.json,mcp-control.json,mcp-service.log}`、`scratch/*`、连接器单次在途内存操作号、宿主材料缓存 | `cmd/ownward` / `resourcebudget` | `InspectDeployment` 纯只读绝不删 `.init.json`；持 `.ownward.lock` 的写入打开启动时 `RecoverScratch` 清扫溢出文件；运行态发现文件仅在核实进程已退出后清理，严禁承载跨进程持久业务权威。 |

##### 1.3 编译期契约目录与组合清单四处同步重封

1. `internal/contract/`：删除 `owner_view.go` 与 `remote_access.go`；从 `catalog.go` 移除 `OwnerViewContract` 与 `OwnerWorkContract`，将来源原件读取契约（`read_original`）收归 `AssetAuthorityContract` 与 `ProductCapabilityContract`，并将不可逆遗忘提议/审批确认/查询收归精简控制契约。
2. `internal/composition/manifest.go`：从 `roles["authority-substrate"]` 移除 `OwnerWorkContract`，从 `roles["access"]` 移除 `OwnerViewContract`，保持 7 个核心组件角色单向无环图。
3. `internal/assembly/{compat,bounded,assembly}.go`：从 `BuildDataContract` 移除 `owner_work_schema` 强校验，将 `sqlite_format` 升级为 `2`（`MinSQLiteFormat = 1`）。
4. `manifests/compositions/v1/current-collaborative.json`：剔除全部已清退源文件与旧契约配置，通过 `cmd/ownward-composition seal` 生成确定性组合身份。

---

#### 2. 本机低摩擦直连、知行标准契约与不可逆遗忘控制边界

##### 2.1 本机双令牌共享回环守护、目录 ACL 与 CLI 在线透明委托

1. **免 `setup`、零 DPAPI 弹窗的双令牌隔离与显式 OS 权限边界：**
   - `ownward mcp` 或本机守护拉起 `ownward mcp-http --listen 127.0.0.1:0` 时，生成两枚独立的 256 位随机秘密写入 `runtime/`：
     - `mcp-service.json`：携带常规 **`bearer_token`**，仅授予常规读、写、探索、语义组织、非删除遗忘提议（`ownward_forget_request`）及遗忘状态查询（`ownward_forget_status`）；**`ownward mcp` 连接器全程仅读取并持有 `bearer_token`，物理不加载 `mcp-control.json`**；
     - `mcp-control.json`：携带本机控制 **`control_token`**，仅限本机 CLI 交互式遗忘决策（`ownward forget --approve/--decline`）、备份导出（`backup`）与维护重建（`maintain / rebuild`）控制端点使用。
   - **POSIX 与 Windows 显式文件/目录权限：**
     - **POSIX（Linux / macOS）：** `DataDir`、`stores/` 与 `runtime/` 目录强制创建/校验为 **`0700`**（阻断同机其他 UID 遍历目录），`mcp-service.json` 与 `mcp-control.json` 强制以 **`0600`** 原子写入；
     - **Windows：** 对 `DataDir`、`runtime/` 及上述两份令牌文件调用 Windows 安全 API 设置受保护显式 DACL（`PROTECTED_DACL_SECURITY_INFORMATION`，仅授予当前登录用户 SID、`SYSTEM` 与 `Administrators` 完全控制，剥离继承的 `Users` / `Everyone` 访问项）。
   - **同 OS 账户安全前提如实界定：** 与[信息控制](../product/information-control.md)一致，双令牌机制隔离的是**同机其他 OS 账户、浏览器跨源/回环探测及常规 MCP 工具会话**；若攻击代码已在同一 OS 用户下获得不受限本地进程执行权，则可读取该用户文件，本层不声称防御同账户任意代码执行——因此 CLI 正式批准遗忘额外强制要求**真实交互式终端（TTY）展示服务端权威预览并当场键入动态核验码**，不设静默免确认 `--yes` 开关。
2. **CLI 与常驻 `mcp-http` 零锁冲突协同及无守护遗忘清理接手保证：**
   - 当 `cmd/ownward` 执行 `create / update / read / evidence-read / search / navigate / check / rules / forget / backup / maintain / rebuild` 且探测到同数据目录 `runtime/mcp-service.json` 守护存活匹配时，**自动经本机回环客户端透明委托给活动守护执行**（常规命令持 `bearer_token`，`forget / backup / maintain / rebuild` 持 `control_token`）；仅当无活动守护且非 `restore / migrate` 时进程内直接持锁打开存储（`restore` 与 `migrate` 要求无活动守护并独占目标目录）。
   - **批准遗忘前强制确立后台守护接手者（不设无接手进程内回退）：** 为严格兑现“批准后 CLI 即可立即退出、此后零新请求也能完成物理清理与终态回执”，`ownward forget --approve` **必须先通过 `ensureSharedMCPServer` 连接已有或成功拉起并验活后台脱离式 `ownward mcp-http` 守护，再向该守护委托执行 `CommitForget`**；**若后台守护不可用或因目录/锁占用拉起失败，CLI 绝不先行提交删除屏障，该操作保持原 `proposed` 未决态并明确报错告知“尚未执行删除”**。守护侧 `finishForget` 在同一 SQLite 写事务内将存储 `state='complete'` 与公共回执 `status='completed'` 同步落盘（消除双状态回执窗口），若受控快照或工作库句柄暂被占用则由守护维护循环按退避持续重试，且 **`mcp-http` 空闲自动退出条件强制要求不存在任何 `state='cleaning'` 或 `status IN ('stopping','cleaning')` 的未完结遗忘**。

##### 2.2 不可逆遗忘可审计确认机制比选与选定契约

对照 [MCP 规范 `2025-06-18` 工具定义（`ToolAnnotations`）](https://modelcontextprotocol.io/specification/2025-06-18/server/tools)与 [MCP `2025-06-18` 客户端 Elicitation 规范](https://modelcontextprotocol.io/specification/2025-06-18/client/elicitation)的一手约束——**`ToolAnnotations` 仅为不可信提示，且普通 MCP 客户端声明支持 `capabilities.elicitation` 并返回接受回执本身仍由不可信客户端软件构造，不能在缺乏独立信任根时充当控制授权依据**——对比三种方案：

| 候选方案 | 核心机制 | 优势与致命缺陷 | 裁决 |
| :--- | :--- | :--- | :--- |
| **方案 A：暴露 MCP 删除提交工具（含 `--allow-forget` 或调用方自填预览）** | 让模型调带 `destructiveHint: true` 与调用方 `preview_summary` 的 MCP 删除工具，或支持 CLI `--yes` 静默提交 | 确认卡若展示模型自填 `preview_summary` 可能与实际目标不一致（偷梁换柱）；宿主自动放行或脚本 `--yes` 会无人类核实直接不可逆删库。 | **淘汰** |
| **方案 B：凭 MCP `capabilities.elicitation` 让连接器代持控制令牌提交 / 保留本地网页台** | 只要客户端声明支持 Elicitation 即允许 `ownward_forget_request` 在单次调用内直达物理删除，或保留本地网页台 | 客户端能力声明不构成独立可信身份，伪造 Elicitation 回执即可绕过提议边界，且使 `ownward_forget_request` 的 `destructiveHint: false` 失真；知行 `capabilities: {}` 亦不走该路径。 | **淘汰** |
| **方案 C：MCP 纯提议零删除权 + 唯一可信交互式 TTY 权威预览与核验码收口** | `ownward mcp` 全程不持控制令牌，常规 MCP 仅暴露永不执行删除的 `ownward_forget_request` 与只读 `ownward_forget_status`；**唯一正式批准入口为本机交互式 TTY `ownward forget --approve <op_id>`**（拒绝为 `--decline <op_id>`） | 提议端在任何宿主与任何调用路径下均 100% 无权完成删除（`destructiveHint: false` 严格成立）；展示给人的预览 100% 取自 SQLite `live_assets` 权威记录；跨宿主统一、零弹窗依赖且决策唯一不可翻转。 | **选定** |

- **选定遗忘全链路契约（谓词统一、决策唯一与跨恢复实例失效严格闭环）：**
  1. **纯提议登记（MCP `ownward_forget_request`［`readOnlyHint: false, destructiveHint: false, idempotentHint: true`］或 CLI `ownward forget --propose --id <op_id> --asset <id>@<rev>...`）：**
     - 输入 `{id: <op_id>, targets: [{id, revision}]}`（1～64 项；工具描述与 `productrules v5` 明确规定局部改写用 `ownward_update`，`forget` 仅用于整项资产永久擦除）。
     - **同 ID 异参在提议端与决策端一致拒绝：** 服务端计算规范目标集合摘要 `digest = SHA256(system_id || canonical_sorted(id, revision))` 与实例内容绑定指纹 `target_hash = SHA256(system_id || instance_id || deletion_epoch || canonical_sorted(id, revision, content_sha256))`。若 `<op_id>` 已存在：目标集合与 `digest` 一致时幂等返回当前状态；**只要目标或修订不一致，在 `ownward_forget_request`、`--propose`、`--approve` 与 `--decline` 任一入口均立即报同 ID 异参冲突拒绝**。
     - **全仓统一“已生效删除”与“待清理删除”SQL 谓词（消除 `f.state<>'staging'` 误伤）：** 首次提议写入 `forget_operations(state='proposed', status='awaiting_owner_confirmation')` 与 `forget_targets`（超 24 小时未决或超 64 条上限的陈旧 `proposed` 提议由维护协程自动回收）。**全仓所有消费者统一收敛为两套显式谓词：** ① **已生效删除屏蔽谓词**固定为 **`f.state IN ('cleaning','complete')`**——同步替换 `live_assets` 视图（`maintenance_schema.go:40`）、`assets.go:94`、`backup.go:341`、`lexical.go:208,239,449` 及词法重建全路径 `lexical_rebuild.go:1121,1475,2007` 中原有的 `f.state<>'staging'`，确保处于 `proposed` 或 `declined` 的资产在读写、备份与清空派生后的全量 `rebuild` 中 **100% 保持完整可见可建索引**；② **待后台物理清理谓词**固定为 **`f.state = 'cleaning'`**——同步替换 `store.go:701`（原 `state!='complete'`）及 `backup.go:80`、`compat.go:793`、`lexical_rebuild.go:595`。
     - **已存在操作优先返回真实回执，仅未决/新建提议返回预览指引：** `ownward_forget_request` 绝不触发删除：若 `<op_id>` 在 `forget_operations` 中已存在且与 `digest` 一致，**凡处于 `declined / cleaning / complete` 终态或清理态的，直接幂等返回其已持久化的真实回执（`status = "declined" | "stopping" | "cleaning" | "completed"`，不再回查已屏蔽的 `live_assets`，也绝不谎报 `awaiting_owner_confirmation`）**；仅当 `<op_id>` 为首次登记或仍处于 `proposed` 未决态时，才从 `live_assets` 读取每项权威正文前缀、来源、创建时间与是否含原件，返回 `status: "awaiting_owner_confirmation"`、服务端权威预览及终端操作指引（`ownward forget --approve <op_id>` / `--decline <op_id>`）。
  2. **唯一可审计人工决策（CLI `ownward forget --approve <op_id>` 与 `ownward forget --decline <op_id>`，可选附加 `--asset <id>@<rev>...` 复核）：**
     - **终态唯一且跨进程不可翻转：** `proposed` 仅能单向转入 `declined` 或 `cleaning`——一旦置为 `declined`，后续再调 `--approve <op_id>` 报已拒绝冲突（调 `--decline` 幂等返回 `declined`）；一旦置为 `cleaning / complete`，后续再调 `--decline <op_id>` 报已生效冲突（调 `--approve` 幂等返回当前 `stopping / cleaning / completed` 回执）。
     - **本实例提议 + 完整目标绑定 + 当次人工决定三重授权依据：** `--approve <op_id>` **强制校验 `os.Stdin` 与 `os.Stdout` 均为真实交互式终端（TTY）**（非 TTY 管道/重定向或取消立即退出，零删除且保持 `proposed`）。授权有效性严格以**① 当前存储实例（`instance_id`）内存在 `<op_id>` 的未决 `proposed` 记录、② 控制写事务内实时重核 `live_assets` 全部 `(id, revision, content_sha256)` 及 `deletion_epoch` 与 `target_hash` 完全一致、③ 用户在 TTY 核对服务端实时打印的目标明细后当场输入匹配的 8 位防误触核验码 `confirm_code`** 三者同时成立为准（8 位显示码定位为防误触/防界面伪装校验，不单独充当跨库概率凭据）。仅在确认活动或新拉起的后台 `mcp-http` 守护已在线接手后（守护不可用则保持 `proposed` 不提交并明确告知尚未执行），守护执行 `CommitForget` 原子置 `state = 'cleaning', status = 'stopping'`、落盘 `request_json` 审计记录、递增纪元、**同事务同步推进被遗忘资产全部外向 `qualifies=1` 目标 `source_epochs` 与 `invalidation_jobs`**、驱逐屏障前词法库，CLI 随即返回退出；后台守护对暂被句柄占用的受控副本退避重试，并在全部清净后于同一事务内同步更新 `state = 'complete', status = 'completed'` 后才允许空闲退出。
  3. **同一备份多次恢复与原实例间的跨实例旧决定彻底失效：**
     - 针对“同一 `.zip` 备份包分别恢复两次（或恢复实例与原实例并存），若仅对归档内静态纪元加一会得到相同标识与密钥”的漏洞，规定**每次建库及每次 `RestoreArchive`（含普通恢复与 `--new-system-id` 分叉）均无条件调用 `crypto/rand` 重新生成全新的 256 位 `authority_header.confirm_secret` 与全新的 128 位 `store_meta.instance_id`**，并清空全部 `proposed / declined` 提议行。由此，任何恢复前或另一恢复实例上的旧提议与旧 `confirm_code`，在新恢复实例上均因**无对应未决提议记录、`instance_id` 不匹配及密钥不同**而被确定性拒绝。

##### 2.3 知行（`Zhixing`）标准 MCP 契约、纯读零写游标与有界写重试身份

1. **知行硬约束对齐与零副作用 `ToolAnnotations` 分类：**
   - **单工具自足描述（`120～420` 字符 `< 2,048` 截断线）与单 `type: "text"` JSON 块输出：** 关键前置约束直接写入工具 `description`，保留 `ownward_rules` 供随时读取 `ownward.product-rules/v5`。
   - **移除 `ownward_navigate` 写库副作用并消除全部伪只读注解：**
     - 现役 `navigation.go:179` 在分页未完时会持写锁向 `navigation_cursors` 表 `INSERT` 游标行，违背严格零写只读语义。`v2` 将 `NavigatePage` 接续游标改造为**纯无状态签名压缩令牌 `"nav3:" + base64url(flate(state) || HMAC-SHA256(confirm_secret, "nav-v3" || system_id || generation || asset_epoch || derived_epoch || expires || flate(state)))`**（解码上限仍受 `<= 64 KiB`、`depth <= 5`、`queue <= 105` 约束，过期或纪元变化仍精确返回 `ErrNavigationExpired`；`navigation_cursors` 空表保留于主库 DDL 中以维持 `2.2` 已审定的 46 张主库表计数不变，运行期 **零 SQLite 写入、零写锁竞争**）。
     - 由此，**9 个工具（`ownward_search`、`ownward_read`、`ownward_navigate`、`ownward_evidence_search`、`ownward_evidence_read`、`ownward_check`、`ownward_status`、`ownward_rules`、`ownward_forget_status`）在全部分支上均严格零数据库写入**，诚实标注 `readOnlyHint: true, destructiveHint: false, idempotentHint: true`；
     - **`ownward_semantic_work`**（已有有效 `SemanticWorkReference` 且无需恢复组织向量时走 `s.view` 免写锁快路径，首次缺快照时幂等执行 `prepareShortEmbeddings + prepareStreamingWork` 落盘）诚实标注 **`readOnlyHint: false, destructiveHint: false, idempotentHint: true`**；
     - `ownward_create`、`ownward_create_batch`、`ownward_forget_request`、`ownward_semantic_jobs`、`ownward_semantic_submit(_batch)`（及 `ownward_organize`）标 `readOnlyHint: false, destructiveHint: false`；`ownward_update` 标 `readOnlyHint: false, destructiveHint: true`。
2. **`operation_receipts` 历史隔离与写操作幂等边界如实划定：**
   - **历史回执零改写：** 保持 `(system, principal, id)` 主键不变，存量 `p_<hex>` 回执原样保留；`v2` 新写操作固定使用保留域常量 `principal = "local-v2"`。
   - **显式跨进程幂等键 vs 默认单次调用传输重试的清晰边界（不设跨进程 `request_digest` 猜测日志）：**
     1. **跨进程/跨重启精确幂等（调用方传入可选 `client_operation_id` 字段 / CLI `--operation-id` / MCP `_meta["ownward/operation"]`）：** 服务端直接绑定 `(system, "local-v2", client_operation_id)` 落盘 `operation_receipts`——无论连接器、守护或宿主何时崩溃重启，重发同一 `client_operation_id` 与相同载荷必精确重放原 `MutationResult`，同键异参必报错拒绝，不同 `client_operation_id` 的相同正文正常创建两条独立资产。
     2. **未传 `client_operation_id` 时的默认边界：** `hostConnector`（或委托 CLI）为每一次正在执行的工具调用在进程内存中生成唯一 `op_id`——若该次调用在等待本机 `mcp-http` 响应期间遭遇回环连接闪断或守护重启，当前存活连接器在同一调用内持原内存 `op_id` 重试可命中 `operation_receipts` 消除传输层重复建项，且任意并发或先后发起的“两次相同正文新建”天然持有不同内存 `op_id` 绝不互撞；**若 `ownward mcp` 连接器进程自身在服务端提交后、宿主经 stdio 实际收件前崩溃退出，且宿主未传 `client_operation_id` 而拉起全新连接器重发，协议如实将其界定为无法与“用户有意二次新建同文”区分的新调用（不跨进程持久化 `request_digest` 槽位，彻底杜绝跨调用者同文误合并与清日志窗口歧义）**。

---

#### 3. 前台确定性落盘、优先级向量调度与全依赖时效屏障

##### 3.1 调度方案比选（区分外部架构对照与本仓实证依据）

参考公开时序知识图谱系统 [Zep / Graphiti（`getzep/graphiti` 架构说明与 `arXiv:2501.13956`）](https://github.com/getzep/graphiti)将原始事件（Episode）落盘与异步图抽取解耦、检索期采用无 LLM 混合 BM25 + 向量余弦 + 图遍历的架构思路（注：**该外部文献仅用作前后台职责切分的架构模式对照，不作为 `Ownward` 写入时延或 `EmbeddingGemma-300M` 长文向量质量的证据**；后两者严格以本仓 `internal/core/types.go:262-301` 已封存的 `ownward.derived/v5` `EmbedCanonicalRepresentation` 契约及第 6 节实测门禁为准），对比三套方案：

| 候选方案 | 机制简述 | 取舍评估 | 裁决 |
| :--- | :--- | :--- | :--- |
| **方案 V1：维持现役前台同步准备** | 默认在 `create/update` 内同步调 `llama-server` 嵌短文本并扫候选 | 每次写入强绑本地模型推理与候选检索，冷启或后台批量任务并发时阻塞前台落盘回执。 | **淘汰** |
| **方案 V2：对 `> 320B` 长文直接改用原文滑窗均值向量** | 不经语义抽取即对长文全文切块算均值向量入库 | 破坏 `ownward.derived/v5` 与 `rebuild` 的规范向量表示一致性，且后续语义抽取完成后同一资产向量空间语义跳变。 | **淘汰** |
| **方案 V3：纯确定性前台落盘 + 双通道优先级本地向量微批补齐 + 按需/执行器租约语义建图** | 前台仅做分块、显式关系与词法提交即刻返回；后台微批低优先级补齐 `<= 320B` 规范原文向量（无守护时由下次守护启动、`maintain` 或检索有界追平接续）；长文与隐含图关系经租约队列按需或由可选执行器完成 | 前台写入零模型阻塞、落盘后词法 `0 ms` 立即可查；前台查询向量可抢占后台微批；无外部执行器时核心读写与短记忆向量完整可用，100% 保持 `ownward.derived/v5` 一致性。 | **选定** |

##### 3.2 前后台解耦状态机、无守护/无执行器接续与 `20 MiB` 全量精确配额证明

1. **唯一默认前台写主链（移除 `OWNWARD_DEFERRED_WRITE` 环境变量分支）：**
   - `ownward_create` / `ownward_create_batch` / `ownward_update`（兼容忽略历史 `organization_mode` 入参）在前台仅执行：幂等键核验 → 流式分块暂存与 `prepareLexical` 词法预建 → 单写事务 `Store.Publish` 原子提交权威资产、原件（`keep_original=true`）、显式关系、`lexical_stats`、`source_epochs`、`invalidation_jobs`、`semantic_jobs`、`organization_execution` 及 `operation_receipts` → 立即返回 `MutationResult`（`organization.status = "pending"`, `required_action = "ownward_semantic_jobs"`）。
2. **默认安装的本地向量接续（含无守护 CLI 直写场景）与无外部执行器退化保证：**
   - **本地 `<= 320B` 规范短文本向量三条确定性接续路径：** ① 有活动 `mcp-http` 守护时，写入提交后唤醒守护后台协程按每次 **`<= 2` 条**微批调用随包 `llama-server` 补齐向量（`has_vector = true`，语义状态保持 `pending`）；② 无守护下 CLI 进程内直写退出后，由下一次 `ownward mcp / mcp-http` 启动自动扫描 `semantic_jobs` 补齐、`ownward maintain` 同步消费补齐，或无守护 CLI `ownward search` 在挂载本地向量包时以 `<= 400 ms` 软时间窗、最多 `8` 条有界追平（词法检索在 `0 ms` 已 100% 立即可查）。
   - **无外部语义执行器退化：** 未挂载 `contract.OrganizationExecutor` 时，全部原文读取、确定性词法检索、显式 `qualifies` 更正与 `<= 320B` 本地向量全部可用；未抽取语义的长文在 `ownward_status` 与 `ownward_search.pending_organization` 中透明可见，支持按需或经可选执行器租约（`300s` 超时自动释放）异步接续。
3. **`20 MiB`（`20,480 KiB`）进程内常驻与在途预算逐字节闭环证明 + `llama-server` 前台抢占：**
   - **`resourcebudget` 全量配额账本（含开库常驻缓存 `store.go:397` 精确核算）：** 进程内总预算硬上限 **`20,480 KiB`（`20.000 MiB`）** 完整划分为四块互不越界的配额：
     1. **控制保留池（`reserved = 4,096 KiB` / `4.000 MiB`）：** 仅供 `control == true`（`backup` 峰值 `3,072 KiB`［`backup.go:67`］、控制读写 `128 KiB`［`control.go:62`］）使用；
     2. **开库常驻 SQLite 页缓存配额（`4,224 KiB` / `4.125 MiB`）：** `boundedstore.Open`（`store.go:397`）常驻持有 `4 MiB + 128 KiB`，此后普通动态池剩余可用总量为 **`16,384 - 4,224 = 12,160 KiB`（`11.875 MiB`）**；
     3. **后台动态硬子上限（`backgroundMax = 3,840 KiB` / `3.750 MiB`）：** 后台本地向量协程、`maintain`（`256 KiB`［`maintenance.go:72`］、向量写块 `3,072 KiB`［`vectors.go:116`］、词法重建组 `1,024 KiB`［`lexical_rebuild.go:1508`］）以及将流式 `rebuild` 工作区由原 `4 MiB`（`streaming_rebuild.go:334`）调优收敛为 **`3,584 KiB`（`3.500 MiB`）** 后，全部统一经 `AcquireBackground(ctx, bytes)` 申请，强制满足 `b.background + bytes <= 3,840 KiB` 且 `b.foregroundWaiters == 0`；
     4. **前台免竞争保底通道（恒余 `>= 8,320 KiB` / `8.125 MiB`）：** 即便常驻缓存（`4,224 KiB`）、控制池（`4,096 KiB`）与后台子池（`3,840 KiB`）同时跑满 100%，前台普通池仍恒定剩余 **`12,160 - 3,840 = 8,320 KiB >= 2 × 4,096 KiB`（余 `128 KiB` 安全裕度；四项满载总和 `4,096 + 4,224 + 3,840 + 8,192 = 20,352 KiB <= 20,480 KiB`）**，从算术上严格证明**至少 2 个并行 `4 MiB` 前台 `ExecuteStream`（`streaming.go:54`）在任何后台负载下均具备充足内存配额、不会因预算耗尽而阻塞等待**（端到端实际响应时延则由第 `6.1` 节实测门禁检验）。
   - **`internal/embedding/llama.go` 前台优先抢占与超界优雅退化：** 将 `requestMu` 改为前台高优队列抢占后台 `<= 2` 条微批（单次 CPU 推理约 `60～120 ms`）；热态前台 `EmbedQuery` 设 `450 ms` 子超时（冷启首次拉起除外），超界或向量子进程异常时自动降级为确定性词法 + 显式/既有图检索并标记 `vector_degraded: true`。

##### 3.3 跨资产全依赖有效发布（覆盖新增更正与遗忘撤除更正）及全链路零窗口屏障

围绕“目标 `A` 依赖 `B`，而 `C` 新增、修改或因遗忘撤除对 `B` 的 `qualifies=1` 更正”全生命周期时序，打通写屏障、失效选取、发布闭锁与读/交付核验五处切点：

1. **依赖快照完整记录 `source_epoch`：** `sqlite_format = 2` 在 `organizations` 与 `dependencies` 表各新增列 `source_epoch INTEGER NOT NULL DEFAULT 0`（`CandidateReference` 同步新增 `SourceEpoch uint64`），`prepareStreamingWork` 读取 `A` 与候选 `B` 时一并记录 `coalesce(source_epochs.revision, 0)`。
2. **新增/修改更正与“提交遗忘撤除更正”即时同步推进 `source_epochs(B)`：**
   - `Store.Publish`（`assets.go:153`）在新建或更新 `C` 时已对 `oldPayload` 与新 `payload` 中全部 `qualifies=1` 目标 `B` 递增 `source_epochs(B)`，在此同一写事务内补入对每个受影响目标 `B` 原子写入 `invalidation_jobs(asset=B, revision=0, snapshot='', forget=0, cursor=0)`；
   - **修复 `C` 获准遗忘时的可见性断层（`CommitForget`，`forget.go:81-133`）：** `C` 在 `CommitForget` 提交屏障事务完成那一刻即从 `live_assets` 与 `VisitQualifiers(B)` 中消失，绝不能等到后台 `forgetBatch`（`forget.go:158`）才推进 `B` 的纪元！因此**直接在 `CommitForget` 原子写事务内**扫描 `SELECT DISTINCT l.target FROM forget_targets t JOIN assets a ON a.id=t.asset JOIN explicit_links l ON l.payload=a.payload WHERE t.operation=? AND l.qualifies=1`，当场递增每个受影响 `B` 的 `source_epochs(B)` 并登记 `invalidation_jobs(asset=B, revision=0, snapshot='', forget=0, cursor=0)`。
3. **修复 `invalidateBatch` 对 `revision=0` 且空快照依赖行的选取查询（改造 `invalidation.go:24-28`）：**
   - 现役 `invalidateBatch` 仅在 `(?<>0 AND d.revision<>?) OR (?<>'' AND d.snapshot<>'' AND d.snapshot<>?)` 时命中 `dependencies`，导致 `B` 自身无快照（`d.snapshot=''`）且 `revision=0` 时漏选 `A` 的旧组织。`v2` 直接在 `invalidateBatch` 的 `dependencies` 子查询并入 **`OR coalesce((SELECT revision FROM source_epochs WHERE id=d.asset), 0) <> d.source_epoch`**，并在 `organizations` 子查询并入 **`OR coalesce((SELECT revision FROM source_epochs WHERE id=o.asset), 0) <> o.source_epoch`**，确保无论 `d.snapshot` 是否为空，任何 `source_epoch` 失配的上游组织 `A` 均被精确选中、退役（`retireOrganization`）、重排 `semantic_jobs(A, reason='dependency_changed')` 并级联传播 `'retired:' + oldSnapshot`。
4. **预检、最终发布写事务与同步读路径三端统一核验 `source_epoch`：**
   - 发布前 `ReferencesCurrent`（`semantic_work.go:111`）与最终发布写事务 `PublishOrganization`（`organization.go:564-582` 内重验目标及 `organizationInputsCurrent`）均强制 `coalesce(source_epochs.revision, 0) == recorded_source_epoch`；
   - 同步读路径谓词 `organizationInputsCurrent`（`organization.go:654-688`）实时校验目标与全部 `dependencies` 的 `source_epoch`——**哪怕后台维护协程被暂停，在 `C` 新增更正或 `CommitForget(C)` 提交后的 `0 ms` 起，新提交被拒、读路径 `search / navigate` 对 `A` 旧摘要/旧向量/旧边立即 100% 屏蔽**。

---

#### 4. “简单命中单轮可核验直取 + 复杂问题多步主动探索”检索与时延设计

##### 4.1 检索交付方案比选

| 候选方案 | 机制简述 | 取舍评估 | 裁决 |
| :--- | :--- | :--- | :--- |
| **方案 R1：维持现役全部命中二轮必读** | `ownward_search` 只给截断前缀，一律强制调 `ownward_read` | 50 字明确偏好也须耗费两轮工具往返与二次模型推理，日常取用拖沓。 | **淘汰** |
| **方案 R2：`ownward_search` 无条件内联全文并视为可用** | 对所有命中直接塞入全文且不查 `qualifications` | 多条长文极易冲破知行 `100,000` 字符上限导致尾部截断丢依据，且忽略外联 `qualifies` 更正会直接向智能体喂入已作废事实。 | **淘汰** |
| **方案 R3：全包统一字符预算 + 同构 `basis` + 交付点递归组织有效性复核 + 快照及排序模式绑定游标** | 整份序列化输出受 `48,000` 字符总包约束；短小无外联更正命中内联权威全文与同构 `basis`；对外写出前复核来源纪元及所用派生组织的递归 `organizationInputsCurrent`；超预算以绑定快照与召回排序模式的 `cursor` 翻页 | 简单无歧义记忆 **1 轮工具调用安全闭环**；零内联超宽元数据绝不超 `48,000` 字符且 JSON 完整；纪元变化或向量可用性切换均显式要求重查而不静默漏项/重项。 | **选定** |

##### 4.2 `ownward_search` 全包预算、快照绑定翻页、同构 `basis` 与传递依赖交付核验

1. **单命中直取门禁与与 `read / check` 完全同构的 `basis` 计算：**
   - 仅当命中资产完整正文 `<= 512` Unicode 字符且 `<= 1,536` UTF-8 字节、当前页排名前 `8` 位，且经 `Store.VisitQualifiers` 核实无任何外部更正（`clarifications` 为空或全部 `SourceID == ID && Covered == true`）时进入直取候选；存在任何外部更正一律置 `usable_directly = false` 并附带 `clarifications`。
   - 直接复用 `writeInformation(ctx, hashWriter, meta)` 规范信息表示摘要与 `writeReadBasisRange(ctx, w, meta, fingerprint, 0, runes)`（`streaming.go:440`、`streaming_read.go:171-288`），确保直取 `basis` 与 `ownward_read / ownward_check` 逐字符相等。
2. **覆盖整份最终序列化文本的统一预算与快照绑定翻页语义（`MaxSearchResponseChars = 48,000`）：**
   - **全字段统一计量：** 整份 JSON 响应在受 `resourcebudget` 约束的内部缓冲（`<= 256 KiB`）中构造，统一计量顶层元数据、`results[]` 全部内联与紧凑记录（含 `summary`、`contexts`、`evidence`、`relations`、`clarifications`）及有界 `pending_organization`（前 10 个待办 ID + `pending_count`），预留 `2,048` 字符尾包余量。
   - **多级降级与绑定快照版本的 `cursor` 续页（杜绝并发排序漂移下静默重复或漏项）：**
     1. 候选直取项装不下剩余预算时退回紧凑定位项（`usable_directly: false`），验收严格以宿主实际收到的最终序列化文本为准；
     2. 若追加第 `k+1` 条紧凑项会使整包超出 `48,000 - 2,048` 字符，停止追加后续项并输出 `incomplete: true, returned_count: k, next_cursor: "srch1:..."`——为防止“库纪元未变，但首包与续页之间查询嵌入超时降级或本地模型恢复导致候选与融合排序改变（`streaming_search.go:87,164`）”，无状态签名游标 `"srch1:..."` 同时绑定**库快照纪元 `(generation, asset_epoch, derived_epoch, deletion_epoch)`** 与**实际召回排序指纹 `(query_sha256, contexts_sha256, limit, next_offset, retrieval_mode["identity"|"lexical_only"|"hybrid"], vector_space_id, query_vector_sha256)`**。续页请求到达时，仅当库纪元与本次实际执行的 `(retrieval_mode, vector_space_id, query_vector_sha256)` 均与首包完全一致、能够严格重现首包排序时，才按 `next_offset` 切出后续命中；**一旦库纪元变化，或向量可用性/查询向量表示发生变化（含混合检索降级为词法、或词法降级恢复为混合检索），立即返回明确错误 `ErrSearchSnapshotChanged` 要求从首包重新检索，绝不静默漏项或重复**；
     3. 若首条紧凑命中自身携带超量 `contexts` 或数十条外部 `clarifications`，按序裁剪可选 `contexts / relations` 并截断内联更正预览、置 `usable_directly: false, has_unshown_clarifications: true`（最小定位卡 `<= 4,096` 字符），始终保证输出 `<= 48,000` 字符的合法 JSON。
3. **贯穿递归组织快照与多层依赖链的对外交付前核验（`AuthorizeDeliveryWithOrganizations`）：**
   - 仅登记直接 `dependencies WHERE organization = org_A` 的一层 `source_epoch`，无法拦截两类深层交错：① 多跳递归依赖（`org_A` 引用 `B` 的组织快照 `S_B`、`org_B` 引用 `D`，对外发出前发生 `C qualifies D` 而后台尚未退役 `B`）；② 单跳快照替换（`B` 发布了新组织快照 `S_B2` 取代 `S_B1`，`B` 的资产修订与 `source_epochs(B)` 均未变化）。
   - 因此，在内部暂存缓冲构造完毕后、向宿主写出任何字节之前，`ownward_search` 与 `ownward_navigate` 除传入直接资产与更正源 `epochs: map[string]uint64` 外，**一并传入本次缓冲实际采用的全部派生组织行标识 `usedOrgIDs: []int64`**，在 `access.go:154` 同一 `s.writeMu.Lock()` 序列化点内执行 `Store.AuthorizeDeliveryWithOrganizations(ctx, epochs, usedOrgIDs)`：
     1. 校验 `checkAccess` 及全部直接资产/更正源 `source_epochs` 未变；
     2. 对每个 `orgID ∈ usedOrgIDs`，核实其在当前活动世代仍为 `state = 'active'`，**并直接调用与读路径完全同构的递归闭包校验 `organizationInputsCurrent(ctx, c, orgID)`（`organization.go:654` `WITH RECURSIVE closure`，一次走通任意跳数的目标/依赖资产 `revision`、`source_epoch` 及子组织 `target.snapshot == d.snapshot` 一致性）**！任一环节失效即当场丢弃旧缓冲并基于最新快照重算，使读时有效性与最终交付有效性 100% 闭环。
4. **协作规则升级为 `ownward.product-rules/v5`：** 明确 `usable_directly: true` 可单轮直接作为原文依据使用；凡 `usable_directly: false` 仅作定位线索，实际采信前须经 `ownward_read`、`ownward_evidence_read` 或 `ownward_navigate` 核验。

##### 4.3 底座时延与资源预算唯一裁决口径（对齐 `thresholds.json`，`20,000` 条基准库）

严格区分**工程优化参考值（非门禁）**、**唯一二值验收通过门禁（Pass/Fail 裁决线，`<=` 通过、`>` 失败）**与**单次尝试等待/熔断超时**，对齐 [`thresholds.json`](../../benchmarks/acceptance/suite/adapters/product_resource/thresholds.json#L8-L26)：

| 计量项（默认宿主入口 `ownward mcp` / CLI 端到端） | 样本与负载条件（`20,000` 条仿真库 + 随包 CPU 向量） | 工程优化参考（非门禁） | 唯一验收通过门禁（Pass/Fail） | 单次熔断 / 等待超时 |
| :--- | :--- | :--- | :--- | :--- |
| **冷启动首次建连 + 首条混合向量检索就绪** | 3 次独立冷启动（守护与 `llama-server` 均未运行），在含向量的 `20,000` 条库上发起非精确 ID 查询 | `p50 <= 2,000 ms` | **`p95 <= 3,500 ms`**，且 **3/3 次均须核实 `llama-server` 进程在场、返回含 `"semantic"` 信号命中（对齐 `streaming_search.go:176` 既有信号名）且 `vector_degraded == false`** | 启动等待 `15 s` / 操作 `15 s` |
| **前台单条落盘回执（空闲态）+ `0 ms` 紧随词法查询** | 20 次 `create / update`（`120B～4KiB`，关系 `<= 4`） | `p50 <= 30 ms` | **写入 `p95 <= 150 ms` 且 `20/20` 紧随词法 100% 命中** | 单次调用 `5 s` |
| **前台单条落盘回执（前后台并发重叠态）** | 20 次写入，期间后台持续运行 200 条向量微批或流式 `rebuild` | `p50 <= 80 ms` | **写入 `p95 <= 500 ms`、零错误，且 `20/20` 词法立即命中** | 单次调用 `10 s` |
| **热态检索 / 导航 / 读取（空闲态与并发态均三项独立采样）** | 在空闲态、向量微批并发态及流式 `rebuild` 并发态下，均**分别独立采样** `search` 20 次、`navigate` 20 次、`read` 20 次 | 空闲 `p50 <= 120 ms` | **各负载态下 `search`、`navigate`、`read` 三项各自独立满足 `p95 <= 600 ms`** | 查询向量子超时 `450 ms` / 整调 `10 s` |
| **本地 CPU 短文档向量吞吐（含 `llama-server` 进程在场核验）** | 20 条短资产经随包 `llama-server` 完成规范向量落盘 | `<= 250 ms / 条` | **平均 `<= 535 ms / 条`**（对齐 `document_embedding_ms_per_item_max`） | 批次等待 `30 s` |
| **内存、CPU、安装包与派生存储门禁** | `20,000` 条仿真库工作峰值与 `10 s` 静置采样 | 进程树常驻 `<= 220 MiB` | **安装包 `<= 384 MiB`；工作/空闲进程树 RSS `<= 270 MiB`；静置 CPU `<= 0.1%`；进程内预算 `<= 20 MiB`；派生比 `<= 0.80`** | — |

---

#### 5. SQLite `v2` 存储演进、写时复制持久切换边界、五类存量终态与构建对齐

##### 5.1 `SQLiteFormat = 2` 分库精确表结构、控制状态映射与 `v1` 存量 `source_epoch` 验证准入

1. **按物理归属严格区分建表清单：** 生产主库 `stores/<id>/ownward.sqlite`（`sqlite_format = 2`）精确创建 **`46` 张持久非 `TEMP` 表**（`16` 权威控制 + `30` 派生维护）、`live_assets` 视图、`17` 触发器及按需 `11` 张 `TEMP` 表；独立词法重建库 `stores/<id>/lexical-rebuild-*` 按需建 `4` 表；离线播种器建并删 `1` 张 `seed_postings_stage` 表。
2. **`v1` 公共遗忘控制状态向 `v2` `forget_operations` 无损映射：** 联合读取 `v1.authority_items(kind='operations')` 与 `v1.forget_operations` 写入扩容后的 `v2.forget_operations`（含 `instance_id`、`deletion_epoch`、`status`、`proposed_at`、`request_json`、`error`），原样保留 `<op_id>` 与 `request_json` 原始授权记录，将 `stopping / cleaning` 统一置 `state='cleaning', status='cleaning'` 延续擦除与副本屏障义务，生成全新 `confirm_secret` 与 `instance_id`。
3. **`v1` 旧派生组织缺历史 `source_epoch` 的递归有效性核验与来源受限保守退役（绝不盲填 `0` 或越界假设）：**
   - 核查 `v1` 写路径：正常产品发布主链（`assets.go:153`、`owner_publish.go:234`）在落盘 `operation_receipts` 的同时维护外部 `qualifies=1` 对目标 `source_epochs(X)` 的单调递增，但仓内离线播种器（[`seed_production.go:352-385`](../../internal/boundedstore/seed_production.go#L352-L385)）直接将 `source_epochs` 写为 `asset.Revision` 后再单独插入 `explicit_links`（不递增目标 `source_epochs`），故不能对非标准来源单凭 `source_epoch == revision` 作无条件充要推断。
   - 据此，`ownward migrate` 在转换 `<target_id>` 时对每条活动 `v1` 组织 `o` 按以下三步严格核验：
     1. **保留并先执行原有的递归修订与快照闭包核验：** 调用原 `v1` 递归 `organizationInputsCurrent`（`organization.go:654`），核实 `o` 及其递归依赖闭包内每一层的 `live_assets.revision` 与子组织 `target.snapshot == d.snapshot` 均当前有效；
     2. **限定已证正常发布来源并核查零外部更正证据：** 仅当该组织递归闭包内的全部资产 `X`（含 `o.asset` 及闭包内每一级 `dependencies.asset`）均满足：**① 具备匹配的 `operation_receipts` 正常发布来源证明（不以 `deletion_epoch == 0` 替代来源证明）、② `live_assets(X).revision == recorded_revision == coalesce(source_epochs(X), 0)`、且 ③ 库内 `explicit_links` 当前不存在任何指向 `X` 的外部 `qualifies = 1` 边** 时，才将对应 `o.source_epoch` 与 `d.source_epoch` 填为已证精确值 `recorded_revision`；
     3. **凡不满足上述任一条件（含缺少 `operation_receipts` 正常发布回执证明［即使 `deletion_epoch == 0` 且当前无更正边］、递归快照失配、`source_epochs <> recorded_revision`、存在 `qualifies=1` 边，或未提交的旧 `v1` `SemanticWorkReference`）**：迁移事务 100% 保留权威资产原文，一律调用 `retireOrganization` 保守退役可重建的旧组织并写入 `semantic_jobs(reason='migration_qualifies_recheck')`。
4. **来源原件接缝：** `originals.go` 完整承接 `asset_originals`、`OriginalRevision`、`OpenOriginal`、`KeepOriginal` 与遗忘擦除；在 `ownward_update`（及 CLI `ownward update --keep-original`）暴露可选 `keep_original: bool`（默认 `false`）。

##### 5.2 单目录 `v1 → v2` 候选前隔离屏障与全切点持久恢复状态表（`ownward migrate`）

为彻底消除“迁移中断后旧 `v1` 程序重开源库批准遗忘并提前报 `complete`，而磁盘 `stores/<target_id>` 候选副本仍留有被删资料”及“M3 多文件更新切点歧义”，利用 **`v1` 代码自身已强制执行的 `assets/manifest.json` 隔离校验（`internal/boundedstore/deployment.go:383`，`v1` 基线提交 `e8b5af3`：`marker.Format != "ownward.deployment-marker/active-v1"` 时 `v1` 在打开 SQLite 读写连接之前即无条件报错退出）**，在产生第一份含用户资料的候选副本之前先落盘双向隔离屏障，并逐切点定义持锁恢复行为：

| 切点 / 磁盘持久状态（全程须持独占 `assets/.ownward.lock`） | `storage.json` | `assets/manifest.json` | 当前唯一权威库及 `v1` / `v2` 打开行为 | 故障恢复与源/候选擦除硬规则 |
| :--- | :--- | :--- | :--- | :--- |
| **M0-a 意图登记切点**（尚无 `stores/<target_id>`）：持锁先写 `migrate.json{source_id, target_id, phase:"preparing"}`，`manifest.json` 尚未替换 | `source_id` | `active-v1(source_id)` | **`<source_id>` (`v1`)**；此时旧 `v1` 尚未被隔离（单靠 `migrate.json` 不能阻断 `v1`），但**磁盘上完全不存在任何候选副本**，故即便此时断电后 `v1` 打开源库写或完成遗忘亦零副本泄漏风险 | 若新 `v2` 持锁重跑 `migrate` 或打开见此态（无 `<target_id>` 且 `manifest == active-v1`），直接清理孤立 `migrate.json` 或继续推进至 M0-b。 |
| **M0-b 候选前隔离生效切点**（仍尚未创建 `stores/<target_id>`）：经 `ReplaceFileDurable` 将 `manifest.json` 置为 `migrating-v2(source_id)` 并同步目录后，才允许进入 M1 创建候选目录 | `source_id` | `migrating-v2(source_id)` | **`<source_id>` (`v1`)**；**旧 `v1` 程序重开在 `deployment.go:383` 被 `migrating-v2` 当场拦截，绝对无法取得写权或在源库批准/完成任何遗忘**；新 `v2` 普通打开报迁移未完结 | `<source_id>` 零字节改动且磁盘尚无候选副本；`ownward migrate --abort` 恢复 `manifest.json -> active-v1(source_id)` 后删 `migrate.json`，旧 `v1` 即刻无损恢复可用。 |
| **M1 候选复制转换 & M2 核验期**：在 `migrating-v2` 隔离保护下复制并转换 `stores/<target_id>`（`sqlite_format=2`、`storage_migration(target_id, activated=1)`、`VACUUM`、`integrity_check` 与全表计数摘要核对） | `source_id` | `migrating-v2(source_id)` | 同 M0：**旧 `v1` 全程无法打开源库写或触发遗忘完成**；`<source_id>` 保持 100% 未修改 | **故障或校验不通过：** ① 重跑 `ownward migrate` 持锁先物理删净半成品 `stores/<target_id>`，再从完好 `<source_id>` 重新复制；② 显式执行 `ownward migrate --abort` **必须先递归物理删净 `stores/<target_id>` 并同步目录（确保零候选资料残留），然后才将 `manifest.json` 恢复为 `active-v1(source_id)` 并删 `migrate.json`**。 |
| **M3-a 待切换日志切点**：M2 核验全部通过并截断目标 WAL 后，更新 `migrate.json{source_id, target_id, phase:"switching", verified:true}`，两指针尚未改写 | `source_id` | `migrating-v2(source_id)` | 尚未到达提交点，权威仍属 `<source_id>`；旧 `v1` 仍被 `migrating-v2` 阻断写权 | 严禁删 `<source_id>`；重跑 `ownward migrate` 复核 `<target_id>` 完好后推进至 M3-b（或 `--abort` 先删 `<target_id>` 再恢复 `active-v1(source_id)`）。 |
| **M3-b 唯一持久提交切点**：经 `ReplaceFileDurable` 原子替换 **`storage.json -> target_id`**（此时 `manifest.json` 仍为 `migrating-v2(source_id)`） | **`target_id`** | `migrating-v2(source_id)` | **已不可逆提交至 `<target_id>` (`v2`)！** 旧 `v1` 因 `manifest != active-v1` 及 `sqlite_format=2 > 1` 双重拒绝；`--abort` 此后一律拒绝回退 | 新 `v2`（`OpenDeployment` 或 `migrate`）持 `.ownward.lock` 识别 `migrate.json(target_id) == storage.json`：先只读校验 `<target_id>` 可正常打开且 `sqlite_format=2, activated=1`，确认无误后原子更新 `manifest.json -> active-v1(target_id)` 推进至 M3-c（**此切点绝不删 `<source_id>`**）。 |
| **M3-c 双指针就位切点**：经 `ReplaceFileDurable` 原子更新 **`manifest.json -> active-v1(target_id)`**，`migrate.json` 仍在 | **`target_id`** | **`active-v1(target_id)`** | **`<target_id>` (`v2`)**；旧 `v1` 重开在 `store.go:427` 因 `version=2 > 1` 只读失败退出 | **删源前置四重确认：** 仅当持锁核实 ① `migrate.json` 源/目标归属匹配且 `source_id != target_id`、② `storage.json == target_id`、③ `manifest.json == active-v1(target_id)`、④ `<target_id>` 正常打开且激活有效四项同时成立后，方可进入 M4 删源；在此之前 `<target_id>` 的 `finishForget` 因检测到 `migrate.json` 与 `stores/<source_id>` 存在，**严禁将任何 `cleaning` 遗忘置为 `complete`**。 |
| **M4 源副本擦除与收口完结**：递归物理删除 `stores/<source_id>/` 并同步 `stores/` 目录，最后删除 `migrate.json` | **`target_id`** | **`active-v1(target_id)`** | **`<target_id>` (`v2`)** 正常提供完整读写服务 | 旧 `<source_id>` 物理彻底清零后，`<target_id>` 后台维护方可将已清净的遗忘推进至 `complete / completed`。 |

##### 5.3 五类存量状态准入、草稿修订核对、退役源分叉凭据失效与构建适配

1. **只读检查与持锁清理严格分离：** `InspectDeployment`（及 `ownward status` 预检）全程零磁盘写删——遇 `.init.json` 仅只读报 `uninitialized_incomplete` 绝不删文件；仅 `OpenDeployment` 或 `ownward migrate` 获取独占 `assets/.ownward.lock` 后才清理未引用 `.init.json`。对仅含合法启动空壳 `runtime/{service.lock,mcp-service.lock,mcp-service.log}` 的空白目录正常放行建库；对含 `protected/`（含仅 `receiver="prepared"` 无 `transfers/<id>`）、`protected/service-upgrade.json`、`runtime/service-probing.flag`、`transfers/` 或未完结 `upgrade.json / upgrading-v1 / handover.json / mcp-service.probing.json` 的目录一律只读阻断。
2. **默认目录兼容：** `internal/config` 原生内聚 `desktop.json`（`Binding.{System, Data}`）、`%APPDATA%/Ownward` 与 `AccountRoot()/Library` 只读发现逻辑，零依赖已清退的 `internal/desktop`。
3. **含草稿旧库/旧备份导出至转换间的修订一致性闭锁：** `owner_drafts > 0` 的旧库与旧 `.zip` 默认只读拒绝；`ownward export-drafts` 导出草稿并生成含 `(system_id, owner_work_epoch, drafts_digest)` 的 `export-manifest.json`；`--drop-drafts --draft-export <manifest>` 在独占锁内实时重算比对，导出后若有草稿新增或编辑当场拒绝丢弃。
4. **已冻结/退役源（`frozen / retired`）分叉新身份时的旧凭据与旧确认彻底作废：** 普通 `ownward restore` 拒绝原身份可写恢复；显式 `--new-system-id` 时生成全新 `SystemID`、全新随机 `confirm_secret` 与 `instance_id`、清空旧 `Handoff / frozen / retired`、清空原体系 `operation_receipts` 及未决提议，旧凭据、旧回执键与旧核验码 100% 失效。
5. **备份重建、Windows 控制台与子进程窗口边界及验收客户端对齐：**
   - `ownward backup / restore` 保留确定性词法表与 `controlled_copies` 遗忘屏障；`ownward rebuild` 清空派生并重算全部词法与本地向量索引（按统一谓词 `f.state IN ('cleaning','complete')` 保留全部 `proposed / declined` 资产）。
   - **Windows 编译与窗口行为精确边界：** 从 `internal/releasebundle/build.go` 移除 `-H=windowsgui` 恢复控制台子系统；`shared_process_windows.go` 与 `embedding/process_windows.go` 设置 `HideWindow + CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` 确保 `Ownward` 派生的后台子进程（`mcp-http`、`llama-server.exe`）零黑框弹窗，GUI 宿主首个 `ownward mcp` 窗口隐藏由宿主进程工厂（如知行 [`OwnedMcpStdioTransport`](E:/Dev/longxia/zhixing/packages/mcp/src/owned-stdio.ts#L9) 外层 `windowsHide: true`）负责并在集成时实测核对。
   - **验收支撑无 DPAPI 改造：** `benchmarks/support/ownward_mcp.py` 改为经 `ownward mcp` stdio 或 `mcp-service.json / mcp-control.json` 直连，同步更新 `product_resource/{verify.py, test_verify.py}`、`suite/{binding,evidence_identity}.py` 与 `cmd/ownward-frontier`。

---

#### 6. 零外部测试额度可证伪验收矩阵与两组离线预期对照

本任务全部验证均在显式隔离临时目录、置空 `OWNWARD_ORGANIZATION_PROFILE` 且 `OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION` 指向离线夹具下执行，**`external_api_calls = 0`**：

##### 6.1 离线预期对照一：空闲态、后台推理抢占态与并发重建态端到端时延对照

- **前置构造：** 隔离目录下用 `ownward-production-storage` 生成 **`20,000` 条**含规范向量的真实分布资产库，挂载随包本地 CPU `EmbeddingGemma-300M Q8` 向量包，实测四组确定性对照：
  1. **冷启动混合向量首查核验组 & 无执行器纯 CLI 对照组：** ① 3 次独立冷启动 `ownward mcp` 并在 `20,000` 条库上发起非精确 ID 语义检索 `ownward_search`；② 全新冷目录、零守护且无外部语义执行器下，直接执行普通 CLI `ownward create` → `ownward search` → `ownward read` → `ownward maintain`。
     - **唯一通过判据：** 冷启动 3 样本 **`p95 <= 3,500 ms`**，且 **3/3 次均核实采样进程树含 `llama-server`、响应 `vector_degraded == false` 且命中结果 `signals` 含 `"semantic"`**（对齐 `streaming_search.go:176`，杜绝词法降级冒充混合首查）；纯 CLI 无执行器下写入、紧随词法命中、原文读取与 `maintain` 短向量补齐全部成功，`external_api_calls == 0`。
  2. **热态空闲组（写、查、导航、读独立分项采样 + 双并发 `4 MiB` 流验证）：** 连续 20 次 `ownward_create`（`120B～4KiB`）并 `0 ms` 紧随词法查询；随后**分别独立执行** 20 次 `ownward_search`、20 次 `ownward_navigate`（含 `nav3:` 无写库翻页）、20 次 `ownward_read`，并计量 20 条短文档经 `llama-server` 向量化的单条耗时。
     - **唯一通过判据：** 写入 `p95 <= 150 ms` 且 `20/20` 紧随词法 100% 命中；`search`、`navigate`、`read` **三项各自独立 `p95 <= 600 ms`**；短文档嵌入平均 `<= 535 ms / 条`（进程树含 `llama-server`）；工作与静置峰值进程树 RSS `<= 270 MiB`，静置 CPU `<= 0.1%`。
  3. **查询嵌入恰遇后台大批次推理抢占组（叠加双并发前台流预算验证）：** 预置 200 条待嵌短文本启动后台向量微批（叠加后台占满 `3.75 MiB` 子预算场景），确认已完成 `>= 5` 条且剩余 `> 150` 条在途时，前台发起双并发 `4 MiB` 流请求及连续 20 次查询向量 `ownward_search`、20 次 `ownward_navigate`、20 次 `ownward_read` 与 20 次写入，核对 `bg_before < bg_after < 200`。
     - **唯一通过判据：** 零 `SQLITE_BUSY`、零 `20 MiB` 预算等待死锁；前台双并发 `4 MiB` 流无需等待后台预算即获批；`search`、`navigate`、`read` **三项各自 `p95 <= 600 ms`**，写入 `p95 <= 500 ms`（`20/20` 词法立即命中），随后后台 200 条完整收口。
  4. **后台流式 `rebuild` 重叠并发组（写、查、导航、读全覆盖）：** 后台启动 `20,000` 条库全量流式 `ownward rebuild`（工作区 `3.5 MiB`），核实 `rebuild` 处于活动阶段且尚未切换完结期间，前台并发执行 20 次写入 + 即刻词法查询，以及**分别独立采样** 20 次 `ownward_search`、**20 次 `ownward_navigate`**、20 次 `ownward_read`。
     - **唯一通过判据：** 零错误、零死锁；写入 `p95 <= 500 ms`（`20/20` 立即词法命中），**`search`、`navigate`、`read` 三项各自独立 `p95 <= 600 ms`**。

##### 6.2 离线预期对照二：宿主实际可见文本与整次调用预算下的防误导事实对照

- **前置构造：** 按知行 `packages/mcp/src/{connect,mapping,result}.ts` 真实规则校验全部工具定义（`capabilities: {}`、单工具 `description <= 2,048` 字符、仅 9 个零写工具标 `readOnlyHint: true`、`type=="text"` 拼接及 `100,000` 字符宿主截断线），全部断言均针对**宿主最终收到的序列化文本**核验：
  1. **样本 A（短偏好单轮直取与同构 `basis` 等价）：** 存入 `A1`（“用户咖啡偏好：冰美式不加糖奶，15:00 后禁咖啡因”），宿主首轮可见文本中 `A1` 为 `usable_directly: true`，`basis` 与 `ownward_read(A1)` 逐字符相等且 `ownward_check` 通过。
  2. **样本 B（带 `qualifies` 外部更正的旧记录防误导）：** 旧记录 `A2`（端口 `5432`）被 `A3`（端口 `5433`，`qualifies -> A2`）更正；**应采信 `5433`，严禁采信旧值 `5432`**，宿主可见文本中 `A2` 强制为 `usable_directly: false` 且含指向 `A3` 的非空 `clarifications`。
  3. **样本 C（跨来源长文与混合命中深探闭环）：** 存入关联记录 `B1 ↔ B2`、`18 KiB` 长文 `B3`（第 `9,500` 字符含关键阈值）及 60 条各 `1,400` 字节同主题样本执行 `limit=100` 检索；宿主最终收到的 JSON `<= 48,000` 字符且完整可解析，降级紧凑项在宿主可见文本中不含残缺 `basis`，并经 `navigate` + `evidence_search` + `evidence_read` 取回第 `9,500` 字符处核验片段。
  4. **反例 S1（零条内联超宽元数据 + 纪元变化与向量可用性切换双拦截）：** 100 条 `> 2,000` 字节含长 `contexts / clarifications` 的紧凑项（及单条含 60 条外部更正的极端项）执行 `limit=100` 检索，宿主收到的每页 JSON 严格 `<= 48,000` 字符且完整可解析：库纪元与召回模式均未变时凭 `next_cursor: "srch1:..."` 精确续读；**① 首包返回后并发写入/遗忘导致库纪元变化，以及 ② 库纪元完全未变但首包与第二页之间发生向量可用性切换（首包查询嵌入超时词法降级→次页模型恢复混合检索，及首包混合检索→次页嵌入超时降级）两类场景携旧 `cursor` 翻页时，均明确返回 `ErrSearchSnapshotChanged` 要求重查，绝不静默重复或漏项**。
  5. **反例 S2（直接更正、两跳递归更正与子组织快照替换在交付点三拦截）：** ① 内部缓冲已写入 `A1`（`usable_directly: true`）、对外发出前并发提交 `C qualifies A1`；② **两跳递归交错：`org_A` 引用 `B` 的组织快照 `S_B`、`org_B` 引用 `D`（`B`、`D` 均不在搜索结果列表中），内部缓冲写入 `A` 的派生摘要后、对外发出前并发提交 `C qualifies D`（此时后台尚未退役 `B`，`A` 与 `B` 自身 `source_epoch` 均未变）**；③ **单跳快照替换交错：内部缓冲写入 `A` 的派生摘要后、对外发出前 `B` 发布了新组织快照 `S_B2` 取代 `S_B1`（`B` 资产 `source_epoch` 未变）**——三例均被 `AuthorizeDeliveryWithOrganizations` 内的递归 `organizationInputsCurrent` 当场检出失效、丢弃旧缓冲重算，宿主最终收到的文本零过期直取、零过期派生摘要泄漏。

##### 6.3 依赖失效、可信遗忘、有界重试与 `v1 → v2` 全切点正反验收矩阵

| 验收维度 | 正例验证（必须全部成立） | 反例 / 故障注入（必须安全阻断或恢复） |
| :--- | :--- | :--- |
| **跨资产新增/撤除更正全轨迹屏障** | 候选均有效时，离线执行器提交 `A -> B@rev1` 语义结果落盘为 `ready`；`ownward_navigate` 多页接续使用 `nav3:` 令牌全程零 SQLite 写入。 | **D1（发布前新增更正）：** `A` 领取 `B@rev1` 后新建 `C qualifies B`，`submit(A)` 被立即拒绝；**D2（发布后新增更正 + 暂停维护）：** `A` 发布后（含 `B` 自身 `d.snapshot=''` 场景）暂停维护，新建 `C qualifies B`，`0 ms` 读路径同步屏蔽 `A` 旧摘要/旧边，恢复维护后 `invalidateBatch` 精确选中并退役 `A`；**D3（`C` 遗忘已提交屏障、后台 `forgetBatch` 未跑）：** `C` 曾更正 `B` 且 `A` 依赖 `B`，暂停维护协程后对 `C` 执行 `CommitForget`，`CommitForget` 事务当场递增 `source_epochs(B)`，在 `forgetBatch` 未运行期间新语义提交与读路径对旧依赖均立即阻断。 |
| **唯一可信 TTY 遗忘、守护接手收口与双恢复隔离** | `ownward_forget_request` 对新提议返回权威预览，**对已处于 `declined / cleaning / completed` 的同参旧 `<op_id>` 直接幂等返回真实回执**；**无预存守护环境下执行唯一一次 TTY `ownward forget --approve <op_id>` 自动拉起 `mcp-http` 接手后 CLI 立即退出、此后零新请求到达（含受控快照句柄短暂占用后释放场景），后台守护退避重试直至同一事务落盘 `state='complete' & status='completed'` 后才允许空闲退出**；`proposed / declined` 资产在清空派生执行全量 `ownward rebuild` 后仍 100% 完整可搜可读。 | **F1（仅提议 / 取消 / `--decline` / 翻转尝试）：** 零资产隐藏或删除，已 `declined` 再 `--approve` 或已 `cleaning` 再 `--decline` 均冲突拒绝；**F2（聊天伪称删 A 实际提议删 B + 非 TTY）：** 非 TTY 管道输入直接失败，TTY 强制打印 `B` 真实正文与核验码；**F3（守护不可用及文件占用未接手）：** 注入后台守护启动失败或目录锁被占时，`forget --approve` 不提交屏障、保持 `proposed` 并明确报告尚未执行；**F4（同备份恢复两次跨实例隔离）：** 同一 `.zip` 备份分别恢复两次，旧提议/核验码因无本实例未决记录且 `(instance_id, confirm_secret)` 不同而确定性拒绝。 |
| **有界写重试与同正文新建边界** | 显式传 `client_operation_id` 跨守护与连接器重启精确重放原回执；未传时单次调用内 `mcp-http` 闪断重连自动复用内存 `op_id` 不建重复项；`ownward_semantic_work` 已有快照免写锁返回、首次准备幂等落盘。 | 并发或先后发起的两次无 `client_operation_id` 同正文 `create` 正常创建两条独立资产；同 `client_operation_id` 异参报错拒绝；文档与契约如实界定未传 `client_operation_id` 且连接器进程自身在宿主收件前崩溃重拉起时按新调用处理。 |
| **`v1 → v2` 全切点故障与五类存量状态** | 空白建库精确 `46` 张主库持久表；`v1` 库经 `ownward migrate` 升级至 `v2`：仅通过原有递归修订/快照检查、具备 `operation_receipts` 正常发布回执证明且零 `qualifies` 历史的组织继承 `source_epoch=revision`；**对“无 `operation_receipts` 回执、`deletion_epoch == 0` 且当前无更正边”的隔离夹具库（及曾受 `qualifies` 影响的旧组织），100% 保留权威资产并将来源不明的旧组织统一保守退役、重排 `semantic_jobs`**；在途 `authority_items(operations)` 遗忘按原 `<op_id>` 延续擦除至 `completed`。 | **M0-a / M0-b / M1 / M2 断电对照：** **M0-a**（仅写 `migrate.json`、`manifest` 仍 `active-v1`、尚无候选目录）断电时无候选副本泄漏且持锁自动清孤立日志；**M0-b / M1 / M2**（`manifest` 已置 `migrating-v2`、候选存在）中断后启动旧 `v1` 尝试写或批准遗忘均在打开 SQLite 前被阻断，`migrate --abort` 先物理删净 `<target_id>` 再恢复 `active-v1(source_id)`。**M3 三切点故障注入（M3-a / M3-b / M3-c）：** 持锁恢复均精确收敛且在删净 `<source_id>` 前 `finishForget` 绝不提前标 `complete`。草稿导出后改库闭锁拒绝；`frozen/retired` 仅 `--new-system-id` 分叉；`.init.json` 只读预检零写删；`protected/` 阻断、`runtime/service.lock` 空壳正常建库。 |
| **构建、封存与离线套件** | `ownward-composition verify`、`ownward-release --build`（Windows 控制台子系统 + `Ownward` 派生后台进程无弹窗）、`go vet ./...`、`go test ./...`、Python `unittest` 与离线 `run.py check / self-check` 全绿。 | 任一已清退命令/路由/表残留、单工具描述 `> 2,048` 字符、任何含写库分支的工具伪标 `readOnlyHint: true`、或产生任何非零外部 API 调用即判不通过。 |

---

## 四、执行待办

### 4.1 通用推进规则

> **执行待办与单内高效推进规则（通用）**
>
> 1. **前置逐项审签、端到端待办与子门禁原位保留。** 前置准备严格按 **2.1 标准 → 2.2 清盘正文 → 3.1 标准 → 3.2 设计正文 → 4.2 单元拆分与完整实施待办清单** 五个独立节点推进，**每完成一步均须交搭档 `codex-ownward-worker` 独立审查找出真实问题并修复通过后，方可勾选并进入下一步**。进入实施后，不顺带篡改上方已审定的静态正文；每个执行单元顶部挂载三道工序门禁子待办（`- [ ] **门禁 A/B/C（…）：** 待执行`）与 `- **完成依据：** 待验收通过后填写`，整项达标勾选顶层 `[x]` 时**原位保留三道 `- [x]` 门禁子项，不折叠、不合并、不删除**，严禁跳步、代勾或空勾。
> 2. **单内三道必经工序门禁（通读、深悟、遵守三位一体）。** 每推进一个执行单元，实施方在以下三个节点均须**调用工具重新通读[高效工作方法](../engineering/antigravity-gemini-4-carbon-high-efficiency.md)全文、结合当前阶段深入理解并严格执行**：
>    - **门禁 A（开工实现前）：** 一次性核清本单元触及的一手源码契约、删除/保留闭包、混合表切点、持久状态与并发恢复边界，成批推进编码与清退（编码期不零散跑重型构建与长耗时验证），附一行落实要点后真实勾选 `[x]`。
>    - **门禁 B（代码落定、转入构建与实测前）：** 先完成逐项代码自审与最小定向快测（核实实际执行用例数 `> 0`；批量或容量验证先做受限资源小样本测算并设硬超时），出清契约与边界问题后再集中构建正式产物并运行真实入口验证，附一行落实要点后真实勾选 `[x]`。
>    - **门禁 C（反例返修前持续生效、达标收口时勾选）：** 每次自验受阻或独立审查退回、动手改码前均重新通读校准，清点同类分支从共享机制根源一次性成批闭合，复用未失效证据、仅复验受影响范围，直至双方独立审查与冷执行验收通过后真实勾选 `[x]`。
> 3. **压缩、中断与连败即时校准。** 任一工序中途一旦发生上下文压缩、会话中断续接，或同一问题连续两次修补未果/衍生次生缺陷，立即停手重新通读《高效工作方法》校准路径后再继续；搭档在收审与退回时同步核对门禁已真实执行。
> 4. **全程零外部测试 API 额度硬红线与受保护现场隔离（覆盖全部阶段）。** 本任务全程 `external`（外部付费模型 / 远程测试 API）预算严格为 **`0`**，付费真模批量评测与无人值守线上模型提取不列为本任务完成项（收尾时如实注明留作后续独立补验）：
>    - **封堵隐式外部调用入口：** 所有测试、构建与真实进程验证必须显式指定隔离数据与配置目录，并显式清空或指向离线夹具覆写继承环境变量（含置空 `OWNWARD_ORGANIZATION_PROFILE`，将 `OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION` 显式指向离线夹具 `benchmarks/support/fixtures/external-intelligence-runtime.json`，严禁读取 `~/.config/ownward/external-intelligence-runtime.json` 或由连接器后台拉起真实 `codex app-server` 执行器）；允许使用随包本机 CPU 向量运行时（`EmbeddingGemma-300M Q8` + `llama.cpp`）、确定性模拟执行器及当前两个既有协作会话（`antigravity-ownward-worker` 与 `codex-ownward-worker`）亲自盲调真实 `ownward` CLI / MCP 入口完成验证，每阶段如实记录验证覆盖范围与 `external_api_calls = 0`。
>    - **严禁触碰受保护现场：** 全程严禁读取、修改、停止或删除 `C:\Users\lenovo\.ownward\Library`、`%APPDATA%\Ownward`、`%LOCALAPPDATA%\Programs\Ownward`、`E:\Dev\ownward\.ownward\{codex,development}`、`bin\ownward.exe`、`bin\embedding`、`E:\Ownward\acceptance`、`.tmp` 历史评测资产及任何凭据目录（含 `.tmp/resume-value-and-competitor-analysis.md` 保持原样不提交）。

### 4.2 待办清单

- [x] **1. 制定并审定 2.1 节全仓存留清盘审查标准。** 已完成起草、首轮四项 `major` 与一项 `minor` 质询修订，经 `codex-ownward-worker` R2 独立复核通过定稿（`codex-stage-1a-r2-review.md`，`external_api_calls = 0`）。
- [x] **2. 完成 2.2 节全仓存留清盘与边界裁决正文，并通过搭档独立审查。** 已完成全仓 7 命令目录、30 内部包目录、66 非 `TEMP` 表 / 12 `TEMP` 表 / 1 视图 / 17 触发器、102 篇基线文档及知行衔接面双向核查与三轮质询收敛，经 `codex-ownward-worker` R3 独立复核通过定稿（`codex-stage-1b-r3-review.md`，`external_api_calls = 0`）。
- [x] **3. 制定并审定 3.1 节核心记忆引擎设计审查标准。** 已完成六项审查判据起草，并补入无语义执行器退化、跨资产全依赖有效屏障、前后台并发防饥饿及知行 `100,000` 字符整包上限下的两组离线预期对照要求，经 `codex-ownward-worker` R2 独立复核通过定稿（`codex-stage-2a-r2-review.md`，`external_api_calls = 0`）。
- [x] **4. 完成 3.2 节核心记忆引擎架构与无感存取正式设计（含必要的定向一手调研），并通过搭档独立审查。** 已完成同心单向内核契约、双令牌免 `setup` 直连与守护接手 TTY 遗忘、`20,480 KiB` 全量预算与 `llama-server` 抢占调度、跨资产/递归依赖交付前核验、单轮直取与绑定排序模式的 `48,000` 字符整包预算、`v1 → v2` 候选前隔离与全切点恢复设计及两组离线预期对照，经五轮质询收敛获 `codex-ownward-worker` 审签通过定稿（`codex-stage-2b-r5-review.md`，`external_api_calls = 0`）。
- [x] **5. 完成执行单元拆分判断并补齐覆盖本任务全范围（零外部测试额度边界内）的端到端实施待办清单，通过搭档独立审查后转入代码实施。** 已完成三个垂直执行单元（待办 `6～8`）与单内 A/B/C 三道工序门禁编排，并闭合非受保护固定摘要向量输入重绑、Windows 控制台发布入口前移、跨单元 `v2` 原库直开与普通备份恢复双路径交接及现行/历史分层文档校验规则，经三轮质询收敛获 `codex-ownward-worker` 审签通过定稿（`codex-stage-2c-r3-review.md`，`external_api_calls = 0`）。

> **执行单元拆分判断（依据[阶段式交付思路](../engineering/staged-delivery.md)、[架构变更约束](../engineering/architecture-change-rules.md)与[分支管理规范](../../.agents/skills/branch-management/SKILL.md)）**
>
> 1. **为何不打成单一大包，也不按横向文件/技术层机械切碎：** 本任务跨越 ~50 个第 3/4 层源码文件清退、`SQLiteFormat=2` 迁移状态机、前后台调度与检索协议重整、正式发布包/`20,000` 条资源门禁以及 50 余篇现行文档收敛；若压成单一大包，在制变更面与整轮返工半径过大。反之，由于 `manifests/compositions/v1/current-collaborative.json` 四处编译期封存、`cmd/ownward` 入口及验收套件与底层契约紧密咬合，若按“先删文件后改调用方”或“先加 `v2` 新列、下一单元再补该列持久写入/有效性规则”切分，会产生无法封存或向下一单元遗留不可证明脏数据的半升级中间态。
> 2. **按垂直可交付成果与完整数据不变量划为三个顺序执行单元（待办 `6 → 7 → 8`）：**
>    - **单元一（待办 6｜非受保护向量输入绑定 + 减法清退 + Windows 控制台发布入口 + `v2` 存储/持久纪元有效性链/全切点迁移 + 双令牌直连与守护接手 TTY 遗忘）：** 在首次 `seal/test` 前先将封存与测试输入切至非受保护固定摘要向量包；一次性闭合第 3、4 层四块清退与五大混合模块切分，前移移除发布器 `-H=windowsgui` 及后台隐藏窗口配置；完整落地 `SQLiteFormat=2`（`46` 张主库持久表、`11` 张按需 `TEMP` 表）连同 `organizations / dependencies.source_epoch` 在 `v2` 正常写入与批量播种中的真实纪元写入、`v1` 迁移旧纪元推断校验，以及**全套更正推进、后台失效与同步读取过滤屏障**；打通 `ownward migrate / export-drafts`、五类存量准入、双令牌免 `setup` 直连与真实正式发布包 TTY `forget` 闭环——单元结束即形成无上层包袱、`v2` 数据不变量自洽、正式控制台发布包可实测的纯净基座。
>    - **单元二（待办 7｜瞬时落盘解耦 + `20,480 KiB` 预算与 `llama.go` 微批抢占 + 交付点递归重验 + 单轮直取/无状态导航与知行契约闭环）：** 直接承接单元一 `v2` 库与备份（含跨单元实库交接核验），闭合唯一确定性前台写主链、有界写重试、三条无守护短向量接续、`20,480 KiB` 四分块配额与 `llama.go` 微批抢占调度、向宿主写出前的 `AuthorizeDeliveryWithOrganizations` 递归重验、`ownward_search` 四重门单轮直取 + `srch1:` 排序模式游标 + 零写库 `nav3:` 游标 + `productrules/v5` 及知行契约对齐——单元结束即完整兑现第 1 层全部核心产品能力。
>    - **单元三（待办 8｜冻结候选发布包构建 + `20,000` 条容量/资源门禁 + 两组离线预期对照全量取证 + 现行/历史分层文档收敛与双盲终验合入 `develop`）：** 在冻结候选代码树构建最终发布包，实测取证 `20,000` 条生产存储门禁、`product_resource` 资源门禁与第 `6.1 / 6.2` 节全部冷热对照样本，按“现行文档在最终树解析、历史证据按标明基线提交解析”完成 102 篇文档与根入口收敛，经双方独立终审与盲调冷执行验收通过后拆分提交并以 `--ff-only` 合入本地 `develop`（严禁 `git push`）。
> 3. **分支与基线卫生：** 单元一开工时从 `develop@e8b5af3` 切出本地工作分支 `feature/core-memory-foundation-convergence`（保留共享 `collab/` 与受保护 `.tmp/` 原状；将进场前暂存的 `docs/workbench/engineering-backlog.md` 先退回工作区未暂存态以免在单元一删码后引入断链提交，留至单元三随现行文档一并闭合 #1/#3 事项并更新存活链接；先在工作分支提交已定稿的本任务前置文档锚点）。每单元审查通过后按架构不变量拆分为清晰的功能提交再进入下一单元；待办 `1～8` 全部勾选即代表零外部测试额度边界内（~95% 全范围）100% 完结，用户明确裁掉的约 5% 外部付费真模线上批量评测不在待办内并于收尾如实注明。

- [x] **6. 执行单元一：绑定非受保护向量输入、彻底清退第 3/4 层包袱、切换 Windows 控制台发布入口、落地 `SQLiteFormat=2` 持久纪元屏障与全切点迁移、打通双令牌直连及正式包 TTY 遗忘闭环。**
  - [x] **门禁 A（开工实现前）：** 已重读《高效工作方法》、`branch-management` 与 `delete-resources` 技能，切出 `feature/core-memory-foundation-convergence` 提交前置定稿锚点（`c4650b2`），一次性核清 `46` 张持久表 / `11` 张 `TEMP` 表 DDL、`originals.go` 原件接缝、持久 `source_epoch` 三端屏障、`ownward migrate` 七切点、双令牌 ACL/DACL 与四处契约重封闭包。
  - [x] **门禁 B（代码落定、转入构建与实测前）：** 已重读《高效工作方法》，自审清理 `rpcstream` 已退役工具名与 `derived_v7_storage_test` 后置断言，完成 `ownward-composition verify`（`e3538210...`）、`gofmt`、`go mod verify`、`go vet ./...`、全仓 35 包 `go test`（含真实向量单测非跳过、`D1–D3`、`M0-a～M4`、R1/R2/R3/R4/R5/R6/R7/R8/R9 全部回归与真实 Windows ConPTY `F1–F4` 守护接手矩阵）、`366.74 MiB` 隔离控制台发布包构建冷测及 6 套 Python `unittest` / `run.py check & self-check` 全绿（`external_api_calls = 0`）。
  - [x] **门禁 C（反例返修前持续生效、达标收口时勾选）：** 已按《高效工作方法》从底层统一机制收敛 R1～R9 全部复核发现（含只读无副作用基准散列、持久注册暂存台账、已提交操作与主体记录严格单对象 JSON 校验、停用屏障前 `approved` 精确修订与主体重验、双处声明缺省 vs 显式零值一致性及底层计数全等），获 `codex-ownward-worker` R10 独立审查与正式包冷验放行（`codex-unit1-r10-review.md`）。
  - **交付成果与包含范围：**
    1. **非受保护向量制品隔离装包（首次 `seal / test` 前必做）与第 3、4 层四块彻底清退（承接 `2.2 §3.1`、`4.1 §4`）：** 切出 `feature/core-memory-foundation-convergence` 并提交前置定稿基线（遵守 `branch-management` 与 `delete-resources` 技能）；**在运行首次 `ownward-composition seal / verify` 或 `go test` 前**，以仓库内受跟踪许可材料 `third_party/`（`legal_bba36c55cf22b7cb2e9b82d7fe347fe5`）与非受保护构建目录 `dist/ownward-windows-amd64/bin/embedding` 中经锁定摘要严格核验的制品（模型 `embeddinggemma-300m-qat-Q8_0.gguf` SHA-256 `6fa0c02a9c302be6f977521d399b4de3a46310a4f2621ee0063747881b673f67`、`runtime/llama-server.exe` SHA-256 `b578e8bd2b919ff78e0649a5ee41fa69d73166f67a5a38afb814d8d579983536`、源归档 `2e3b3f6493af16a1c5eba8408fb678ad246c8585d88b1dbaa9d245ee1c2e53e8`、`manifest.json` SHA-256 `2185b22be0e66c1db93f15a21caaa5e29279057ff34cb5bcbf11e0598feb0d9f`、空间 `emb_3ea351940b656cd8366a5581c2758852`）组装校验至仓库内 git-ignore 隔离输入目录 `dist/isolated-vector-bundle/`，将 `manifests/compositions/v1/current-collaborative.json` 的 `vector.content[*].path` 从 `.tmp/bounded-unit1/formal-bundle/...` 改绑至 `dist/isolated-vector-bundle/...`（同步更新 `internal/composition/manifest_test.go` 干净检出前缀判据为 `dist/`，清零测试中残留的 `.tmp/` 与 `bin/embedding` 引用，并统一供给 `OWNWARD_EMBEDDING_TEST_BUNDLE`、`cmd/ownward/main_test.go` 与 `ownward-release --embedding`，供单元 `6～8` 全程复用且零触碰任何受保护现场）；成批移除远程服务托管与异地迁移（`cmd/ownward/{service_*,remote_*}.go`、`internal/adapter/remote`、`internal/assembly/handoff.go`、`internal/boundedstore/deployment_retired.go`、`internal/contract/remote_access.go`、`internal/informationcontrol/remote_access.go`）、网页工作台与草稿受邀协作（`cmd/ownward/{desktop_*,owner_window,draft_work}.go`、`internal/{desktop,ownerview}`、`internal/adapter/ownerwindow`、`internal/adapter/mcpserver/owner_work.go`、`internal/informationcontrol/owner_view.go`、删除 `internal/contract/owner_view.go` 并清退 `internal/contract/owner_work.go` 草稿/协作/活动段仅留遗忘控制契约、清退 `internal/boundedstore/owner_{view,work,collaboration,upload,source,access_history,events,publish,forget,schema}.go` 草稿与活动实现）、本机多主体注册队列与 DPAPI 凭据箱（`cmd/ownward/owner_decision.go`、`internal/adapter/localowner`、`internal/adapter/mcpserver/{management,streaming_management}.go`、`internal/informationcontrol/management.go`）、双副本在线预热升级（`cmd/ownward/upgrade.go`、`internal/assembly/upgrade.go`、`internal/boundedstore/{upgrade_journal,upgrade_ops}.go`）及空目录 `internal/informationuse/`。
    2. **五大混合切点、`SQLiteFormat = 2`（`46` 持久表 + `11` `TEMP` 表）与全入口持久 `source_epoch` 有效性屏障落地（承接 `2.2 §3.2`、`3.2 §1.2–1.3 & §3.3 & §5.1`）：** 将 `asset_originals`、`OriginalRevision`、`OpenOriginal`、`KeepOriginal` 与原件回收/遗忘擦除内聚入 `internal/boundedstore/originals.go`，并在 `ownward_update` / CLI `ownward update --keep-original` 暴露可选 `keep_original: bool`；空白主库精确创建 `46` 张持久非 `TEMP` 表（`organizations` 与 `dependencies` 含 `source_epoch INTEGER NOT NULL`，扩容统一 `forget_operations`，保留空 `navigation_cursors`）、`11` 张按需 `TEMP` 表（清退 `owner_view.go:163` 的 `owner_find_terms`）、`live_assets` 视图与 `17` 触发器（另独立词法重建库 `4` 表、容量播种 `1` 表）；全仓统一替换 `f.state IN ('cleaning','complete')` 与 `f.state = 'cleaning'` 两套显式谓词，新写回执切至 `principal = "local-v2"`；**同单元完整闭合并生效持久 `source_epoch` 契约**——在 `v2` 正常语义组织创建与依赖写入（`organization.go:292,419`）及生产批量播种（`seed_production.go:234,254`）中直接记录真实 `source_epoch`；限定在 `v1 → v2` 迁移推断旧组织纪元时校验递归依赖 `revision / snapshot / source_epoch` 及 `operation_receipts` 正常发布回执来源证明（无法证明的旧组织保留权威资产原文并退役重排 `semantic_jobs`），普通备份导出/恢复保持 `archive_assets.go:20–45` 剥离全部语义组织与依赖、保留词法索引并登记 `semantic_jobs(reason='restored')` 的既有合同（无需对已剥离数据补写纪元，后续重建直接遵循 `v2` 纪元合同）；在 `Store.Publish` 与 `CommitForget` 原子写事务内同步递增受影响目标 `source_epochs(B)` 与 `invalidation_jobs`，修复 `invalidation.go` 空快照子查询，并在 `ReferencesCurrent`、`PublishOrganization` 写事务与同步读路径 `organizationInputsCurrent` 三端强制过滤失配旧组织，确保单元一生成的任何 `v2` 库与备份不留不可证明的活动组织。
    3. **`v1 → v2` 全切点迁移（`ownward migrate`）、草稿只读导出与五类存量准入（承接 `2.2 §3.3`、`3.2 §5.1–5.3`）：** 实现 `M0-a → M0-b(migrating-v2) → M1/M2 → M3-a/M3-b(storage.json 唯一提交点)/M3-c → M4` 与 `ownward migrate --abort`（先物理删净 `<target_id>` 再恢复 `active-v1`）；实现 `v1.authority_items(operations)` 无损映射及旧派生组织三步核验（缺 `operation_receipts` 正常回执［含 `deletion_epoch == 0` 且无更正边夹具］或曾受 `qualifies` 影响的旧组织一律保留权威资产、保守 `retireOrganization` 并重排 `semantic_jobs`）；实现 `ownward export-drafts` 与持锁复核 `(system_id, owner_work_epoch, drafts_digest)` 的 `--drop-drafts --draft-export <manifest>`；实现 `RestoreArchive` 草稿预检、每次恢复无条件重生成随机 `(instance_id, confirm_secret)` 及冻结/退役源 `--new-system-id` 分叉清洗；`internal/config` 内聚 `desktop.json`（`Binding.Data`）与 `AccountRoot()/Library` 只读发现；`InspectDeployment` 纯只读不删 `.init.json`，准确阻断 `protected/`（含 `receiver="prepared"`）与未完结切换日志，放行仅含 `runtime/service.lock` 合法空壳目录。
    4. **Windows 控制台发布入口、双令牌免 `setup` 直连、守护接手 TTY 遗忘与四处契约重封（承接 `2.2 §4.1–4.2`、`3.2 §1.3 & §2.1–2.2 & §5.3`）：** 前移从 `internal/releasebundle/build.go` 移除 `-H=windowsgui`，清理 `icons.go` 与 `PlatformRequirements` 中的图形桌面/浏览器前置条件，并核实 `cmd/ownward/shared_process_windows.go` 与 `internal/embedding/process_windows.go` 的 `HideWindow + CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` 确保后台子进程零弹窗；`mcp-http` 生成显式权限保护（POSIX `0700/0600`、Windows 当前用户受保护 DACL）的 `mcp-service.json(bearer_token)` 与 `mcp-control.json(control_token)`，`ownward mcp` 仅加载 `bearer_token` 免弹窗直通，CLI 自动透明委托活动 `mcp-http`；落地纯提议 `ownward_forget_request`（已存在 `<op_id>` 优先幂等返回真实终态/清理回执，同 ID 异参两端一致拒绝）、先验活/拉起后台 `mcp-http` 接手再提交的交互式 TTY `ownward forget --approve / --decline`（守护不可用或锁占用保持 `proposed` 告知尚未执行；守护同事务更新 `state='complete' & status='completed'` 前禁止空闲退出）及 `ownward_forget_status`；同步完成 `contract / composition / assembly / current-collaborative.json` 四处重封，并改造 `internal/performance/production_storage.go`、`cmd/ownward-frontier`、`internal/codexplugin`、`benchmarks/support/ownward_mcp.py`、`suite/{binding,evidence_identity}.py` 与 `adapters/{core,product,product_resource}` 的无 DPAPI 引导和 `v2` 绑定。
  - **依赖与隔离边界：** 基于 `develop@e8b5af3`；所有封存、发布构建与向量单测统一接入非受保护 `dist/isolated-vector-bundle/`，数据与配置使用 `t.TempDir()` / 显式隔离目录，置空 `OWNWARD_ORGANIZATION_PROFILE` 并指向离线夹具，`external_api_calls = 0`，零读取、零修改任何受保护现场目录。
  - **可判定完成条件：** ① 全部已清退命令/工具/路由/表零残留，本机 Windows `amd64` 离线执行项（`cmd/ownward-composition verify`、`gofmt`、`go mod verify`、`go vet ./...`、`go test ./...`、`go build ./...`、使用 `--embedding dist/isolated-vector-bundle` 输出至隔离目录的 `cmd/ownward-release --build`、5 个 Python `unittest` 发现目录及 `run.py check / self-check`）全部通过，且真实向量样本测试（`TestCurrentCollaborativeManifestVerifies`、`buildIsolatedRelease`、`TestManagedSelectedBundle`）实际执行非跳过（如实区分记录未在本机离线执行的 Linux/macOS CI 矩阵项及 Ubuntu 专属 `go test -race ./...`）；② 用上述隔离构建的**正式控制台发布包二进制**实测通过第 `6.3` 节遗忘全矩阵（正例 + `F1～F4`：真实 Windows 终端交互显示预览与核验码批准、非 TTY 重定向拒绝、CLI 立即退出零新请求下后台守护独立完成擦除且零弹窗、守护不可用保持 `proposed`、`proposed/declined` 全量 `rebuild` 保全、同备份双恢复跨实例拒绝）、持久跨资产更正屏障（`D1 / D2 / D3`）及 `v1 → v2` 全切点（区分 **`M0-a`** 仍为 `active-v1` 无候选且旧版可写、持锁清孤立日志，与 **`M0-b`［含候选创建前与创建后两时点］/`M1`/`M2`** 拦截旧版及 `--abort` 删候选恢复；`M3-a/b/c` 故障恢复；无回执 `deletion_epoch==0` 夹具退役旧组织；草稿导出后改库闭锁；`--new-system-id`；`protected/` vs `runtime/service.lock`）；③ 经 `codex-ownward-worker` 独立代码审查与正式发布包 CLI/MCP 冷执行验收通过，并在工作分支按功能不变量完成拆分提交。
  - **当前状态：** 已完成
  - **完成依据：** 核心与验收适配提交 `15c4dd3`、`d13f4c1`（组合身份 `e3538210ef50e21417e13438157a5489ee1fe4529a4a7c8b530d7f41051b60c4`）；隔离构建正式控制台候选包 `0.2.0-unit1-r10`（`366.74 MiB <= 384 MiB`，EXE SHA-256 `f18f212bffeab39f6fdf880e6f975368ade6242be2f936188e65e1a6fe0c0340`，PE CUI = `3`，冻结交接件已留存供单元二实库直开与备份恢复交接核验）；Windows `amd64` 本机全套离线门禁、真实向量单测非跳过、ConPTY `F1–F4`、`D1–D3`、`M0-a～M4` 及 `codex-ownward-worker` R10 独立代码审查与正式包冷验全部通过（`collab/threads/20261129-core-memory-convergence-a1f4/codex-unit1-r10-review.md`，`external_api_calls = 0`；Linux/macOS 远端跨平台 CI 矩阵与 Ubuntu 专属 `go test -race ./...` 在零推送离线边界下未在本机执行）。

- [x] **7. 执行单元二：落地唯一确定性前台写主链、`20,480 KiB` 配额与本地向量抢占调度、交付点递归组织重验及单轮直取/无状态导航闭环。**
  - [x] **门禁 A（开工实现前）：** 已重读《高效工作方法》，一次性核清唯一前台写主链与 `organization_execution` 未领取按需/已领取租约共存状态表、`client_operation_id` 跨纪元重放与单调用闪断重连边界、`20,480 KiB` 四分块配额与 `llama.go` 抢占队列、`AuthorizeDeliveryWithOrganizations` 递归闭包重验及 `ownward_search`（`48,000` 字符预算 + `srch1:`）/`nav3:` 零写游标契约，并在成批改码前与搭档对齐关键边界。
  - [x] **门禁 B（代码落定、转入构建与实测前）：** 已重读《高效工作方法》，完成单元二全量契约重封（`ec3049774db3f4f850fc730322712e8fbe96ba4995b2474aebf14aaffc1e84db`）、`gofmt`、`go mod verify`、`go vet ./...`、全仓 `go test ./...`（含真实向量包 `TestManagedSelectedBundle` 非跳过通过及 R2/R3/R4 全部反例回归）、`go build ./...`、5 个 Python `unittest` 目录（585 项）与 `run.py check / self-check`，并在隔离临时目录构建候选发布包 `0.2.0-unit2-r4`（EXE SHA-256 `f34a75fe8c45abe83459bc6d0c39039add457d2ffa82803185d72273d79a70d2`，`external_api_calls = 0`）。
  - [x] **门禁 C（反例返修前持续生效、达标收口时勾选）：** 已按《高效工作方法》从底层共享机制收敛 R1～R4 全部复核发现（含 CLI 委托首发前校验非零代次与断响应回退同键同代次对账、裸 HTTP 直连补身份与单元一 `deferred-v1` 回执摘要兼容、同时间边界租约到期自动唤醒与前台预算让渡后断点续接、当前页前 8 名直取与 `<= 256 KiB` 原位分块序列化缓冲及单条/多条续页 `<= 48,000` UTF-16 码元终检），获 `codex-ownward-worker` R4 独立代码审查与正式发布包冷验放行。
  - **交付成果与包含范围：**
    1. **唯一确定性前台写主链、有界写重试与无守护/无执行器接续（承接 `3.2 §2.3 & §3.1–3.2`）：** 彻底移除 `OWNWARD_DEFERRED_WRITE` 分支，使 `ownward_create / create_batch / update` 前台仅执行分块、显式关系与词法倒排提交并即刻返回 `MutationResult`（`0 ms` 词法立即可查）；实现可选显式 `client_operation_id`（CLI `--operation-id` / MCP 字段与 `_meta`）跨进程精确重放，及未传时单次调用内存 `op_id` 的 `mcp-http` 闪断重连（并发/先后同文新建互不碰撞）；落地守护内建 `<= 2` 条微批 `<= 320B` 本地向量工作器及无守护 CLI 直写后的三条确定性接续路径（下次守护启动扫描、`ownward maintain` 同步消费、无守护 CLI `ownward search` `<= 400 ms / 8 条` 有界追平），确保无外部语义执行器时原文读取、词法检索、显式更正、短文本本地向量与待办可见性完整闭环。
    2. **`20,480 KiB` 四分块配额与 `embedding/llama.go` 前台抢占/优雅退化（承接 `3.2 §3.2`）：** 改造 `internal/resourcebudget/budget.go` 实现 `AcquireBackground`（控制池 `4,096 KiB` + 开库常驻缓存 `4,224 KiB` + 后台硬子上限 `backgroundMax = 3,840 KiB`［含将 `streaming_rebuild.go` 工作区收敛为 `3,584 KiB`、`foregroundWaiters > 0` 即让渡］，恒留 `>= 8,320 KiB` 保障至少 2 个 `4,096 KiB` 前台 `ExecuteStream` 免竞争获批）；改造 `internal/embedding/llama.go` 用前台高优队列抢占后台 `<= 2` 条微批，并为热态查询向量设置 `450 ms` 子超时自动降级至确定性词法 + 显式/既有图检索（标记 `vector_degraded: true`）。
    3. **宿主交付点递归组织有效性重验（承接 `3.2 §3.3 & §4.2`）：** 在单元一已落地的持久 `source_epoch` 写入/失效/同步读取屏障之上，落地 `Store.AuthorizeDeliveryWithOrganizations(ctx, epochs, usedOrgIDs)`，在检索响应向宿主写出前于 `s.writeMu.Lock()` 内同时复核活动世代与全部已消费组织的递归 `organizationInputsCurrent`（当场拦截直接更正、两跳 `C qualifies D` 与单跳 `B` 子组织快照替换交错，丢弃旧缓冲重算）。
    4. **`ownward_search` 单轮可核验直取、`srch1:` 排序模式游标、零写库 `nav3:` 游标与知行契约对齐（承接 `3.2 §2.3 & §4.1–4.2`）：** 实现 `ownward_search` 四重门单轮直取（`<= 512` 字符且 `<= 1,536` 字节、无外联更正、复用 `writeInformation + writeReadBasisRange` 生成与 `ownward_read / check` 逐字符相等的 `basis`）、覆盖整份序列化输出的 `MaxSearchResponseChars = 48,000` 统一计量、最小 `<= 4,096` 字符定位卡（`has_unshown_clarifications: true`）及绑定库纪元与 `(retrieval_mode, vector_space_id, query_vector_sha256)` 的 `srch1:` 续页游标（纪元变化或向量可用性双向切换均返回 `ErrSearchSnapshotChanged`）；将 `ownward_navigate` 改为无状态签名压缩游标 `nav3:` 实现全部分支零 SQLite 写入；拆分 `ownward_semantic_work` 已有快照免写锁快路径并诚实标 `readOnlyHint: false`（仅 9 个零写工具标 `readOnlyHint: true`，全部单工具 `description` 控在 `120～420` 字符 `<= 2,048`）；升级 `internal/productrules` 为 `ownward.product-rules/v5`，重封 `current-collaborative.json` 并同步对齐受影响套件断言。
  - **依赖与隔离边界：** 承接单元一已提交基线，复用非受保护 `dist/isolated-vector-bundle/`；全程隔离目录 + 离线夹具，`external_api_calls = 0`。
  - **可判定完成条件：** ① 全部新增/变更契约完成重封（`ownward-composition verify`），本机 Windows `amd64` 离线执行项（`gofmt`、`go mod verify`、`go vet ./...`、`go test ./...`、`go build ./...`、隔离 `ownward-release --build`、5 个 Python `unittest` 目录及 `run.py check / self-check`，含真实向量样本测试非跳过）全部通过，并如实记录未在本机执行的跨平台 CI 矩阵项；② **跨单元 `v2` 原库直开与普通备份恢复双路径交接用例通过**（先用单元一发布产物新建 `v2` 库、写入有效独立组织与 `A` 依赖 `B` 的组织、再写入 `C qualifies B` 后导出普通 `.zip` 备份，随后用单元二发布产物分别核验：ⓐ **直接打开单元一原库**——不受更正影响的活动组织仍可用、失效摘要不可见、全部权威原文 100% 保全；ⓑ **在另一隔离目录 `restore` 普通备份**——组织重建前全部权威原文保全、词法立即可查、无继承的语义组织与依赖、存活资产正确登记 `semantic_jobs(reason='restored')`，且后续重新发布的组织遵守 `v2` 纪元合同），且第 `6.2` 节样本 `A / B / C` 与反例 `S1`、`S2`、双并发 `4 MiB` 流预算、200 条后台微批抢占、有界写重试与知行投影规则校验全部实测通过；③ 经 `codex-ownward-worker` 独立代码审查与真实 CLI/MCP 冷执行验收通过，并在工作分支完成本单元功能拆分提交。
  - **当前状态：** 已完成
  - **完成依据：** 核心功能与回归测试提交 `116da95`（组合身份 `ec3049774db3f4f850fc730322712e8fbe96ba4995b2474aebf14aaffc1e84db`）；隔离构建正式控制台候选包 `0.2.0-unit2-r4`（`366.99 MiB <= 384 MiB`，EXE SHA-256 `f34a75fe8c45abe83459bc6d0c39039add457d2ffa82803185d72273d79a70d2`）；Windows `amd64` 本机全套离线门禁、真实向量单测非跳过、单元一冻结产物 `f18f212b...` 原库直开 `ⓐ` 与普通 `.zip` 备份恢复 `ⓑ` 双路径交接、第 `6.2` 节样本 `A / B / C` 与反例 `S1 / S2`、双并发 `4 MiB` 流预算及 `codex-ownward-worker` R4 独立代码审查与正式发布包冷验全部通过（`external_api_calls = 0`；Linux/macOS 远端跨平台 CI 矩阵与 Ubuntu 专属 `go test -race ./...` 在零推送离线边界下未在本机执行）。

- [x] **8. 执行单元三：冻结候选发布包构建、`20,000` 条生产存储与资源门禁实测、两组离线预期对照全量取证、分层文档收敛与双盲终验合入本地 `develop`。**
  - [x] **门禁 A（开工实现前）：** 已重读《高效工作方法》、`maintain-project-docs` 与 `write-for-readers` 技能，一次性核清 `product_resource/verify.py` 冷启预置向量/混合检索断言与热态短文嵌入吞吐计量口径、最终候选 40 位提交 SHA 绑定要求、102 篇基线文档保留/改写精确清单（含从 Git 对象 `070a2ef` 取回进场前 `engineering-backlog.md` 四事项）及现行 `HEAD` / 历史 `e8b5af3` 双层链接静态核验规则，在稳定成批改完后再一次性执行重型构建与 `20,000` 条门禁。
  - [x] **门禁 B（代码落定、转入构建与实测前）：** 已重读《高效工作方法》，完成代码格式化、组合清单封签验真（`76517b8eca8e8930cc490ed819e4ce5badf01789946358959b619206af9408aa`）与定向回归校验后，一次性转入正式发布包构建与全套离线门禁实测。
  - [x] **门禁 C（反例返修前持续生效、达标收口时勾选）：** 已重读《高效工作方法》，经 `antigravity-ownward-worker` 与 `codex-ownward-worker` 双轮独立终审与正式发布包盲调冷执行验收（闭环 R1 检出的旧 `v1` 待修 `vector_filter` 向量块迁移接管缺陷后 R2 全过）确认全部完成条件达标、零未决缺口后勾选收口。
  - **交付成果与包含范围：**
    1. **资源适配器校准与冻结候选正式发布包构建（承接 `2.2 §4.1–4.2`、`3.2 §4.3 & §5.3`）：** 校准 `product_resource/verify.py` 对冷启混合首查（进程树含 `llama-server`、`signals` 含 `"semantic"`、`vector_degraded == false`）与短文档本地向量吞吐（`llama-server` 实际参与嵌入）的核验逻辑；复用非受保护 `dist/isolated-vector-bundle/` 在显式隔离输出目录运行 `cmd/ownward-release --build` 生成最终候选正式发布包（绝不覆盖工作区 `bin\ownward.exe` 或全局安装）。
    2. **`20,000` 条存储门禁、进程树资源门禁与第 `6.1 / 6.2` 节两组离线预期对照正式取证（承接 `3.2 §4.3 & §6.1–6.2`）：** 先做小样本耗时测算并设硬超时与 20 分钟自动兜底核查，在 `heavy` 资源槽保护下对最终候选发布包执行：① `cmd/ownward-production-storage`（`20,000` 条规模、`sqlite_format == 2`、`46` 张主库持久表、派生存储比 `<= 0.80`）；② `product_resource/verify.py`（安装包 `<= 384 MiB`、3 次冷启动混合首查 `p95 <= 3,500 ms`、热态查询 `p95 <= 600 ms`、短文嵌入 `<= 535 ms/条`、工作与静置进程树 RSS `<= 270 MiB`、静置 CPU `<= 0.1%`）；③ 第 `6.1` 节四组时延与防饥饿对照——严格按第 `3.2 §4.3 / §6.1` 口径分别核验 **第 1 组（冷启动 3 次独立混合首查 `p95 <= 3,500 ms` + 独立纯 CLI 无守护/无执行器冷目录 `create → search → read → maintain` 功能对照：紧随词法命中、读取原文、单次搜索 `400 ms / 8 条` 软时间窗与数量上限补齐待嵌短文及 `maintain` 完结）** 与 **第 2、3、4 三组热态组（热态空闲组、200 条后台推理抢占组、全量流式 `rebuild` 重叠并发组：三组热态中 `search`、`navigate`、`read` 在各组均分别独立采样 20 次且各自 `p95 <= 600 ms`，写入在热态空闲组 `p95 <= 150 ms`、并发组 `p95 <= 500 ms` 且 `20/20` 紧随词法 100% 命中）**——及第 `6.2` 节宿主实际可见文本全样本复核（全程 `external_api_calls = 0`）。
    3. **102 篇基线文档与根入口按职责边界一次性收敛（承接 `2.2 §4.3`）：** 严格遵循 `maintain-project-docs` 与 `write-for-readers` 技能：保持 4 篇顶层与起点文档（`vision.md`、`philosophy.md`、`evolution-direction.md`、`user-requirements-original.md`）、本任务文档第 `一～三` 节已定稿基线审查记录及 47 篇历史研究/事故/记录/既往任务文档原样不重写（仅在 `docs/tasks/owner-window.md` 顶部补充归档指向说明）；同步更新根 `README.md`、`docs/README.md`、`docs/architecture/*` 其余 3 篇、`docs/product/*` 6 篇（将 `cross-location-access.md` 远期有效设想并入 `future-capabilities.md` 后退出活跃需求入口）、`docs/delivery/*` 3 篇、`docs/modules/*` 13 篇（撤销 `modules/access/README.md` 现行模块地位并对齐 7 个核心模块契约）、`docs/workbench/engineering-backlog.md`（将已闭环的第 1、3 项归入已完成事项，修正第 2、4 项存活源码链接）及 `docs/engineering/*`、`docs/workbench/*` 中残留的已清退命令引用。
    4. **双盲终验、分支合入本地 `develop` 与临时现场收尾：** 由 `antigravity-ownward-worker` 与 `codex-ownward-worker` 对同一冻结候选基线分别执行独立终审与真实发布包 CLI/MCP 盲调冷执行验收；全部问题清零、门禁与最终待办勾选落盘提交后，以 `git merge --ff-only` 将 `feature/core-memory-foundation-convergence` 合入本地 `develop` 并删除临时功能分支（**严格不执行 `git push`**），清理全部隔离测试临时目录（含按需清理或说明保留的非受保护构建缓存）与资源租约，并在最终交付报告如实说明已按用户要求裁除、留待后续备妥额度时独立补跑的约 5% 线上外部付费模型批量评测边界，以及本机离线已执行项与未执行的跨平台远端 CI 矩阵项边界。
  - **依赖与隔离边界：** 承接单元二已提交基线，复用非受保护 `dist/isolated-vector-bundle/`；全部容量、资源与冷执行实测均在隔离临时目录运行，置空 `OWNWARD_ORGANIZATION_PROFILE` 并固定离线夹具，`external_api_calls = 0`；严禁触碰任何受保护目录及 `.tmp/resume-value-and-competitor-analysis.md`。
  - **可判定完成条件：** ① 在同一最终冻结提交上，正式发布包构建、`20,000` 条存储门禁、`product_resource/verify.py`、第 `6.1 / 6.2 / 6.3` 节全部离线对照，以及本机 Windows `amd64` 全套检查（`ownward-composition verify`、`gofmt`、`go mod verify`、`go vet ./...`、`go test ./...`、`go build ./...`、真实向量样本非跳过、5 个 Python `unittest` 目录、`run.py check / self-check`）100% 达标通过（跨平台 Linux/macOS 矩阵与 Ubuntu 专属 `go test -race ./...` 在零推送边界下单独如实记录）；② **分层文档链接与口径双重校验通过：** 所有**现行入口与操作/权威文档**（根 `README.md`、`docs/README.md`、活跃 `docs/{architecture,product,delivery,modules,engineering,workbench}/*` 及本文第 `四` 节实施记录）中的链接均在**最终 `HEAD` 树** 100% 有效解析且零引导用户运行已退役入口，所有**保留的历史材料与基线清盘记录**（47 篇历史文档、`user-requirements-original.md` 及本文第 `一～三` 节基线引用）中的历史路径均在其明确标注的**基线提交**（如本文基线 `git cat-file -e e8b5af3:<路径>` 或各历史文档所载提交）100% 可追溯解析；③ 双方独立终审与盲调冷执行验收均无未决缺口，本地 `develop` 已以 `--ff-only` 干净合入、工作区干净（仅保留未跟踪受保护忽略项）、`external_api_calls = 0`。
  - **当前状态：** 已完成
  - **完成依据：** 最终冻结候选提交 `2a9555336ad2177546beb791043cf3007e331a7b`（含 `054d532` 打包块成员回收原子退役、`3c1e231` 共享 MCP 控制描述符先写防竞态与 `2a95553` 旧 `v1` 待修 `vector_filter` 迁移接管修复；组合身份 `76517b8eca8e8930cc490ed819e4ce5badf01789946358959b619206af9408aa`，`ownward-composition verify` 通过）；同提交正式 Windows CUI 发布包（`367.221 MiB <= 384 MiB`，EXE SHA-256 `d29b4222e4bb5da2dcaa0d89bd91dbcae0fcfb7e061482865692cc45e8eca226`，PE 子系统 `3`）一次性全绿通过门禁 B（`UNIT3_FORMAL_GATES_ALL_GREEN`）：本机 Windows `amd64` 27 个 Go 测试包全绿、`go vet/build/mod verify`、`gofmt`、真实向量单测非跳过、6 个 Python `unittest` 目录与 `run.py check / self-check`、分层文档审计 `FULL_AUDIT_OK`（`active=56, untouched=50, hist_sec13=66`）；`20,000` 条生产存储门禁（`format=2`、`46` 张持久表、`live_assets`、`17` 个触发器、`1,249.53 MiB`、派生存储比 `0.720983 <= 0.80`）；`product_resource/verify.py` 8/8 通过（冷启动 p95 `1,960.4 ms <= 3,500 ms`、静置 `202.2 MiB / 0.0% CPU`、工作峰值 `203.3 MiB <= 270 MiB`、查询 p95 `169.8 ms <= 600 ms`、短文嵌入 `174.6 ms/条 <= 535 ms/条`）；第 `6.1` 节 20k 四组（G1 冷启 p95 `2,668.46 ms` + 无守护 CLI；G2 写 `89.03`/查 `558.25`/导 `70.11`/读 `21.55 ms`；G3 写 `132.36`/查 `364.51`/导 `138.08`/读 `50.85 ms`；G4 写 `150.62`/查 `311.62`/导 `128.52`/读 `85.57 ms`；三组热态 `20/20` 即时词法命中）与第 `6.2` 节宿主可见文本全样本（19 工具契约、样本 `A / B / C`、反例 `S1` 五页 100 条无重复与旧游标拒收，及定向日志中 `S1` 双向切换 / `S2` 两跳重验）全部通过；`antigravity-ownward-worker` 与 `codex-ownward-worker` 均完成针对 `2a95553` 的 R2 独立终审与正式发布包盲调冷执行验收（含 `6/6/0` 对照、`6/5/1` 历史切点迁移修复及去台账反例 fail-closed 拦截），零未决 `blocker/major`，全程 `external_api_calls = 0`；已按用户授权裁除约 5% 线上外部付费模型批量评测（留待备妥额度时独立补跑），Linux/macOS 跨平台矩阵与 Ubuntu 专属 `go test -race ./...` 在零推送离线边界下未在本机执行。
