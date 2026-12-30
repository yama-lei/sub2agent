# Antigravity CLI（agy）

- 核对版本：`1.6.4`，2026-12-29（没有公开的 Linux 安装包可放入镜像，由管理员挂载，不锁版本）
- 来源：[Antigravity 文档](https://antigravity.google/docs)

## 登录方式

| 方式 | 做法 |
| --- | --- |
| Google 账号 | 首次运行 `agy` 时选择 “Continue with Google”。通过 SSH 使用时会显示网址，登录后粘贴代码 |
| 企业 SSO | 首次运行时选择 Advanced SSO |
| Gemini API key | 设置 `modelProvider: "gemini"`，并提供环境变量 `GEMINI_API_KEY` |
| ADC | 供企业使用 |

凭据在系统钥匙串中。会话中用 `/logout` 退出。

## 配置文件

| 文件 | 内容 |
| --- | --- |
| `~/.gemini/antigravity-cli/settings.json` | 用户设置。`--settings` 可在单次会话中覆盖 |
| `~/.gemini/config/mcp_config.json` | MCP 服务 |
| `~/.gemini/config/hooks.json`、`.agents/hooks.json` | 钩子 |
| `AGENTS.md`、`GEMINI.md`、`.agents/rules/*.md` | 项目说明 |
| `~/.gemini/AGENTS.md`、`~/.gemini/GEMINI.md`、`~/.gemini/config/rules/` | 全局说明 |
| `.agents/skills/`、`~/.gemini/config/skills/`、`~/.agents/skills/` | 技能 |
| `.agents/plugins/`、`~/.gemini/config/plugins/` | 插件 |

## Permission Mode

| `agentMode` | 行为 |
| --- | --- |
| `default` | 修改文件和执行命令前询问 |
| `accept-edits` | 自动接受工作区内的文件修改，命令仍询问 |
| `auto` | 命令在沙箱里直接执行，沙箱外的由程序评估风险 |
| `plan` | 先研究并给出计划 |

- 有终端沙箱的个人账号默认是 **`auto`**，其他情况是 `default`。
- 用 `--mode=<模式>` 或 Shift+Tab 选择。
- `toolPermission` 是另一层总开关：`request-review`（默认）、`proceed-in-sandbox`、`always-proceed`、`strict`。
- 规则写成 `动作(目标)`，动作有 `command`、`read_file`、`write_file`、`read_url`、`execute_url`、`download_url`、`mcp`。优先级为 Deny、Ask、Allow。
- 没有规则的 MCP 工具在 `default` 和 `auto` 下都会询问。
- `--dangerously-skip-permissions` 跳过所有询问。

## 功能

说明和规则、技能、钩子、MCP、插件、子代理、工作流、终端沙箱、无界面模式。`/compact` 压缩对话。`agy conversations compact` 只缩小磁盘上的记录，与上下文无关。

## 在 sub2agent 中

- **入口**：`sub pty agy` 和 `sub --agent cloud:agy`。后者需要带有 `agy acp` 命令的版本。
- **门户登录**：Google 登录、导入已有凭据。服务端会自动续期，所需的环境变量见[自建服务](../../guide/self-host.md)。
- **关闭的功能**：自带的命令、文件读写和工作流。除了 deny 规则，还有一个钩子在询问之前拒绝这些工具。
- **权限**：只有 `remote` MCP 工具可用。在 `sub`（ACP）中，`accept-edits` 和 `auto` 模式下用远程工具修改文件不再询问；`.env*`、`.git`、`.vscode` 等保存密钥或会被其他程序执行的文件仍然询问。远程命令在你的机器上运行，不在 agy 的沙箱里，所以每种模式都询问。账号的初始模式是 `auto` 时同样如此，想逐次确认请切到 `default`。`sub pty agy` 中服务端不知道当前模式，修改文件始终询问。YOLO（`"toolPermission": "always-proceed"`）不再询问 MCP 工具和联网，也不等你审阅实施计划（`artifactReviewPolicy` 同样设为 `always-proceed`），自带的工具仍然禁用。用户设置文件里只读取这一项。
- **限制**：ACP 会话不保留历史，断开后需要新建对话。
