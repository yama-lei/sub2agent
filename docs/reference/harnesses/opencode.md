# opencode

- 核对版本：`1.19.6`，2026-12-29
- 来源：[opencode 文档](https://opencode.ai/docs)

## 登录方式

运行 `opencode auth login`，选择厂商后按提示用订阅账号登录或输入 API key。也可以使用厂商对应的环境变量。`opencode auth list` 查看，`opencode auth logout` 退出。

凭据在 `~/.local/share/opencode/auth.json`。

## 配置文件

优先级从低到高：

1. 组织的 `.well-known/opencode`
2. `~/.config/opencode/opencode.json`
3. `OPENCODE_CONFIG` 指定的文件
4. 项目的 `opencode.json`
5. `.opencode/` 目录
6. `OPENCODE_CONFIG_CONTENT` 环境变量
7. 组织管理的设置

界面设置在 `tui.json`。说明文件是 `AGENTS.md`，没有时使用 `~/.claude/CLAUDE.md`。技能目录有 `~/.config/opencode/skills`、`~/.claude/skills` 和 `~/.agents/skills`。

压缩设置在 `compaction` 下：`auto`（默认 `true`）、`prune`（默认 `false`）、`reserved`。

## Permission Mode

没有全局模式，按工具在 `permission` 里设为 `allow`、`ask` 或 `deny`：

```json
{ "permission": { "edit": "ask", "bash": { "*": "ask", "git status*": "allow" } } }
```

- 可设置的有 `read`、`edit`、`glob`、`grep`、`bash`、`task`、`skill`、`lsp`、`question`、`webfetch`、`websearch`、`external_directory`、`doom_loop`。
- 多个模式匹配时，**最后一个**生效。
- 默认几乎全部是 `allow`。`external_directory` 和 `doom_loop` 默认询问，读取 `.env` 默认拒绝。
- `--auto` 批准所有没有被拒绝的调用。
- 主代理有两个，用 Tab 切换：`build`（默认）和 `plan`（修改和命令需询问）。

## 功能

子代理（general、explore、scout）、技能、自定义命令、插件、MCP、LSP、格式化、快照、分享对话、自动和手动压缩（`/compact`）。

## 在 sub2agent 中

- **入口**：只有 `sub --agent cloud:opencode`，没有云端终端模式。
- **添加账号**：门户不支持登录。管理员用 `sub2agentd account add --config-dir` 注册，也接受 opencode 自己写出的 API key `auth.json`。只支持 OpenAI 和 Anthropic。
- **关闭的功能**：除网页抓取外的自带工具，以及分享、自动更新、快照、LSP、格式化、项目配置、命令和插件。
- **权限**：由服务端代为询问。用户设置中的 `permission.edit` 和 `permission.bash` 只能整体设置，按命令匹配的规则会被拒绝。
- **限制**：在云端工作区里不能恢复对话。
