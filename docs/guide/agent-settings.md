# Agent 设置

每个用户在服务器上有一个自己的虚拟主目录，保存云端 Agent 的用户级配置：默认权限、上下文压缩、全局说明、技能和插件。文件的位置和格式与各 Agent 自己的一致，在门户的 **Agent settings** 页面编辑，改的就是这些文件。

设置只影响**云端** Agent，对修改之后启动的会话生效。本机安装的 Agent 仍使用本机的配置。服务端没有 `data_dir` 时，此功能关闭。

## 文件

| 文件 | 用于 |
| --- | --- |
| `~/.claude/settings.json`、`CLAUDE.md`、`commands/`、`agents/`、`rules/`、`skills/` | Claude Code |
| `~/.codex/config.toml`、`AGENTS.md`、`skills/` | Codex |
| `~/.pi/agent/settings.json`、`AGENTS.md` | pi |
| `~/.sub2agent/omp.json`、`~/.omp/agent/AGENTS.md` | omp |
| `~/.config/opencode/opencode.json`、`AGENTS.md` | opencode |
| `~/.gemini/antigravity-cli/settings.json`、`~/.gemini/GEMINI.md` | Antigravity CLI |
| `~/.agents/skills/<名称>/` | 所有 Agent 的技能 |
| `~/.agents/plugins/<名称>/` | 所有 Agent 的插件 |

omp 自己的设置是 YAML 文件，目前不读取，所以它的启动权限单独放在 `~/.sub2agent/omp.json`。

## 优先级

会话里的选择 > 项目设置 > 用户设置 > 默认值。服务端的安全限制最后生效，不能被覆盖。

## 启动权限

每个 Agent 各选各的 **Permission mode**。默认是 **Default**：不加任何权限参数，Agent 自己的默认是什么就是什么。

| Agent | 可选项 | YOLO 在设置文件中的写法 |
| --- | --- | --- |
| Claude Code | Default、Manual、acceptEdits、plan、auto、dontAsk、YOLO | `"permissions": {"defaultMode": "bypassPermissions"}` |
| Codex | Default、YOLO | `approval_policy = "never"` |
| Antigravity CLI | Default、YOLO | `"toolPermission": "always-proceed"` |
| opencode | Default、YOLO | `"permission": "allow"` |
| pi、omp | Default、YOLO | `"approvalMode": "yolo"` |

- 新版 Claude Code 在终端里的默认模式是 `auto`，由分类器决定是否询问。想每次都确认，选 Manual。
- pi、omp 和 opencode 自己不询问，或者询问不到你。选 Default 时，ACP 会话由 sub2agent 代为询问文件修改和命令。终端模式的 pi 从不询问。
- [外部 Agent](./external-agents.md) 开的会话不使用这里的权限模式，总是逐次确认。
- YOLO 只表示不再询问。你本机的 [`[policy]`](../reference/configuration.md) 仍会检查每次调用，服务器上的沙箱和禁用的工具也不变。
- 会话中仍可以用 Agent 自己的方式切换，例如 Claude Code 的 Shift+Tab。

## 技能和插件

把技能或插件的文件夹上传到页面即可。`.git`、`node_modules` 和 `.DS_Store` 会被跳过。

- 技能里除 `SKILL.md` 以外的文件，由 Agent 通过只读工具 `skill_file` 读取。它们不在你的机器上，所以不能直接当脚本运行。
- 项目里有同名技能时，使用项目的。
- 插件只使用其中的 `skills/`（所有 Agent）、`commands/` 和 `agents/`（Claude Code），名称前会加上插件名。

## 不会使用的内容 {#ignored}

钩子、MCP 服务、`env`、扩展和状态栏命令会在服务器上、账号凭据旁边执行，所以从不使用。文件里不认识的设置会保留，页面会列出没有生效的项。

Claude Code 的 `permissions.ask` 和 `permissions.deny` 规则在这里无法执行，保存时会被拒绝，不会悄悄忽略。如果文件有错误，页面会提示，修好之前相应的 Agent 不会启动。

## 上限

单个文件 1 MiB，每个用户 4000 个文件、共 64 MiB，每个会话最多使用 64 个技能。
