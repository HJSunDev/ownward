# 产品能力差距分析

> **定位与历史基线说明（2026-11）：** 本文保留 2026-09-10 基于早期提交 `57b2842` 形成的跨设备共享与控制能力差距分析。经[核心记忆地基收敛与架构重整](../tasks/core-memory-foundation-convergence.md)裁决，当前版本聚焦打穿第 1 层核心记忆引擎（现行全局结构见[Ownward 架构概述](../architecture/overview.md)），跨地点远程托管、多主体审批与计划性位置交接已归入[长期能力渐进支持需求](../product/future-capabilities.md)（F08）作为远期演进参考。

本文记录产品定位与跨设备使用能力之间的差距判断；现行产品要求以[产品需求](../product/requirements.md)为准，完成标准以[第一版交付定义](../delivery/first-version-delivery-definition.md)为准，早期工作包过程记录见[工作包待办](../tasks/archive/information-control-and-change.md)。

## 产品目标与核心体验

**用户只维护一份属于自己的活动信息体系，自主选择部署位置；不同地点、不同形态的智能体经授权共同使用和补充同一份信息。** 价值在于让个人信息持续属于用户、供智能体共同使用，而不依赖某个设备或智能体持有另一份私有真相。

远期跨设备接入的目标体验是：**“让这个智能体连接我的 Ownward。”** 接入准备由 Ownward 与宿主协作完成，用户只决定它是谁、允许做什么；已明确的同一决定不重复确认，不要求用户理解协议、交付凭据或管理副本。

## 长期判断

以下判断作为远期跨设备能力演进的依据，不代表当前第 1 层核心记忆引擎已开放远程网络监听：

| 判断 | 必须保住的产品价值与依据 |
| --- | --- |
| 唯一体系、共同使用一致 | 各智能体在授权范围内使用同一权威及有效版本；并发修改不能丢失已经接受的更新，不要求用户维护多份信息或做多端同步。见[长期能力渐进支持需求](../product/future-capabilities.md)。 |
| 部署位置自由 | 产品定义不绑定桌面、云端或某类设备；未来演进跨位置交接时须延续信息身份、控制权与使用关系，可达性是部署条件而非产品身份。见[架构演进方向](../architecture/evolution-direction.md)。 |
| 任意形态共享同一产品 | 软件智能体、机器人、车辆、无人机及未来形态遵循同一产品关系；新增外层接入适配不应要求改造资产或内核语义。见[Ownward 架构概述](../architecture/overview.md)。 |
| 用户参与最少、权限清楚可控 | 技术准备由系统承担；普通智能体使用权与破坏性控制权严格隔离，不可逆遗忘须经用户可信确认。见[用户掌控信息](../product/information-control.md)。 |

共同访问不等于外部缓存自动更新：已交付材料在交接、恢复或再次使用时如何核对变化，由[信息随用户变化](../product/information-change.md)与[信息变化架构](../modules/information-change/README.md)负责。

## 历史基线审查记录（2026-09-10，基线提交 `57b2842`）

以下表格记录 `57b2842` 历史快照下的本机实现特征与面向远期跨地点扩展的设计边界（表内代码路径均指代 `57b2842` 历史快照标识，现行实现入口以 `cmd/ownward/main.go`、`internal/boundedstore/` 与 `internal/informationcontrol/` 为准）：

| 使用场景与历史基线观察 | `57b2842` 历史源码位置 | 长期架构边界结论 |
| --- | --- | --- |
| 回环服务监听与连接描述均拒绝非回环地址。 | `cmd/ownward/main.go`（`runHTTPMCP`）；`cmd/ownward/shared_mcp.go`（`readSharedMCPDescriptor`） | 保持本机回环隔离与双令牌边界；未来若在外层扩展远程网关，绝不能直接放开本机控制端点。 |
| 本机客户端按二进制、目录与组合身份校验并连接共享服务。 | `cmd/ownward/main.go`；`internal/assembly/assembly.go`；`cmd/ownward/shared_mcp.go` | 本机共享单写者服务保留；未来远端轻量客户端不应在远端私自新建第二个可写资产库。 |
| 同机客户端名称仅用于展示，不构成跨设备唯一身份。 | `cmd/ownward/host_connector.go`；历史 `internal/adapter/localowner/vault.go` | 本机同 OS 用户采用文件权限/DACL 双令牌隔离；未来跨设备多主体须在外层独立绑定主体凭据。 |
| 破坏性控制动作不能仅凭模型参数或远端自称已获同意执行。 | `cmd/ownward/information_control.go`；`cmd/ownward/host_connector.go` | 现行本机采用 `control_token` + 真实交互式 TTY 核验码确认遗忘；未来跨设备控制同样须经独立可信确认通道。 |
| 写入成功但响应中断时需要幂等去重保护，避免盲目重试重复建项。 | `internal/contract/product.go`（`CreateInput`）；历史 `internal/core/service.go` | 已在现行 `boundedstore` 单写事务内落地 `operation_receipts`（显式 `client_operation_id` 与单次调用闪断对账）。 |
| 普通备份剥离活动凭据与可重建语义世代，恢复时重置实例确认秘密。 | 现行 [备份与恢复](../../internal/boundedstore/deployment_archive.go)（历史 `internal/authoritysubstrate/backup.go`） | 保持普通备份作为安全历史资产快照的定位，不与未来在线位置交接混同。 |
| 目录文件锁（`assets/.ownward.lock`）仅约束同一物理存储目录。 | 现行 [部署锁](../../internal/boundedstore/deployment.go)（历史 `internal/assetlog/store.go`）；[控制契约](../../internal/contract/control.go) | 单机升级迁移通过持锁与 `migrating-v2` 隔离标记保证唯一活动权威；未来跨机交接须先耐久退役源实例再激活目标。 |
| 并发变更、遗忘与派生重建期间须严守来源有效性与删除屏障。 | [用户控制](../../internal/informationcontrol/product.go)；[遗忘清理](../../internal/boundedstore/forget.go)；[组织有效性](../../internal/boundedstore/organization.go) | 已在现行内核落地持久 `source_epoch` 三端屏障、交付点递归 `AuthorizeDeliveryWithOrganizations` 与受控副本清理屏障。 |

## 证据复用边界

本机回环隔离、并发共享连接、有界流式备份恢复、单目录 `v1 → v2` 全切点迁移与可信 TTY 遗忘回归均由现行 [cmd/ownward 测试集](../../cmd/ownward/main_test.go) 与 [宿主连接器测试集](../../cmd/ownward/host_connector_test.go) 持续验证；这些本机证据支撑第 1 层核心记忆引擎交付，不外推为跨公网多设备实测结论。
