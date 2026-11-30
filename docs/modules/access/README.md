# 接入与部署迁移架构（已退出活跃模块基线）

> **状态说明（2026-11）：** 经[核心记忆地基收敛与架构重整](../../tasks/core-memory-foundation-convergence.md)裁决，第 3 层浏览器物主窗口、限域草稿协作、多主体审批队列及第 4 层远程 TLS 托管服务与在线跨主机交接已从当前核心记忆引擎清退，本目录不再作为现行生产模块权威。远期跨设备受控共享与可视化文稿空间设想已归入[长期能力渐进支持需求（F08、F09）](../../product/future-capabilities.md)。

现行第 1 层核心记忆引擎的本地接入、幂等重试与存储迁移契约分别由以下权威文档维护：

<a id="与工作包一三的共享契约"></a>
- **本机免配置直连与双令牌隔离边界：** `ownward mcp` stdio 连接器与同目录单实例回环 `ownward mcp-http`（`mcp-service.json` 常规 `bearer_token` vs `mcp-control.json` 本机控制 `control_token`）及 CLI 在线透明委托见[Ownward 架构概述·运行与部署](../../architecture/overview.md#运行与部署)与[用户控制架构](../information-control/README.md)。

<a id="断线与重复提交"></a>
- **有界写重试与操作回执去重：** 显式 `client_operation_id` 跨进程持久重放及单次调用内回环闪断对账在同一 SQLite 写事务（`operation_receipts`）内完成，见[有界内存的持久化存储与检索设计](../storage/bounded-runtime-design.md)。

<a id="计划性迁移"></a>
<a id="用户控制与迁移的先后"></a>
- **单目录存储格式迁移与备份恢复：** 跨存储格式升级（`v1 → v2`）由独占锁命令 `ownward migrate` 在候选前隔离屏障（`migrating-v2`）下写时复制完成，在源副本彻底物理擦除前严禁将任何在途遗忘标为 `complete`；跨环境资产搬迁由独立 `ownward backup / restore` 承载，见[原文存入、组织与派生数据](../storage/ingestion-and-derived-data.md)。
