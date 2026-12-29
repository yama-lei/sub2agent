# Coding Harness

各 Coding Agent 的登录方式、配置文件、权限模式和功能，以及 sub2agent 在云端怎样使用它们。内容取自各厂商的官方文档，每页写明核对的版本和日期。没有找到官方依据、也没有实测的内容标为“未核实”。

## 概览

| | 登录 | 用户级配置 | 自带的权限控制 | 云端入口 |
| --- | --- | --- | --- | --- |
| [Claude Code](./claude.md) | 订阅、Console、API key、云厂商 | `~/.claude/settings.json` | 6 种模式和规则 | 终端、ACP |
| [Codex](./codex.md) | ChatGPT、API key | `~/.codex/config.toml` | 沙箱和审批两层 | 终端、ACP |
| [Antigravity CLI](./agy.md) | Google、Gemini API key | `~/.gemini/antigravity-cli/settings.json` | 4 种模式和规则 | 终端、ACP |
| [Pi](./pi.md) | 订阅、API key | `~/.pi/agent/settings.json` | 无 | 终端、ACP |
| [omp](./omp.md) | 订阅、API key | `~/.omp/agent/config.yml` | 4 种模式，按工具设置 | ACP |
| [opencode](./opencode.md) | 订阅、API key | `~/.config/opencode/opencode.json` | 按工具 allow / ask / deny | ACP |

## 云端的共同点

- 厂商 CLI 在服务器沙箱里运行，自带的文件和 Shell 工具关闭。读写文件和执行命令通过 `remote` MCP 服务交给你的机器或云端工作区。
- 账号由管理员在门户的 **Accounts** 页面添加，用户不需要登录厂商账号。
- 钩子、项目 MCP 服务和扩展不会加载。
- 用户级的权限、压缩、技能和插件见 [Agent 设置](../../guide/agent-settings.md)。

本机安装的 Agent 不受这些限制，使用自己的登录和配置。

## 维护

升级 `Dockerfile` 中锁定的版本时，请重新核对对应页面，并更新中英文两页的“核对版本”。两者不一致时 `go test ./internal/drivers` 会失败。
