# 用户控制架构

[用户掌控信息](../../product/information-control.md)规定操作边界。[统一产品入口](../../../internal/informationcontrol/product.go)和[流式执行内核](../../../internal/core/streaming_lifecycle.go)将用户选择落到同一权威存储。

<a id="结构与共享边界"></a>
## 连接和权限

普通智能体通过 `ownward mcp` 使用读写和维护工具。语义工作者通过 `--role semantic-worker` 取得独立工作面板。命令行通过[回环服务](../../../cmd/ownward/information_control.go)执行受控运维。在线委托核对服务版本、组合与目录身份，运维权限与普通连接权限分开。离线操作持有目录独占锁。服务描述仅对当前操作系统用户开放，运行凭据不写入对话或备份。

## 选择与目标相称的操作

| 目的 | 操作 | 前提与结果 |
| --- | --- | --- |
| 减少泛查干扰 | `ownward_curate` 的 `quiet`、`normal` | 保留原文及精确查找能力 |
| 暂时移出 | `remove` | 保留原文、修订及找回路径。通过归档检索核对当次 `archive_op` |
| 恢复 | `restore` | 按 ID、`expected_revision` 和 `expected_archive_op` 检查同一次移出 |
| 永久擦除 | `ownward_purge` 的 `execute` | 仅在用户明确要求时提交。检查身份、版本、状态与范围，保存 `operation_id` |
| 查询清理进度 | `ownward_purge` 的 `status` | 只提交操作号。仅 `completed` 表示已结案 |

全文或局部修订和补充更正见[信息变化](../information-change/README.md)。修订不承诺清除历史残留。永久擦除必须区分以下范围。

- `asset` 清除整项资料，包括留存原件。
- `history` 保留现行正文，永久清除通过 `keep_original` 留下的原件及旧版残余。无留存原件时仍可清理旧版残余。用户还需保留原件时禁止选择此范围。
- `span_redact` 清除明确指定的片段。涉及留存原件时先读原件，核对 `original_ref` 与两个版本的匹配范围。歧义、范围冲突或版本变化均须重新取证。

<a id="清理覆盖与防复活"></a>
## 从停止使用到物理结案

1. [生命周期事务](../../../internal/boundedstore/lifecycle.go)按操作身份核对重试，原子设立停止使用屏障，更新受影响的来源纪元，并标记待清理内容。相关旧版本不能继续读取或发布。屏障已经生效时，返回 `cleaning` 仍表示清理未完成。
2. [交付登记](../../../internal/boundedstore/delivery_leases.go)区分排队输入、构造中资料与已准入副本。服务和连接器分别保护持有的材料。有资料的响应在传输前复验直接及递归依赖。纯状态回执在末跳核对原访问身份，正常结束、失败、重试、断流都须归还实际副本。仅凭超时不能推定持有者已经退出。
3. [后台维护](../../../internal/boundedstore/maintenance.go)清除相关载荷、派生数据、索引及受控临时副本。计算占用、关闭失败和重启恢复按真实目标复核。未交付也未参与结果的候选不能阻碍其他目标。最后相关副本释放后才能结案。
4. [备份与恢复](../../../internal/boundedstore/deployment_archive.go)保留权威资产及必要控制事实。恢复目标须为空目录，实例和运行凭据独立。已导出并交给用户的备份另行管理。
