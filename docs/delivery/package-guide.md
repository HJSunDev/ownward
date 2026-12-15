# Ownward 使用指南 · User guide

[中文](#zh) · [English](#en) · [命令行 / CLI](#cli)

<a id="zh"></a>
## 在自己的电脑上使用

把整个程序包放在固定位置，保留程序旁的 `embedding/` 目录。在智能体应用中添加一个本地 MCP 服务，传输方式选择 **stdio**。

| 字段 | 填写内容 |
| --- | --- |
| 服务名 | `ownward` |
| 程序 | `bin/ownward` 的绝对路径，Windows 用 `bin/ownward.exe` |
| 参数 | 依次填 `mcp`、`--data-dir` 和资料目录的绝对路径，分成三项 |

首次试用请选独立的空目录。日常资料和备份放在源码与程序包之外。资料目录优先取 `--data-dir`，其次取 `OWNWARD_DATA_DIR`，均未设置时使用当前系统账户的默认目录。

应用首次连接时会在本机启动服务。同一账户下，指向同一目录的会话共用资料、写入服务和本地向量模型。请只接入可信的应用。接入的智能体可以读写和擦除资料，也可能将读取的内容发给它使用的模型服务。

请智能体调用 `ownward_rules`。能读到规则后，让它用 Ownward 记下“展览交接时请带两份纸质清单”。在空白对话里问“查一下 Ownward，展览交接要带什么？引用原文。”如果找不到，先确认两个会话的程序路径和资料目录相同，工具已启用。

### 存入、使用与核对

日常连接提供 12 项工具。你可以用自然语言交代目标，以下是核对工具调用时最有用的细节。

- **写入**　`ownward_create` 和 `ownward_create_batch` 返回资料 ID 和修订号。保留两者，批量写入逐项看结果。重试同一次写入，沿用原来的 `client_operation_id` 和参数。
- **修订**　`ownward_update` 需要当前 `expected_revision`。用 `patches` 局部修改，冲突时先重读。要保留原件，修改时指定 `keep_original`，之后用 `ownward_read` 的 `version_target=original` 查看。若旧记录本身仍有历史意义，可另建一条更正，用 `qualifies` 指向旧记录。
- **检索与追溯**　`ownward_search` 返回 `usable_directly=true` 时可直接用正文和依据。其余结果用 `ownward_read` 核实。用 `ownward_navigate` 追溯关系，读完条件和引用。续读时传 `continuation`，按 `resume_requires` 补齐原参数。若 `vector_degraded=true`，本次向量检索降级，仍可按词、资料 ID 或明确关系查找。
- **查长文**　`ownward_evidence_search` 定位候选，`ownward_evidence_read` 批量读原文。若结果不完整且仍缺依据，保留原查询和数量限制，将 `next_cursor` 作为 `cursor` 续查。同一问题累计等待 8 秒后停止自动续查，说明缺口。
- **重新使用**　保存原文对应的 `basis`，下次用 `ownward_check` 批量核对。来源变化时重新读取，无法核验时停止沿用。即便原文未变，也要检查时效并读完未覆盖的更正。

### 整理与擦除

`ownward_curate` 的 `quiet` 降低泛搜干扰，`normal` 恢复常规优先级。`remove` 移入归档，可用 `ownward_search` 的 `scope=archived` 找回。逐条 `restore` 时，在 `targets` 中提供每项的 `id`、`expected_revision` 和 `expected_archive_op`。整批恢复则只指定顶层 `archive_op`，省略 `targets`。

永久擦除不可撤销。只有用户明确授权时才用 `ownward_purge`。先核对目标、版本和范围，再提交 `action=execute`。

| 范围 | 清理结果 |
| --- | --- |
| `asset` | 整条资料和留存原件一并清除 |
| `history` | 保留当前正文，清除留存原件和旧版本残余 |
| `span_redact` | 清除指定片段，先核对当前正文和留存原件中的匹配位置 |

保留 `operation_id`。`cleaning` 期间用 `action=status` 和该标识查询，到 `completed` 才能报告完成。已经导出的备份和其他应用持有的副本需另行处理。

<a id="worker"></a>
### 可选的语义工作者

本地存取、关键词与向量检索、明确关系导航无需外部组织服务。要自动整理跨资料关系，可让同一个智能体或另一名工作者通过独立连接使用下方[语义工作命令](#worker-cli)。这条连接提供四项语义工具，和日常连接分开。

也可以显式配置服务端执行器。首次启动服务前检查 `OWNWARD_ORGANIZATION_ENDPOINT` 和 `OWNWARD_ORGANIZATION_COMMAND`。不用执行器时均留空。切换资料目录不会禁用已有的执行器配置。外部执行器会收到待整理资料和相关上下文，可能产生费用。

<a id="en"></a>
## Use Ownward on your computer

Keep the complete package together, including the `embedding/` directory beside the executable. In an agent app, add a local **stdio** MCP server named `ownward`. Set the command to the absolute path to `bin/ownward` (`bin/ownward.exe` on Windows). Pass three separate arguments, in order, `mcp`, `--data-dir` and the absolute path to the library.

Try a separate empty directory first. Keep personal data and backups outside the source tree and the installed package. The directory flag takes precedence over `OWNWARD_DATA_DIR`, followed by the current account's default directory.

The first connection starts a loopback service. Sessions on the same computer and OS account that point to the same library share a writer and a local inference runtime. Connect only trusted apps. Agents can read, modify and erase records, and may send retrieved content to their model providers.

Ask the agent to call `ownward_rules`, then to save “Bring two printed checklists to the exhibit handover.” In a fresh chat, ask it to check Ownward for what to bring and quote the note. If it cannot find the note, check both sessions' executable and library paths and confirm the tools are enabled.

### Save, use and verify

The default connection exposes 12 tools, including `ownward_rules`.

- **Write.** Keep the ID and revision from `ownward_create` or `ownward_create_batch`. Check each batch result. For a retry, reuse the same `client_operation_id` and unchanged arguments.
- **Revise.** Supply the current `expected_revision` to `ownward_update`. Use `patches` for local edits and reread on conflict. Set `keep_original` to retain the original, then read it with `version_target=original`. For a separate correction, create a note with a `qualifies` link to the earlier record.
- **Retrieve.** Use the text and evidence from `ownward_search` directly only for a hit marked `usable_directly=true`. Otherwise verify it with `ownward_read`. Follow links with `ownward_navigate`, including their conditions and references. Resume with `continuation` and any fields in `resume_requires`. When `vector_degraded=true`, keyword search, direct reads and explicit links remain available.
- **Read long sources.** Use `ownward_evidence_search` to locate candidate passages and `ownward_evidence_read` to read them together. If evidence is still missing, keep the original query and limit and pass `next_cursor` as `cursor`. Stop automatic follow-ups after eight seconds of cumulative waiting for the same information need. Report any remaining gaps.
- **Reuse.** Keep the `basis` for each passage and submit saved references to `ownward_check`. Reread changed sources. Stop relying on unavailable or unverifiable evidence. Even if unchanged, check applicability and read any outstanding corrections.

### Retain or erase

Use `ownward_curate` with `quiet` to reduce noise in broad searches and `normal` to undo it. Use `remove` to archive and search with `scope=archived` to find the record again. For individual restores, supply `id`, `expected_revision` and `expected_archive_op` in each target. To restore a whole batch, supply the top-level `archive_op` and omit `targets`.

Use `ownward_purge` only with explicit authorization. Verify the target and revision before sending `action=execute`. The scope can be `asset` for the entire item, `history` to keep only the current text and erase the retained original and earlier remnants, or `span_redact` for selected text. Check matches in both the current and original text first. While `cleaning`, poll with `action=status` and the returned `operation_id`. Report success only at `completed`. Exported backups and copies in other apps are separate.

<a id="worker-en"></a>
### Optional semantic worker

Basic reads and writes, lexical and vector search and explicit links work without an external organizer. For automatic links across documents, the same agent or another worker can use the [separate worker connection](#worker-cli). Its four tools are separate from the everyday connection.

You can also configure a managed executor. Leave both `OWNWARD_ORGANIZATION_ENDPOINT` and `OWNWARD_ORGANIZATION_COMMAND` unset before starting the service if you do not want one. A different library directory does not switch off inherited executor settings. External organizers receive the records they process and related context, and may incur charges.

<a id="cli"></a>
## 本机命令 · Local commands

在解压后的程序包目录按需选择命令，Windows 下使用 `bin/ownward.exe`。把路径示例替换为实际的绝对路径，备份要写入新文件，恢复到独立空目录。

Choose the command you need and run it from the extracted package. On Windows use `bin/ownward.exe`. Replace the example paths with absolute paths. Back up to a new file and restore into a separate empty directory.

```sh
bin/ownward version
bin/ownward maintain --data-dir "/path/to/library"
bin/ownward backup --data-dir "/path/to/library" --output "/path/to/backup.zip"
bin/ownward restore --data-dir "/path/to/empty-directory" --backup "/path/to/backup.zip"
bin/ownward rebuild --data-dir "/path/to/library"
bin/ownward rebuild --status --data-dir "/path/to/library"
bin/ownward stop --data-dir "/path/to/library"
```

日常连接用 `mcp` 即可。需要手动启动本机服务时可用 `mcp-http`。服务运行时，同一资料库的维护、备份和重建由它处理。重建中断后先查状态，再次运行 `rebuild` 续建。要放弃未完成的重建，可用 `rebuild --cancel`。恢复后的资料库有独立身份。

Use `mcp` for everyday connections. To start the loopback service yourself, use `mcp-http`. A running service handles maintenance, backup and rebuild for its library. After an interruption, check the status and rerun `rebuild` to resume or use `rebuild --cancel` to abandon the unfinished rebuild. Restored libraries have independent identities.

<a id="worker-cli"></a>
### 语义工作命令 · Semantic worker command

```sh
bin/ownward mcp --role semantic-worker --data-dir "/path/to/library"
```

用 `ownward_semantic_jobs` 领取任务，通过 `ownward_semantic_work` 读齐工作页，再用 `ownward_semantic_submit` 或 `ownward_semantic_submit_batch` 提交有原文依据的结果。

Claim work with `ownward_semantic_jobs`, read the required pages with `ownward_semantic_work`, then submit grounded results with `ownward_semantic_submit` or `ownward_semantic_submit_batch`.
