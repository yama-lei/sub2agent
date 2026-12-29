# Agent 设置

每个用户在服务器上有一个自己的虚拟主目录，保存云端 Agent 的用户级配置：默认权限、上下文压缩、全局说明、技能和插件。文件的位置和格式与各 Agent 自己的一致，在门户的 **Agent settings** 页面编辑，改的就是这些文件。

设置只影响**云端** Agent，对修改之后启动的会话生效。本机安装的 Agent 仍使用本机的配置。服务端没有 `data_dir` 时，此功能关闭。

## 文件

| 文件 | 用于 |
| --- | --- |
| `~/.sub2agent/permissions.json` | 所有 Agent 的默认权限 |
| `~/.claude/settings.json`、`CLAUDE.md`、`commands/`、`agents/`、`rules/`、`skills/` | Claude Code |
| `~/.codex/config.toml`、`AGENTS.md`、`skills/` | Codex |
| `~/.pi/agent/settings.json`、`AGENTS.md` | pi |
| `~/.omp/agent/AGENTS.md` | omp |
| `~/.config/opencode/opencode.json`、`AGENTS.md` | opencode |
| `~/.gemini/GEMINI.md` | Antigravity CLI |
| `~/.agents/skills/<名称>/` | 所有 Agent 的技能 |
| `~/.agents/plugins/<名称>/` | 所有 Agent 的插件 |

omp 和 Antigravity CLI 目前只读取说明、技能和共用权限，没有可编辑的设置文件。

## 优先级

会话里的选择 > 项目设置 > 用户设置 > 默认值。服务端的安全限制最后生效，不能被覆盖。

## 权限

权限分两类：**文件修改**（Write、Edit、apply_patch）和 **Shell 命令**（Bash 以及其他所有非只读工具）。读取和搜索不需要确认。

| 值 | 效果 |
| --- | --- |
| `ask` | 每次先问你。未设置时，能询问的 Agent 也按此处理 |
| `allow` | Agent 不再询问 |
| `deny` | 不向 Agent 提供这类工具，调用也会被拒绝 |

```json
{ "edit": "allow", "shell": "ask" }
```

各 Agent 自己的权限设置会换算成这两类，并优先于共用权限。任何一处写了 `deny`，结果都是 `deny`。

| Agent 自己的设置 | 文件修改 | Shell 命令 |
| --- | --- | --- |
| Claude `default` | ask | ask |
| Claude `acceptEdits` | allow | ask |
| Claude `bypassPermissions` | allow | allow |
| Claude `auto` | 由 Claude Code 的分类器决定 | 由 Claude Code 的分类器决定 |
| Claude `plan` | 先出计划，权限沿用共用设置 | 同左 |
| Codex `on-request` | ask | ask |
| Codex `never` | allow | allow |
| opencode `permission.edit` / `permission.bash` | 按设置 | 按设置 |

- Claude Code 自己的默认模式在新版本里是 `auto`。sub2agent 没有沿用：你没有选择时，会话以 `default` 启动。会话中仍可以按 Shift+Tab 切换，恢复会话时会沿用上次的模式。
- `ask` 需要 Agent 能够询问。终端模式的 pi 不能询问，此时会话不会启动，并提示你改成 `allow` 或 `deny`。
- `allow` 只表示 Agent 不再询问。你本机的 [`[policy]`](../reference/configuration.md) 仍会检查每次调用。

## 技能和插件

把技能或插件的文件夹上传到页面即可。`.git`、`node_modules` 和 `.DS_Store` 会被跳过。

- 技能里除 `SKILL.md` 以外的文件，由 Agent 通过只读工具 `skill_file` 读取。它们不在你的机器上，所以不能直接当脚本运行。
- 项目里有同名技能时，使用项目的。
- 插件只使用其中的 `skills/`（所有 Agent）、`commands/` 和 `agents/`（Claude Code），名称前会加上插件名。

## 不会使用的内容 {#ignored}

钩子、MCP 服务、`env`、扩展和状态栏命令会在服务器上、账号凭据旁边执行，所以从不使用。文件里不认识的设置会保留，页面会列出没有生效的项。

不能执行的限制会在保存时被拒绝，不会悄悄忽略。例如 `"deny": ["Bash(rm:*)"]`：这里只能整体限制 Edit、Write 和 Bash。如果文件有错误，页面会提示，修好之前相应的 Agent 不会启动。

## 上限

单个文件 1 MiB，每个用户 4000 个文件、共 64 MiB，每个会话最多使用 64 个技能。
