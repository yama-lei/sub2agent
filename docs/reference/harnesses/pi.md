# Pi

- 核对版本：`1.8.0`，ACP 适配器 pi-acp `0.0.36`，2026-12-29
- 来源：npm 包 [`@earendil-works/pi-coding-agent`](https://www.npmjs.com/package/@earendil-works/pi-coding-agent) 自带的文档

## 登录方式

| 方式 | 做法 |
| --- | --- |
| 订阅账号 | 会话中运行 `/login` 并选择厂商 |
| API key | 用 `/login` 保存，或设置厂商对应的环境变量 |

凭据在 `~/.pi/agent/auth.json`。

## 配置文件

| 文件 | 内容 |
| --- | --- |
| `~/.pi/agent/settings.json` | 用户设置 |
| `.pi/settings.json` | 项目设置，覆盖用户设置 |
| `~/.pi/agent/models.json`、`mcp.json`、`keybindings.json` | 模型、MCP 服务、快捷键 |
| `~/.pi/agent/AGENTS.md`、`SYSTEM.md` | 全局说明、系统提示词 |
| `~/.pi/agent/` 下的 `extensions/`、`skills/`、`prompts/`、`themes/` | 扩展、技能、提示词模板、主题 |
| `~/.agents/skills/`、`.agents/skills/` | 与其他 Agent 共用的技能 |

压缩设置在 `compaction` 下：`enabled`（默认 `true`）、`reserveTokens`（16384）、`keepRecentTokens`（20000），也可以按模型覆盖。

## Permission Mode

**没有。**Pi 执行工具前不询问，也没有内置沙箱。官方建议在容器里运行，或用扩展实现审批。

`defaultProjectTrust`（`ask`、`always`、`never`）只决定是否加载项目的 `.pi/`，不控制工具。

## 功能

MCP、扩展、软件包、技能、提示词模板、主题、会话分支、自动和手动压缩（`/compact`）。没有内置的子代理和计划模式。

## 在 sub2agent 中

- **入口**：`sub pty pi` 和 `sub --agent cloud:pi`。
- **添加账号**：门户不支持登录。管理员用 `sub2agentd account add --config-dir` 注册，步骤见[自建服务](../../guide/self-host.md)。只支持 OpenAI 和 Anthropic 的 API key。
- **关闭的功能**：自带工具，以及 MCP 之外的所有扩展。
- **权限**：ACP 入口由服务端代为询问。终端入口**不询问**，如果你的设置是 `ask`，会话不会启动。
