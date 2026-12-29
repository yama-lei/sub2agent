# Claude Code

- 核对版本：官方文档 2026-12-29（服务器镜像安装最新版，不锁版本）；ACP 适配器 claude-agent-acp `0.99.1`
- 来源：[登录](https://code.claude.com/docs/en/authentication)、[设置](https://code.claude.com/docs/en/settings)、[权限模式](https://code.claude.com/docs/en/permission-modes)、[权限规则](https://code.claude.com/docs/en/permissions)

## 登录方式

| 方式 | 做法 |
| --- | --- |
| Claude 订阅或 Console | 运行 `claude`，在浏览器中登录。会话中用 `/login`，命令行用 `claude auth login` |
| 长期 token | `claude setup-token` 生成有效期一年的 token，放入 `CLAUDE_CODE_OAUTH_TOKEN` |
| API key | `ANTHROPIC_API_KEY` |
| 云厂商 | Amazon Bedrock、Google Cloud Agent Platform、Microsoft Foundry |

凭据位置：macOS 为钥匙串，Linux 为 `~/.claude/.credentials.json`（0600），Windows 为 `%USERPROFILE%\.claude\.credentials.json`。`CLAUDE_CONFIG_DIR` 可以改变目录。

## 配置文件

| 文件 | 内容 |
| --- | --- |
| `~/.claude/settings.json` | 用户设置 |
| `.claude/settings.json` | 项目设置，随仓库共享 |
| `.claude/settings.local.json` | 项目里的个人设置 |
| `managed-settings.json` | 组织设置，优先级最高 |
| `~/.claude.json` | 程序自己的状态 |
| `CLAUDE.md`、`.claude/rules/` | 说明 |
| `.claude/skills/`、`agents/`、`commands/` | 技能、子代理、命令。`~/.claude/` 下也有同名目录 |

命令行参数（包括 `--settings`）高于项目和用户设置。

## Permission Mode

| 模式 | 不询问就执行 |
| --- | --- |
| `default`（别名 `manual`） | 只有读取 |
| `acceptEdits` | 读取、文件修改，以及 `mkdir`、`mv`、`cp` 等常用文件命令 |
| `plan` | 读取。先给出计划，不修改文件 |
| `auto` | 几乎全部，由分类器在执行前检查 |
| `dontAsk` | 读取和已允许的工具，其余直接拒绝 |
| `bypassPermissions` | 全部。只适合隔离环境 |

- 用 `--permission-mode`、`permissions.defaultMode` 或 Shift+Tab 选择。
- v2.1.283 起，终端会话在没有任何设置时以 **`auto`** 启动。`claude -p` 和 Agent SDK 仍是 `default`。
- 项目设置不能指定 `auto` 和 `bypassPermissions`，要写在用户设置里。
- Plan 模式下，如果 `auto` 可用，Shell 命令默认由分类器放行。`useAutoModeDuringPlan: false` 可以改回询问。
- `permissions` 的规则叠加在模式之上，顺序为 `deny`、`ask`、`allow`。`deny` 在所有模式下有效，`ask` 在 `auto` 下也会询问。

## 功能

说明文件、输出风格、技能、子代理、工作流、MCP、钩子、插件、Artifacts、LSP、自动和手动压缩（`/compact`）。

## 在 sub2agent 中

- **入口**：`sub pty claude` 和 `sub --agent cloud:claude`。后者需要服务器上有 `claude-agent-acp`。
- **门户登录**：setup-token、CLI 登录、导入已有凭据、API key。服务端不自动续期 Claude 的登录。
- **保留的工具**：子代理、提问、计划、定时、技能、网页搜索和抓取。
- **关闭的功能**：自带的文件和 Shell 工具、钩子、项目 MCP、claude.ai 连接器、自动记忆。
- **权限**：用户没有选择时不加参数，跟随 Claude Code 自己的默认。选了模式就加 `--permission-mode`，YOLO 加 `--dangerously-skip-permissions`，恢复会话时同样生效。不支持用户的 `ask`、`deny` 规则。
- **未核实**：`auto` 模式的分类器如何判断 `remote` MCP 工具的调用，以及 YOLO 的实际启动，都没有用真实账号实测。
