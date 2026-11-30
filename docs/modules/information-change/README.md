# 信息变化架构

产品行为以[信息随用户变化](../../product/information-change.md)为准；本文规定当前核心记忆引擎中的实现契约。全局结构见[Ownward 架构概述](../../architecture/overview.md)。

## 核心选择

**变化含义留在用户权威资产中，来源是否变化与派生组织是否仍有效由内核确定性能力核对，何时核对及如何继续任务由外部智能体与宿主协作完成。** 沿用单写事务条件更新、`qualifies` 明确关系、同构 `basis` 与持久 `source_epoch` 屏障，不新建独立时态数据库或串行模型复核链。

| 层次 | 职责 |
| --- | --- |
| 外部智能体 | 理解更正、现实变化和适用条件，形成忠实保存内容；评估当前任务所需依据，针对变化重新判断。 |
| 宿主适配 | 保留材料与 `basis` 对应关系，在会话恢复或再次使用前调用 `ownward_check` 核对并将状态带回原任务。 |
| 统一产品能力 | 在单轮直取（`usable_directly: true`）、全文读取与片段读取中交付逐字符同构的 `basis` 及 `clarifications`，执行对外交付前递归有效性重验。 |
| 权威基座与信息内核 | 保持资产身份、预期版本条件提交、可选来源原件留存（`keep_original`）与 `source_epochs` 级联失效屏障。 |

## 变化如何保存

1. 智能体先读取相关原文及当前版本，再按 `ExpectedRevision` 条件提交更新（冲突时重新读取处理，拒绝静默覆盖）。当原始文本需作为来源证据留底核对时，可在 `ownward_update`（或 CLI `ownward update --keep-original`）传入可选 `keep_original: true`（实现见 [originals.go](../../../internal/boundedstore/originals.go)），在更新当前正文的同时无损保留原件供 `read_original` 读取，并与所属资产共享同一遗忘清理屏障。
2. 前台写入在单写短事务 `Store.Publish` 内原子提交正文分块、显式关系、词法统计、受影响目标的 `source_epochs` 递增、`invalidation_jobs` 与幂等回执（支持显式 `client_operation_id` 跨进程重放），`0 ms` 立即生效返回，不在前台等待模型推理。

<a id="明确更正随来源交付"></a>
### 明确更正随来源交付与搜索防误导

更正统一使用 `ExplicitRelation` 的 `qualifies` 关系：目标为受说明影响的原资产，来源为保存说明的资产（支持另存说明或同资产 `$self` + 原文 `selector` 精确消歧定位）。

- **搜索单轮直取强制拦截外部更正：** `ownward_search` 仅在命中正文短小（`<= 512` 字符且 `<= 1,536` UTF-8 字节）、排名前 8 且经 `VisitQualifiers` 核实**零外部更正**（无更正，或全部为同资产内已完整覆盖的自说明）时才允许标记 `usable_directly: true`；**一旦存在任何外部 `qualifies` 更正，强制置 `usable_directly: false` 并内联输出 `clarifications`（超多更正无法塞入预算时置 `has_unshown_clarifications: true`）**，从协议层杜绝过期旧记录在首轮搜索中被直接当作有效事实采信。
- **全文与片段读取一致暴露说明：** `ownward_read` 与 `ownward_evidence_read` 均返回完整 `clarifications` 定位与 `covered` 覆盖标记，与相关度排序无关。
- **跨资产全依赖与交付点递归重验（`AuthorizeDeliveryWithOrganizations`）：** 新建/修改 `C qualifies B` 或 `CommitForget(C)` 撤除更正均在同一写事务推进 `source_epochs(B)`；不仅预检、发布事务与同步读路径核验 `source_epoch`，`ownward_search` 与 `ownward_navigate` 在内部缓冲构造完毕、向宿主写出任何字节前，还在写互斥序列化点执行 `Store.AuthorizeDeliveryWithOrganizations(ctx, epochs, usedOrgIDs)`——同步复核直接资产纪元及全部已采用派生组织的递归依赖闭包 `organizationInputsCurrent`（一次拦截直接更正、两跳 `C qualifies D` 传递更正及子组织快照替换交错），失效即丢弃旧缓冲重算。

### 相对时间保持原意

智能体保存含相对时间的内容时，将来源已知的表达时点及必要时区写入来源说明或正文并保留原表达；未知时保持未知，不用入库、编辑或 Hook 执行时间猜补。

## 可携带的同构依据与按需核对契约

`ownward_read`、`ownward_evidence_read` 与 `ownward_search`（当 `usable_directly == true` 时）共用同一套规范指纹与范围编码（`writeInformation` + `writeReadBasisRange`），生成逐字符相等的不透明 `basis` 引用，同时绑定体系身份、资产身份、修订、完整资产内容指纹及直接说明集合指纹（说明的新增、修改或遗忘撤除即使未改动目标正文，也会使所持 `basis` 变为 `changed`）。

`ownward_check` 批量接收所持 `basis`，零模型、零全库扫描返回逐项状态：

| 结果 | 准确含义 | 后续处理 |
| --- | --- | --- |
| `unchanged` | 来源在核对时刻仍与所持依据一致。 | 可直接复用已有原文；当前适用性与是否有新增独立线索仍由智能体判断。 |
| `changed` | 来源仍可读，但版本、正文或直接 `qualifies` 说明集合已变化。 | 返回变化来源及说明定位；补读受影响来源与相关说明。 |
| `unavailable` | 来源已被遗忘或当前不可取得。 | 立即停止依赖该材料，不返回旧正文。 |
| `unverifiable` | 引用缺失、格式无效或不属于当前体系身份。 | 重新检索读取，绝不把未知当作未变化。 |

<a id="宿主如何沿用材料"></a>
## 宿主如何沿用材料

```mermaid
flowchart LR
    A[重新使用已有材料] --> B[宿主调用 ownward_check 核对 basis]
    B --> C[unchanged：复用原文]
    B --> D[changed：补读受影响原文与说明]
    B --> E[unavailable / unverifiable：停止作为当前依据]
    C --> F[外部智能体继续原任务]
    D --> F
    E --> F
```

<a id="自动核对的材料工作集"></a>
### 自动核对的材料工作集

宿主侧自动核对维护**有容量上限且会退出的近期材料工作集**（32 条引用、64 KiB 元数据、8 轮未使用保留窗口）：实际读取或显式核对刷新使用顺序，自动 Hook 检查不续期；超容量或超窗口自动淘汰，再次使用时重新核对，确保长对话与上下文压缩后核对开销恒定有界。

<a id="不同宿主的接入"></a>
### 不同宿主的接入

- **标准 MCP 宿主（通用）：** 连接 `ownward mcp` 后直接依据 `ownward.product-rules/v5` 与 `ownward_check` 按需核对所持 `basis`，无任何宿主私有能力门槛。
- **Windows Codex 原生插件（自动接续）：** 随 Windows 发布包交付（安装方式见[项目使用说明](../../../README.md#codex-integration)），通过原生 `PostToolUse`、`SessionStart`、`UserPromptSubmit` 等 Hook 调用连接器侧 `ownward_host_event` 自动维护有界工作集并在新一轮任务或恢复前注入核对结果，按会话与体系隔离缓存于本地用户目录，零复制原文、零额外模型调用。

<a id="可选组织执行器"></a>
### 可选组织执行器

当前默认前台写主链已对所有客户端统一为**瞬时确定性落盘**（无需任何环境变量开关即可 `0 ms` 词法可查，随包本地 CPU 运行时自动在后台以 `<= 2` 条微批补齐短文本向量）。在此之上：

- 设置 `OWNWARD_INFORMATION_USE_PATHS=v1` 可为连接器追加快慢取用与按需领办 `ownward_organize(id)` 规则（见[信息使用协作](../information-use/README.md#可选快速取用与接续)）。
- 在 Windows Codex 环境下，可通过 `OWNWARD_ORGANIZATION_PROFILE` 指定本机 JSON 配置文件启用受管后台 Codex App Server 语义组织执行器（实现入口：[organization_host.go](../../../cmd/ownward/organization_host.go)、[organization.go](../../../internal/codexplugin/organization.go)），在独立内存硬上限（`64～2048 MiB` 且保留系统空闲余量）、超时（`<= 1800s`）、提交次数与重试预算约束下于前台空闲时消费 `ownward_semantic_jobs`（仅暴露 `ownward_semantic_submit`，零 Shell 或管理权限）。未配置该项时，所有核心读写、词法、显式更正与本地短向量均零外部 API 独立运行。

## 与已有能力共同工作

| 条件 | 必须保持的行为 |
| --- | --- |
| 普通重启与单目录 `v1 → v2` 迁移 | `SystemID` 与资产修订指纹保持连续，既有 `basis` 继续有效可核对。 |
| 历史备份恢复（`ownward restore`） | 相同修订号但不同分支正文的资产因内容指纹不同仍准确识别为 `changed`；分叉新身份（`--new-system-id`）的实例使旧体系 `basis` 返回 `unverifiable`。 |
| 遗忘与派生流式重建 | 已进入删除屏障的资料立即返回 `unavailable`；`ownward rebuild` 重建派生索引期间不改变权威资产指纹，绝不返回虚假 `unchanged`。 |
