# 专项层完整交付资源适配

本适配器在 Windows 上核对完整发布包。候选二进制、随包 EmbeddingGemma、许可证和使用说明须来自同一个冻结版本。独立执行的报告可作为本机离线资源验收证据。正式专项成绩还须由统一入口绑定相同候选、输入及环境。

测试只对少量代表性文本执行真实模型推理；20,000 条容量验收使用 `ownward-production-storage` 直接构造的 512 维生产格式派生状态（已完整覆盖 16 KiB 页下全部紧凑索引多页分裂、20 组 992 条满向量块与非整除尾块及主向量表 3 层 B 树稳态，比例偏差小于 ±0.002），不执行两万次模型推理。进程资源统计覆盖 Ownward 及其启动的完整子进程树。

先用 `ownward-production-storage` 生成同版正式容量报告，再运行 [verify.py](verify.py)。隔离进程排除宿主外部组织执行器设置。手动启动候选时也须确保 `OWNWARD_ORGANIZATION_ENDPOINT` 和 `OWNWARD_ORGANIZATION_COMMAND` 未设置。脚本核验包体、进程树、冷启动、普通热搜索与短文档向量吞吐。空闲与并发写入、阅读、导航及前后台重叠时延另行实测。`qualification` 或 `full` 的最终判定仍以完整套件为准。

仓库中的历史复现包使用相对位置。仓内文件从检出根定位，`evaluation-root/` 和 `user-profile/` 分别指原运行的评测根与用户目录。历史报告中的文件摘要对应当时的原件，校验本仓分发的副本请用[公开副本摘要](publication-checksums.json)。路径整理沿用原来的测量结果。
