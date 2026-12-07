# 项目文档

本目录分为**现行权威与工作依据**、**研究与选型依据**及**阶段任务与历史档案**三类；所有现行产品与架构契约均以当前第 1 层核心记忆引擎为准。

## 现行上位指引与核心架构

- [愿景](vision.md)：指导产品与架构的长期目标。
- [项目哲学](philosophy.md)：产品、架构与使用体验的长期取舍依据。
- [架构演进方向](architecture/evolution-direction.md)：指导全局结构划分与长期演进取舍。
- [产品需求](product/requirements.md)：产品判断的唯一权威；专题需求见[用户掌控信息](product/information-control.md)、[信息随用户变化](product/information-change.md)、[关联信息的可靠取用](product/related-information.md)与[长期能力渐进支持需求](product/future-capabilities.md)。
- [Ownward 架构概述](architecture/overview.md)：当前生产结构、运行机制、不变量与 `modules/` 七大核心模块契约的唯一总入口。
- [第一版交付定义](delivery/first-version-delivery-definition.md)：第一版范围、验收与结束条件的唯一依据。
- [验收体系](delivery/acceptance-system.md)：Ownward Acceptance Suite v1 与三层正式证据口径。
- [要什么](delivery/goal.md)：早期已封版的凝练目标摘要（保留原路径供根贡献指南与历史配置定位；范围演进处以现行第一～二层上位依据及[第一版交付定义](delivery/first-version-delivery-definition.md)为准）。

## 现行研发规范与工作台

- [开发规范](engineering/development-collaboration-guidelines.md) · [提交规范](engineering/commit-guidelines.md)
- [架构变更约束](engineering/architecture-change-rules.md)：跨组件契约、安全替换与制品、证据身份边界。
- [内核持续演进体系](engineering/kernel-evolution-system.md) · [最终测试资料准备与复用](engineering/final-test-preparation-reuse.md) · [信息使用能力的持续探索方法](engineering/information-use-exploration.md)
- [Antigravity高效工作方法](engineering/antigravity-gemini-4-carbon-high-efficiency.md) · [阶段式交付](engineering/staged-delivery.md) · [整轮耗时优化](engineering/latency-optimization.md)
- [协作体系设计方法](engineering/multi-agent-collaboration-design-method.md) · [临时资源收尾](engineering/temporary-resource-cleanup.md)
- [关键工作留痕](records/README.md)：只增不改的关键进展、决策与问题记录规则。
- `modules/`：按业务能力聚合并与生产代码同步维护的模块契约文档（经 [Ownward 架构概述](architecture/overview.md#模块设计入口) 进入）。
- `workbench/`：现行协作工作台，包含[项目演进待办](workbench/engineering-backlog.md)、[当前工作待办](workbench/work-todos.md)、[策略库](workbench/problem-solving-approaches.md)与[跨会话智能体协作体系](workbench/cross-session-collaboration.md)。

## 研究依据、阶段任务与历史档案（非现行契约边界）

- `origin/`：用户原始需求起点（[user-requirements-original.md](origin/user-requirements-original.md)）。
- `research/`：包含**现行选型与演进依据**（如支撑演进方向的[架构演进方向研究依据](research/architecture-direction-foundations.md)、锁定本地模型的[向量模型方案](research/vector-model-selection.md)、确立社区主基准的[第一版验收基线依据](research/first-version-benchmark-basis.md)）以及**历史专项实验与远期探索档案**（如界面与关系图交互研究、历史提示词与存入时延实验）。本目录提供论证、选型和实测依据，不替代 `product/`、`architecture/overview.md` 与 `modules/` 的现行契约。
- `tasks/`：当前活跃或保留外部引用的阶段任务——[信息删除能力优化](tasks/information-deletion-optimization.md)（**任务文档范本**）、[核心记忆地基收敛与架构重整](tasks/core-memory-foundation-convergence.md)与[LongMemEval‑S 社区基准迁移](tasks/longmemeval-s-community-benchmark.md)。
- `tasks/archive/`：**历史归档区**（仅供溯源审计，不作为当前待办或现行契约），按用途分为两类：
  - **内核历史版本结果档案**：[信息内核 V0 基线档案](tasks/archive/kernel-v0-baseline.md)与[信息内核 V1 候选档案（未晋升）](tasks/archive/kernel-v1-candidate.md)，完整保留原候选、二进制与证据身份。
  - **已结束阶段任务与历史设计来源**：历次已关闭的架构迁移、有界存储改造、内核迭代、质量与时延专项及早期窗口/控制工作包记录（保留当年实际验收范围与阶段限定）。
- `incidents/`：真实工程、评测与历史自主治理事故复盘及防复发原则（已退役治理机制的相关事故均已在文首标明退役状态）。
