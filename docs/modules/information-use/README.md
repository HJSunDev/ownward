# 信息使用协作

产品定位见[产品需求](../../product/requirements.md#信息使用能力)，运行职责及宿主适配见[Ownward 架构概述](../../architecture/overview.md#信息使用层的运行边界)。正式输入及中文对照见[正式流程提示词](prompts.md)。

<a id="处理方式"></a>
## 处理方式

外部智能体始终主导用户任务。信息使用层帮助智能体把用户目标、原文依据、未决关系和必要的条件结果组织到同一次交付中，代码负责材料准备、状态衔接与原样组合结果；不内置模型，不替智能体判断开放语义。

- **单轮可核验直取与多步深探协同（`ownward.product-rules/v5`）：** 当 `ownward_search` 命中的短小无歧义记录标明 `usable_directly: true` 时，响应已内联完整权威正文、`revision` 与逐字符同构的 `basis`，外部智能体可直接单轮采信而无需重复发起 `ownward_read`；凡 `usable_directly: false`（长文、排名靠后或附带外部 `clarifications` 更正）及 `ownward_navigate` 图导航结果均仅作定位线索，采信前必须经 `ownward_read`、`ownward_evidence_read` 或核对 `clarifications` 取得原文依据。
- **结构化深度取证：** 面对跨来源综合、消歧或条件冲突任务，先由外部智能只看原始需求明确最小取证计划（将未证实前提列为待核实问题），再结合初始线索与自主多步检索、分页续读（`srch1:`）、无状态关系导航（`nav3:`）及片段读取补齐证据，识别依据与未决关系后交付 `resolved / partial / undetermined` 主结果与 `conditional_results`。

<a id="宿主接入"></a>
## 宿主接入

<a id="可选快速取用与接续"></a>
### 可选快速取用与接续

明确来源或局部事实可在宿主已有任务中直接通过 `ownward_search`（含单轮直取）或 `ownward_read` 获取，省去独立需求准备步骤；综合、消歧、冲突及完整性判断直接采用深度流程。快速查找发现需要深入时，携带原始需求、已取得的权威原文及 `basis`、待补说明、可纠错笔记和累计用量平滑接续同一任务，不重置阅读预算、不重复已完成读取。

- **可移植 Python 组件（[ownward_information_use.py](../../../integrations/python/ownward_information_use.py)）：** 运行在宿主侧，`UseSession(task, host, invoke, context=...)` 提供 `run('quick')`、`run('deep')`、`checkpoint()` 与 `restore()`（检查点存于宿主私有任务空间，`<= 8 MiB`，恢复前批量调用 `ownward_check` 核对所持 `basis`，自动剔除已变化、不可用或未核实的材料及依赖笔记）。
- **Codex 连接器快慢取用（`OWNWARD_INFORMATION_USE_PATHS=v1`）：** 显式设置该环境变量时，连接器在初始化指令中注入统一快慢取用契约并暴露按需领办工具 `ownward_organize(id)`——当任务确需某份尚未完成语义组织的资料时，领取租约并将组织材料交回当前智能体完成 `ownward_semantic_submit`（已有持有者时返回接续状态而不抢占凭据；恢复预算耗尽时返回 `restore_organization_execution` 及原因）。取消该变量并重连即恢复默认入口，已存资料与有效组织保持不变。

| 入口 | 用途 |
| --- | --- |
| `FRAME`、`FRAME_SCHEMA`、`task_contract(frame)` | 独立准备最小取证计划，将计划和固定结果结构交给外部智能。 |
| `PATH_INSTRUCTIONS`、`UseSession` | 可选的快慢取证契约及可信宿主任务交接；原深度入口保持不变。 |
| `EvidenceToolSession(host, read_limit)` | 将宿主的受控取证会话呈现为短引用和批读接口；底层保留逐条已观察引用及预算校验。 |
| `initial_context(query, call)` | 以原始需求准备初始线索，返回可直接交给智能体的材料。 |
| `check_materials(materials, call)`、`reuse_context(materials, call)` | 接续前调用 `ownward_check` 批量核对来源 `basis`，零模型、零改写返回可附入下一轮任务的核对上下文。 |
| `OFFER`、`RESPONSE`、`finish(response)`、`respond`、`complete`、`reconsider` | 保留标准结构化交付、双阶段响应与中断工作接续入口。 |

## 执行、恢复与旧材料核对

- **有界恢复：** 轻量宿主在确定请求尚未发出时于同一活跃作用域续接尝试；流式或格式异常按已验证完整字段局部恢复，不截断正常推理或降低模型档位。[公共模拟转接](../../../benchmarks/support/information_use_flow.py)供离线关卡与正式套件共用，仅连接内核 MCP 不会隐式篡改宿主自有循环。
- **旧材料接续：** 宿主保留实际取得（含 `usable_directly: true` 搜索直取与显式读取）的 `basis`，在恢复或再次使用前按[信息变化架构](../information-change/README.md#宿主如何沿用材料)核对变化；Windows Codex 插件通过原生 Hook 自动维护有界工作集完成衔接。

## 验证依据

历史探索与质量归因见[历史排查与探索](../../research/four-package-quality.md)、[当前版本质量改进](../../tasks/archive/task-quality-improvement.md)、[低等待探索记录](../../research/low-latency-exploration.md)与[多阶段实现记录](../../research/information-use-multistage.md)。不同宿主须分别按真实可见文本与工具契约核验实际效果，不将离线回放冒充线上真模成绩。
