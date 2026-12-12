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

    K -->|"查询(450ms热态子超时) / 短资料与长文窗口 / 组织向量"| E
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

[本地向量](../../../internal/core/streaming_embedding_batch.go)用于混合检索和篇内定位。短记录可直接计算，长文按窗口处理。两者均可独立于外部[语义理解能力](../semantics/README.md)工作。后者负责形成有来源、含义与适用条件的组织结果。

## 向量空间与能力世代

一套向量空间（现役锁定空间 `emb_3ea351940b656cd8366a5581c2758852`）由模型制品、运行时行为、官方查询与文档提示、分词与截断、Mean Pooling、768 维截取至 512 维及二次 L2 归一化共同确定。查询向量只与同一空间生成的文档向量比较；任何会改变向量可比性的配置变更均形成新空间，经流式 `rebuild` 切换世代，严禁新旧空间混用。

## 交付、优先级抢占调度与优雅退化

1. **随包合规交付与非受保护构建输入：** 正式发布包在 `bin/embedding/` 内聚锁定摘要的模型（`embeddinggemma-300m-qat-Q8_0.gguf`）、定制 `llama.cpp` 运行时（基于 `9d77fa172` / `b10488`，应用[嵌入模式词表输出缓冲裁剪补丁](../../../third_party/llama.cpp/embedding-allocation.patch)将完整进程树峰值从 `~665 MiB` 压降至 `~200 MiB`，完全处于 `<= 270 MiB` 门禁内）及完整第三方许可文件（Gemma 条款、用途限制、`NOTICE`、修改说明与 `llama.cpp` 许可证）。运行期启动仅校验技术制品摘要与空间身份，不在用户目录生成逐次条款确认文件；开发与隔离测试统一使用非受保护目录 `dist/isolated-vector-bundle/`。
2. **Windows 隐藏子进程边界：** 发布二进制使用控制台子系统，而 `internal/embedding/process_windows.go` 对 `llama-server.exe` 显式设置 `HideWindow` 与 `CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` 并绑定 Windows Job Object，保证任何终端或 GUI 宿主调用全程零黑框闪窗且主服务退出时子进程可靠回收。
3. 写入前台不等待模型。后台按预算分批计算，前台查询优先。同一有效修订、空间、来源纪元与组织版本下，语义工作可复用正在产生的保底向量。
4. 热态查询向量子超时为 450 ms。模型不可用时保留词法、对象和关系通道，并通过 `vector_degraded` 报告实际状态。召回模式变化后须重新发起搜索。
5. 篇内定位在 512 KiB 额度中保留一份窗口位置及两个来源的有限向量。每源最多四个代表窗、八个精算窗和四个查询窗，向量合计 64 KiB。复用要求来源、修订、权限、世代与向量空间一致。查询摘要不同就重新推理，未保留的窗仍按需计算。

## 验证范围

见[交付定义](../../delivery/first-version-delivery-definition.md#二验收基线)。常规冷暖查询、长文首证、后台并发、短文吞吐和进程树资源分别测量。实现中的预算只表明准入上限，实际占用以同版发布包实测为准。

## 依据

- [产品需求](../../product/requirements.md)
- [Ownward 架构概述](../../architecture/overview.md)
- [检索体系演进](../retrieval/README.md)
- [语义理解架构](../semantics/README.md)
- [存储架构](../storage/architecture.md)
- [向量模型方案](../../research/vector-model-selection.md)
- [第一版交付定义](../../delivery/first-version-delivery-definition.md)
