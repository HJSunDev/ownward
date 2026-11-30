# 用户控制架构

实现[用户掌控信息](../../product/information-control.md)规定的本机双令牌隔离、可信交互式终端遗忘与备份恢复边界。全局定位与收敛裁决见[Ownward 架构概述](../../architecture/overview.md)与[核心记忆地基收敛任务](../../tasks/core-memory-foundation-convergence.md)。

## 实现入口

- [统一产品入口](../../../internal/informationcontrol/product.go)在请求准入、事务提交与对外交付点统一核验访问状态与删除屏障（`deletion_epoch`）。
- [共享回环守护发现](../../../cmd/ownward/shared_mcp.go)与[宿主连接器](../../../cmd/ownward/host_connector.go)管理 `mcp-service.json`（常规 `bearer_token`）与 `mcp-control.json`（本机控制 `control_token`）双令牌隔离；`ownward mcp` 全程仅读取 `bearer_token`，物理不加载控制令牌，无需预跑初始化命令或依赖宿主 MCP 表单弹窗。
- [本机控制与终端遗忘适配](../../../cmd/ownward/information_control.go)要求 `/__ownward/control/*`（`forget/inspect`、`forget/decide`、`backup`、`maintain`、`rebuild`）同时验证有效控制令牌，并在真实交互式终端（TTY）完成遗忘预览与核验码确认。
- [流式遗忘编排](../../../internal/core/streaming_forget.go)与[存储遗忘屏障及清理](../../../internal/boundedstore/forget.go)在单库 SQLite（`sqlite_format = 2`）中先原子提交停止使用屏障并同步推进受影响更正目标的 `source_epochs`，再由守护后台分批物理擦除正文、来源原件、派生索引、暂存文件及受控副本，全程零模型调用。

<a id="结构与共享边界"></a>
## 结构与共享边界

**认证与令牌隔离在本地接入层，删除屏障与实例秘密在唯一权威基座，派生失效与回收在信息内核。** 权限与有效性检查不依赖模型判断，也不在工具提示词中自建伪防线。

| 部分 | 职责 |
| --- | --- |
| 本地双令牌接入层 | 在 `<data-dir>/runtime/` 下以显式操作系统权限（POSIX 目录 `0700`/文件 `0600`，Windows 当前用户受保护 DACL，移除继承 ACE）隔离常规 `bearer_token` 与控制 `control_token`；拒绝跨源浏览器 `Origin` 请求。 |
| 用户控制编排 | 提供非破坏性遗忘提议（`ownward_forget_request`）、真实 TTY 确认裁决（`ownward forget --approve/--decline`）及状态查询（`ownward_forget_status`）。 |
| 权威控制基座 | 持久化 `SystemID`、每次建库/恢复独立生成的 `(instance_id, confirm_secret)`、`deletion_epoch`、统一 `forget_operations` 账本与 `controlled_copies` 受控副本台账。 |
| 内核与派生存储 | 在有效资产上执行读写检索，对进入 `cleaning / complete` 的资产零窗口阻断读取与提交，按持久生成依赖级联退役过期组织并物理擦除目标数据。 |

信息变化能力与用户控制共用同一套资产身份、修订、`source_epochs` 与停止使用屏障（见[信息变化架构](../information-change/README.md)），不维护第二套删除状态。能直接以同一操作系统用户读写数据目录或控制文件的本地程序属于部署信任边界；面向远期的跨设备多主体细粒度授权见[长期能力渐进支持需求](../../product/future-capabilities.md)。

## 操作面与令牌边界

| 操作面 | 允许的通道与令牌要求 |
| --- | --- |
| 搜索、导航、原文/原件与证据读取、来源核对（`ownward_check`）、状态查询、规则读取 | `ownward mcp`（`bearer_token`）或本机 CLI |
| 创建、批量创建、条件更新（含 `keep_original`）、语义待办领取与提交 | `ownward mcp`（`bearer_token`）或本机 CLI（新写操作回执统一归于 `local-v2` 域，避免与旧库历史主体串单） |
| 登记非删除遗忘提议（`ownward_forget_request`）、查询遗忘状态（`ownward_forget_status`） | `ownward mcp`（`bearer_token`）或本机 CLI；仅写入 `proposed` 提议并返回权威预览，目标资产保持 100% 可读可搜 |
| 批准或拒绝遗忘（`ownward forget --approve/--decline`）、导出备份（`backup`）、维护与全量重建（`maintain / rebuild`） | **仅限持有 `control_token` 的本机 CLI**（常规 `bearer_token` 请求一律返回 `403 Forbidden`；批准遗忘额外强制真实交互式 TTY） |

## 两阶段遗忘、守护接手与清理闭环

遗忘采用由 `forget_operations` 统一承载的可恢复状态机（存储态 `proposed → declined | cleaning → complete`，映射公共状态 `awaiting_owner_confirmation → declined | stopping → cleaning → completed`）：

1. **阶段一：纯提议与幂等核对（`ownward_forget_request`）。** 校验目标集合非空（单次最多 64 条）且每项 `(id, expected_revision)` 与当前存活资产精确匹配后，登记 `proposed` 记录并返回服务端生成的权威正文预览与 CLI 确认指令。对同 `<op_id>` 同参数的重复调用（无论处于 `proposed`、`declined`、`cleaning` 还是 `completed`）直接幂等返回当前真实回执；同 `<op_id>` 不同参数一律冲突拒绝。处于 `proposed` 或 `declined` 的资产在检索、读取及全量 `ownward rebuild` 下均保持 100% 完好。
2. **阶段二：后台守护接手前置核实与交互式 TTY 提交屏障（`ownward forget --approve`）。**
   - 终端强制检测真实交互式 TTY（拒绝管道与重定向输入），从服务端拉取目标真实正文预览并打印由 `HMAC(confirm_secret, instance_id || op_id || targets_digest)` 派生的短核验码，要求用户核对输入。
   - **守护接手硬前置：** 在向数据库提交不可逆 `CommitForget` 屏障之前，CLI 先验证或自动拉起后台 `ownward mcp-http` 守护就绪接手；若守护启动失败或目录锁被其他进程独占，绝不提交屏障，保持 `proposed` 状态并明确报告尚未执行。
   - **原子屏障与更正纪元同步推进：** 核验通过后，单写事务将操作置为 `cleaning`、递增 `deletion_epoch`，**并同步扫描被遗忘资产此前发出的全部 `qualifies=1` 显式更正边，当场递增受影响目标资产 `B` 的 `source_epochs(B)` 及登记 `invalidation_jobs`**，确保即使后台清理尚未运行，读路径与语义提交在 `0 ms` 即屏蔽依赖已撤除更正的过期组织。随后 CLI 立即退出返回，零阻塞用户终端。
3. **后台独立擦除与空闲退出门禁。** 接手的后台 `mcp-http` 守护按退避节奏分批擦除目标正文分块、`asset_originals`、词法倒排、向量、关系、暂存文件及屏障前创建的词法重建工作库；遇到短暂文件占用自动退避重试。只要存在未完成的 `cleaning` 遗忘，守护严禁因空闲超时提前退出，直至全部受控副本清净并在同一事务落盘 `state='complete' & status='completed'`。

<a id="清理覆盖与防复活"></a>
### 清理覆盖、迁移屏障与备份隔离

- **受控副本全覆盖屏障：** 只要 `controlled_copies`（在途备份/恢复快照）非空、`migrate.json` 或旧源目录 `stores/<source_id>` 尚未物理删净、或屏障前词法重建临时库尚存，`finishForget` 均保持 `cleaning` 而不提前报告 `completed`。
- **级联依赖精确失效：** 失效沿真实生成依赖（`dependencies` 中的候选与输入快照及 `source_epoch`）传播，仅退役实际依赖失效来源的派生组织并保留其他资产原文，不按主题相似性误删无关资产。
- **备份与双恢复跨实例隔离：** `ownward backup` 依据当前有效资产导出，已进入 `cleaning / complete` 的目标绝不进入新备份。每次 `ownward restore` 向空白目录恢复时，均无条件重新生成随机 `instance_id` 与 `confirm_secret` 并清空未决 `proposed` 提议——即便同一份 `.zip` 备份被恢复两次，旧提议与旧核验码在两个恢复实例间也确定性拒绝；对历史 `frozen / retired` 归档须显式传 `--new-system-id` 分叉新 `SystemID` 并清空原体系回执。
