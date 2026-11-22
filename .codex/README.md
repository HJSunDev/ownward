# Codex 开发配置

仓库默认关闭 Ownward MCP（`enabled = false`、`required = false`），普通 Codex 对话不会自动启动 Ownward，也不以其可用作为前提。

## 准备与按需启用

1. 按[项目构建说明](../README.md#build)在当前平台构建完整发布包，将产物 `dist/ownward-<os>-<arch>/bin/` 中的可执行文件与同级 `embedding/` 复制到仓库根 `bin/`（Windows 为 `bin/ownward.exe` 与 `bin/embedding/`，Linux/macOS 为 `bin/ownward` 与 `bin/embedding/`）。
2. 在仓库根目录或子目录为本次 CLI 会话显式启用 Ownward MCP（资料目录为仓库内的 `.ownward/codex`）：

```sh
codex -c mcp_servers.ownward.enabled=true
```

可用 `codex mcp get ownward --json` 查看生效配置。若用户级配置单独设置了该服务的 `cwd`，搬迁仓库时需更新该路径或移除覆盖。

## 子 Agent 边界

`.codex/agents/` 中的角色定义通过指令约束非产品子 Agent 不访问 Ownward 产品数据，但现行 Codex 子会话会继承父会话的 MCP 与权限设置，角色指令不构成工具级隔离。需要不携带 Ownward MCP 的执行上下文时，请另开默认关闭该服务的 Codex 会话。
