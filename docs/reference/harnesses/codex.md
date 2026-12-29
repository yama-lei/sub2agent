# Codex

- 核对版本：`0.179.0`，2026-12-29
- 来源：[Codex 文档](https://developers.openai.com/codex)

## 登录方式

| 方式 | 做法 |
| --- | --- |
| ChatGPT 订阅 | `codex login`，在浏览器中登录 |
| 设备码（beta） | `codex login --device-auth`。需先在 ChatGPT 安全设置或工作区设置中启用 |
| API key | `printenv OPENAI_API_KEY \| codex login --with-api-key` |
| Access token | 供 Enterprise 自动化使用 |

`codex login status` 查看状态，`codex logout` 退出。凭据在 `~/.codex/auth.json` 或系统凭据库，由 `cli_auth_credentials_store`（`file`、`keyring`、`auto`、`ephemeral`）决定。`CODEX_HOME` 可以改变目录。

## 配置文件

优先级从高到低：

1. 命令行参数和 `-c key=value`
2. 项目的 `.codex/config.toml`，只在信任的项目中读取
3. `--profile <名称>` 对应的 `~/.codex/<名称>.config.toml`
4. `~/.codex/config.toml`
5. `/etc/codex/config.toml`

组织可以用 `requirements.toml` 限制可选的值。说明文件是 `AGENTS.md`。技能目录是 `.agents/skills`、`~/.agents/skills` 和 `/etc/codex/skills`。

## Permission Mode

Codex 分成两层：沙箱决定**能做什么**，审批决定**何时询问**。

| `sandbox_mode` | 能力 |
| --- | --- |
| `read-only` | 只读 |
| `workspace-write` | 可以写工作目录，默认不能联网 |
| `danger-full-access` | 不限制 |

| `approval_policy` | 行为 |
| --- | --- |
| `on-request` | 需要超出沙箱时询问 |
| `never` | 从不询问 |
| `granular` | 按类别设置：沙箱、规则、MCP、权限请求、技能 |

- 常用预设 Auto 等于 `workspace-write` 加 `on-request`。
- `--dangerously-bypass-approvals-and-sandbox`（`--yolo`）同时关闭两层。
- `approvals_reviewer` 可以是 `user` 或 `auto_review`。
- `untrusted` 审批策略已停用。不信任某个项目时改用 `trust_level = "untrusted"`。
- `.git`、`.agents`、`.codex` 和 `.aws` 受保护，在可写的沙箱里也不能直接修改。

## 功能

`AGENTS.md`、技能、MCP、钩子、插件、Apps、记忆、子代理、网页搜索、浏览器和电脑操作、自动和手动压缩（`/compact`）。

## 在 sub2agent 中

- **入口**：`sub pty codex` 和 `sub --agent cloud:codex`。后者由服务端转换 `codex app-server`，不需要额外的适配器。
- **门户登录**：设备码、浏览器、导入 `auth.json`、API key。服务端会自动续期。
- **关闭的功能**：自带的 Shell、看图、钩子、插件、Apps、记忆、浏览器和电脑操作。沙箱固定为 `read-only`，只限制服务器一侧。
- **权限**：只在调用会修改内容的 `remote` MCP 工具时询问。YOLO（`approval_policy = "never"`）不再询问，但不会真的传 `--yolo`：它会同时关闭 Codex 在服务器上的沙箱。
