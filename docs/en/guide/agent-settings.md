# Agent settings

Every user has a virtual home on the server that holds the user-level configuration of their cloud agents: default permissions, compaction, global instructions, skills and plugins. The files have the same places and formats as in each agent. The portal's **Agent settings** page edits these files.

The settings apply to **cloud** agents only, in sessions started after the change. Agents installed on your machine keep using their own configuration. Without a `data_dir` on the server, the feature is off.

## Files

| File | Used by |
| --- | --- |
| `~/.claude/settings.json`, `CLAUDE.md`, `commands/`, `agents/`, `rules/`, `skills/` | Claude Code |
| `~/.codex/config.toml`, `AGENTS.md`, `skills/` | Codex |
| `~/.pi/agent/settings.json`, `AGENTS.md` | pi |
| `~/.sub2agent/omp.json`, `~/.omp/agent/AGENTS.md` | omp |
| `~/.config/opencode/opencode.json`, `AGENTS.md` | opencode |
| `~/.gemini/antigravity-cli/settings.json`, `~/.gemini/GEMINI.md` | Antigravity CLI |
| `~/.agents/skills/<name>/` | skills of all agents |
| `~/.agents/plugins/<name>/` | plugins of all agents |

omp's own settings are a YAML file, which is not read for now. Its permission mode has a file of its own, `~/.sub2agent/omp.json`.

## Order

Choice in the session > project settings > user settings > default. The server's security limits come last and cannot be overridden.

## Permission mode at start

Each agent has its own **Permission mode**. It is **Default** unless you choose another: no permission option is added, and the agent does whatever it does by itself.

| Agent | Choices | YOLO in the settings file |
| --- | --- | --- |
| Claude Code | Default, Manual, acceptEdits, plan, auto, dontAsk, YOLO | `"permissions": {"defaultMode": "bypassPermissions"}` |
| Codex | Default, YOLO | `approval_policy = "never"` |
| Antigravity CLI | Default, YOLO | `"toolPermission": "always-proceed"` |
| opencode | Default, YOLO | `"permission": "allow"` |
| pi, omp | Default, YOLO | `"approvalMode": "yolo"` |

- Recent versions of Claude Code start in `auto` in a terminal by default, where a classifier decides whether to ask. Choose Manual to confirm every time.
- pi, omp and opencode do not ask by themselves, or cannot reach you. In Default, sub2agent asks for them about file changes and commands in ACP sessions. pi in a terminal never asks.
- Sessions started by an [external agent](./external-agents.md) ignore the permission mode set here and always ask.
- YOLO only stops the questions. The [`[policy]`](../reference/configuration.md) on your machine still checks every call, and the sandbox and disabled tools on the server stay as they are.
- You can still switch in a session the agent's own way, such as Shift+Tab in Claude Code.

## Skills and plugins

Upload the folder of a skill or plugin on the page. `.git`, `node_modules` and `.DS_Store` are skipped.

- Agents read the files of a skill other than `SKILL.md` with the read-only tool `skill_file`. The files are not on your machine, so they cannot be run as scripts directly.
- A project skill of the same name is used instead of yours.
- Of a plugin, only `skills/` (all agents), `commands/` and `agents/` (Claude Code) are used. The plugin's name is put in front of theirs.

## What is not used {#ignored}

Hooks, MCP servers, `env`, extensions and status line commands would run on the server next to the account's credentials, so they are never used. Settings that are not recognized stay in the file, and the page lists what has no effect.

The `permissions.ask` and `permissions.deny` rules of Claude Code cannot be enforced here. They are refused when you save, never silently ignored. If a file has an error, the page says so, and the agents it concerns do not start until it is fixed.

## Limits

1 MiB per file, 4000 files and 64 MiB per user, and at most 64 skills per session.
