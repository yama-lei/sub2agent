# Agent settings

Every user has a virtual home on the server that holds the user-level configuration of their cloud agents: default permissions, compaction, global instructions, skills and plugins. The files have the same places and formats as in each agent. The portal's **Agent settings** page edits these files.

The settings apply to **cloud** agents only, in sessions started after the change. Agents installed on your machine keep using their own configuration. Without a `data_dir` on the server, the feature is off.

## Files

| File | Used by |
| --- | --- |
| `~/.sub2agent/permissions.json` | default permissions of all agents |
| `~/.claude/settings.json`, `CLAUDE.md`, `commands/`, `agents/`, `rules/`, `skills/` | Claude Code |
| `~/.codex/config.toml`, `AGENTS.md`, `skills/` | Codex |
| `~/.pi/agent/settings.json`, `AGENTS.md` | pi |
| `~/.omp/agent/AGENTS.md` | omp |
| `~/.config/opencode/opencode.json`, `AGENTS.md` | opencode |
| `~/.gemini/GEMINI.md` | Antigravity CLI |
| `~/.agents/skills/<name>/` | skills of all agents |
| `~/.agents/plugins/<name>/` | plugins of all agents |

omp and Antigravity CLI only read instructions, skills and the shared permissions for now. They have no settings file to edit.

## Order

Choice in the session > project settings > user settings > default. The server's security limits come last and cannot be overridden.

## Permissions

There are two classes: **file changes** (Write, Edit, apply_patch) and **shell commands** (Bash and every other tool that is not read-only). Reading and searching need no approval.

| Value | Effect |
| --- | --- |
| `ask` | Asks you each time. Also what agents that can ask do when nothing is set |
| `allow` | The agent does not ask |
| `deny` | The agent is not offered these tools, and calls to them are refused |

```json
{ "edit": "allow", "shell": "ask" }
```

An agent's own permission settings are translated into these two classes and outrank the shared ones. A `deny` in either place always wins.

| The agent's own setting | File changes | Shell commands |
| --- | --- | --- |
| Claude `default` | ask | ask |
| Claude `acceptEdits` | allow | ask |
| Claude `bypassPermissions` | allow | allow |
| Claude `auto` | Claude Code's classifier decides | Claude Code's classifier decides |
| Claude `plan` | plans first, with the shared permissions | same |
| Codex `on-request` | ask | ask |
| Codex `never` | allow | allow |
| opencode `permission.edit` / `permission.bash` | as set | as set |

- Recent versions of Claude Code start in `auto` by themselves. sub2agent does not follow that: unless you choose a mode, sessions start in `default`. You can still switch with Shift+Tab, and a resumed session keeps the mode it was in.
- `ask` needs an agent that can ask. pi in a terminal cannot, so the session does not start and tells you to choose `allow` or `deny`.
- `allow` only means that the agent does not ask. The [`[policy]`](../reference/configuration.md) on your machine still checks every call.

## Skills and plugins

Upload the folder of a skill or plugin on the page. `.git`, `node_modules` and `.DS_Store` are skipped.

- Agents read the files of a skill other than `SKILL.md` with the read-only tool `skill_file`. The files are not on your machine, so they cannot be run as scripts directly.
- A project skill of the same name is used instead of yours.
- Of a plugin, only `skills/` (all agents), `commands/` and `agents/` (Claude Code) are used. The plugin's name is put in front of theirs.

## What is not used {#ignored}

Hooks, MCP servers, `env`, extensions and status line commands would run on the server next to the account's credentials, so they are never used. Settings that are not recognized stay in the file, and the page lists what has no effect.

A restriction that cannot be enforced is refused when you save, never silently ignored. An example is `"deny": ["Bash(rm:*)"]`: only Edit, Write and Bash as a whole can be restricted here. If a file has an error, the page says so, and the agents it concerns do not start until it is fixed.

## Limits

1 MiB per file, 4000 files and 64 MiB per user, and at most 64 skills per session.
