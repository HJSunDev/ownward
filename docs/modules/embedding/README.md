# 向量能力架构

本文规定向量模型进入 Ownward 的产品形态、能力边界、优先级抢占调度和生命周期。具体模型、运行时与进程通信方式可以演进，但不能改变本文规定的关系。

## 产品判断

**Ownward 不绑定单一外部模型服务，而是内聚一套完整的本地向量能力；随包交付的 `EmbeddingGemma-300M Q8` + `llama.cpp` 是经过完整集成验证的第一代实现。**

用户获得的是开箱具备语义检索能力的 Ownward，无需选择模型、配置接口、提供密钥或手工启动推理进程。模型包与核心程序作为受锁定摘要约束的制品统一组包、校验、运行和升级。

## 整体结构

```mermaid
flowchart LR
    K["Ownward 内核"]
    E["向量能力端口 (llama.go)<br/>前台查询优先抢占 / 后台 <=2 条微批"]
    M["模型运行管理"]
    R["受管的本地 llama-server 子进程"]
    P["锁定摘要模型包 (bin/embedding)"]
    D["当前向量派生世代 (512d float32 + 两级筛选页)"]

    K -->|"查询(450ms热态子超时) / 短文本微批 / 组织向量"| E
    E --> M
    M --> R
    R --> P
    E -->|"向量与空间身份"| D
    D --> K
```

| 部分 | 职责 |
| --- | --- |
| Ownward 内核 | 将向量信号与词法、对象线索、有据关系融合召回，并对检索质量、前台防饥饿与优雅降级负责。 |
| 向量能力端口（[llama.go](../../../internal/embedding/llama.go)） | 分别生成查询与文档的 512 维归一化语义表示，执行**前台查询高优队列抢占后台微批**及热态查询子超时控制。 |
| 模型运行管理 | 校验模型、运行时与向量空间制品完整性，按需拉起并管理私有回环子进程生命周期（Windows 启用无弹窗隐藏窗口与 Job Object 联动）。 |
| 本地推理运行时 | 在用户设备 CPU 上完成确定性向量计算，不承担语义组织、关系推导或事实裁决。 |
| 向量派生世代 | 在 SQLite `vectors`、`vector_delta`、`vector_blocks` 与 `16 KiB` 页对齐 `vector_filter_pages` 中保存绑定当前资产修订、`source_epoch` 与空间身份的可重建向量。 |

向量能力与[语义理解能力](../semantics/README.md)相互独立：前者在本地 CPU 生成语义表示并支撑混合召回（对 `<= 320` UTF-8 字节规范短文本无需外部语义执行器即可直接异步生成向量），后者通过外部智能理解开放长文与跨资料有据关系。

## 向量空间与能力世代

一套向量空间（现役锁定空间 `emb_3ea351940b656cd8366a5581c2758852`）由模型制品、运行时行为、官方查询与文档提示、分词与截断、Mean Pooling、768 维截取至 512 维及二次 L2 归一化共同确定。查询向量只与同一空间生成的文档向量比较；任何会改变向量可比性的配置变更均形成新空间，经流式 `rebuild` 或存储迁移切换世代，严禁新旧空间混用。

## 交付、优先级抢占调度与优雅退化

1. **随包合规交付与非受保护构建输入：** 正式发布包在 `bin/embedding/` 内聚锁定摘要的模型（`embeddinggemma-300m-qat-Q8_0.gguf`）、定制 `llama.cpp` 运行时（基于 `9d77fa172` / `b10488`，应用[嵌入模式词表输出缓冲裁剪补丁](../../../third_party/llama.cpp/embedding-allocation.patch)将完整进程树峰值从 `~665 MiB` 压降至 `~200 MiB`，完全处于 `<= 270 MiB` 门禁内）及完整第三方许可文件（Gemma 条款、用途限制、`NOTICE`、修改说明与 `llama.cpp` 许可证）。运行期启动仅校验技术制品摘要与空间身份，不在用户目录生成逐次条款确认文件；开发与隔离测试统一使用非受保护目录 `dist/isolated-vector-bundle/`。
2. **Windows 隐藏子进程边界：** 发布二进制使用控制台子系统，而 `internal/embedding/process_windows.go` 对 `llama-server.exe` 显式设置 `HideWindow` 与 `CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` 并绑定 Windows Job Object，保证任何终端或 GUI 宿主调用全程零黑框闪窗且主服务退出时子进程可靠回收。
3. **前台查询优先抢占与后台 `<= 2` 条微批：** 前台写入（`create / update`）零模型等待即刻提交返回；守护后台短向量协程以每次 **`<= 2` 条**微批低优先级调用 `EmbedDocumentsBackground`（单批 CPU 推理约 `60～120 ms`），同时受 `resourcebudget` 后台硬子上限（`3,840 KiB`）约束。一旦前台 `ownward_search` 发起查询向量请求（`EmbedQuery`），`llama.go` 前台高优队列立即在当前微批结束后优先插队执行，杜绝大批后台向量化饿死前台查询。
4. **热态 `450 ms` 子超时与确定性退化：** 已热启运行态下的前台 `EmbedQuery` 设 `450 ms` 子超时（冷启动首次拉起子进程除外）；若子进程繁忙超界或发生推理故障，检索自动降级为确定性词法 + 对象名称 + 既有图检索，并在响应中诚实标记 `vector_degraded: true`（携带 `srch1:` 游标翻页时若向量可用性发生切换，显式返回 `ErrSearchSnapshotChanged` 防止排序漂移漏项）。

## 第一版落点状态

第一版要求的六项核心目标（模型与语义理解接口分离、完整空间身份校验、私有子进程生命周期管理、随包第三方许可合规交付、写入与向量生成解耦及完整进程树资源与吞吐门禁实测：冷启动混合首查 `p95 <= 3,500 ms`、热查询 `p95 <= 600 ms`、短文档嵌入吞吐 `<= 535 ms/条`、完整进程树 RSS `<= 270 MiB`、空闲 CPU `<= 0.1%`）已全部落地闭环。

## 依据

- [产品需求](../../product/requirements.md)
- [Ownward 架构概述](../../architecture/overview.md)
- [检索体系演进](../retrieval/README.md)
- [语义理解架构](../semantics/README.md)
- [存储架构](../storage/architecture.md)
- [向量模型方案](../../research/vector-model-selection.md)
- [第一版交付定义](../../delivery/first-version-delivery-definition.md)
