# 架构与工程待办

本文件动态维护当前架构与工程实现的待收敛短板。新增事项登记在“当前待办”下并按优先级从高到低排列，绑定源码事实、影响边界与目标结果条件；闭环后精简归入文末“已完成事项”。

## 当前待办

- [ ] **1（原第 2 项）. 补齐存量本地资料无感摄入通路与原始文档、多模态证据无损保留能力。** 当前核心资产契约与 MCP 写入接口仅接受纯文本流式输入（见 [server.go](../../internal/adapter/mcpserver/server.go)），存储层虽已保留 `asset_originals` 与 `KeepOriginal` 来源原件接缝（见 [originals.go](../../internal/boundedstore/originals.go)），但尚未提供面向本地既有文档目录、常用办公/PDF 格式或多模态文件的低摩擦批量摄入器（第 2 层能力）。新用户面对空库冷启动成本较高，且将含图表、版式或音画细节的原始材料单向转述为纯文本入库会造成信息损失，对应[愿景](../vision.md)“释放人类生产力”、[架构演进方向](../architecture/evolution-direction.md)“长期信息资产与可重建的组织表示分离”及长期需求 [F05–F07](../product/future-capabilities.md)。目标是在不侵入核心存储事务的前提下，以外层摄入器打通本地存量资料低摩擦批量摄入闭环，无损保存、导出与恢复原始文件及多模态证据，并将提取文本与派生理解精确关联回原始来源位置。

- [ ] **2（原第 4 项）. 面向远期多设备与跨平台宿主扩展低门槛受控共享及对等宿主自动接续。** 当前版本聚焦单机同 OS 用户核心记忆引擎（见 [Ownward 架构概述](../architecture/overview.md)），跨地点远程托管与多设备交接已退出第 1 层范围归入长期需求 [F08–F09](../product/future-capabilities.md)，同时自动来源变化核对 Hook 插件与受管子进程内核级退出联动（Job Object）目前仅在 Windows + Codex 宿主组合提供原生封装（见 [codexplugin](../../internal/codexplugin/plugin.go)）。普通用户在多台设备或移动场景间切换时仍缺少免复杂网络运维的受控共享入口，macOS / Linux 及异构智能体宿主也待补齐对等的宿主侧自动核对包装。目标是在后续外层演进中保持唯一活动权威与安全边界，提供低门槛跨设备安全配对与受控位置交接，并按统一契约扩展跨平台异构宿主的自动接续体验。

---

## 已完成事项

- **清退非生产双轨遗留代码与失效工具（`2026-11-19`）**：移除已脱离生产路径的旧内存核心 `core.Service`、平文件日志/索引（`assetlog`、`derived.Store`）及 SQLite 化前的生命周期工具，全仓统一收敛至 `core.StreamingAssets` 与 `boundedstore` 有界 SQLite 单轨主链。
- **解耦发布组件审计身份与持久化数据契约（`2026-11-22`）**：分离发布组件内容审计与持久化数据兼容契约，使不改变数据格式的接入或规则演进可直接打开存量库，并建立可续接并发追平的流式派生重建机制（早期双副本在线升级路径后于 `2026-11-30` 收敛为单目录独占 `ownward migrate`）。
- **精简有界 SQLite 派生存储开销并重校完整交付容量基线（`2026-11-23`）**：完成派生存储紧凑整型组织映射、压实头部与 `16 KiB` 页对齐两级向量筛选页改造（`derived_layout = 1`），确立覆盖多页分裂、满向量块/尾块及 3 层 B 树稳态的 `20,000` 条生产容量门禁（真实文档分布下派生存储比约 `0.72`，上限 `0.80`，见[生产存储验收入口](../../cmd/ownward-production-storage/main.go)）。
- **解除信息写入对前台同步组织的强耦合与本地向量抢占调度收敛（`2026-11-30`，原待办第 1 项）**：废除双轨环境变量分支，落地唯一确定性前台写主链（`Store.Publish` 分块正文、显式关系与词法倒排单事务提交，`0 ms` 词法立即可查），解耦 `<= 2` 条后台微批与三条无守护短文本本地向量接续路径，完成 `20,480 KiB` 四分块预算证明、`llama.go` 前台高优抢占及 `ownward_search` `<= 48,000` 字符单轮可核验直取（`usable_directly`）与交付点递归组织重验（见 [streaming_short_vectors.go](../../internal/core/streaming_short_vectors.go)、[streaming_search.go](../../internal/core/streaming_search.go) 与[核心记忆地基收敛任务](../tasks/core-memory-foundation-convergence.md)）。
- **落地免 `setup` 双令牌本机直连、标准 `capabilities: {}` 宿主兼容与通用可信 TTY 遗忘闭环（`2026-11-30`，原待办第 3 项）**：清退第 3/4 层多主体审批队列、DPAPI/MCP Elicitation 弹窗依赖与浏览器物主窗口，建立由 POSIX `0700/0600` 与 Windows 当前用户受保护 DACL 隔离的 `mcp-service.json(bearer_token)` / `mcp-control.json(control_token)` 双令牌本机回环守护、支持守护自动接手后台收口的跨终端通用交互式 TTY `ownward forget --approve/--decline` 及 `SQLiteFormat = 2` 七切点 `ownward migrate`（见 [shared_mcp.go](../../cmd/ownward/shared_mcp.go)、[information_control.go](../../cmd/ownward/information_control.go) 与[核心记忆地基收敛任务](../tasks/core-memory-foundation-convergence.md)）。
