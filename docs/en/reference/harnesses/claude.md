# Claude Code

- Checked against: official documentation of 2026-12-29 (the server image installs the latest version, unpinned); ACP adapter claude-agent-acp `0.99.1`
- Sources: [authentication](https://code.claude.com/docs/en/authentication), [settings](https://code.claude.com/docs/en/settings), [permission modes](https://code.claude.com/docs/en/permission-modes), [permission rules](https://code.claude.com/docs/en/permissions)

## Sign-in

| Method | How |
| --- | --- |
| Claude subscription or Console | Run `claude` and sign in in the browser. `/login` in a session, `claude auth login` on the command line |
| Long-lived token | `claude setup-token` creates a token valid for one year, for `CLAUDE_CODE_OAUTH_TOKEN` |
| API key | `ANTHROPIC_API_KEY` |
| Cloud providers | Amazon Bedrock, Google Cloud Agent Platform, Microsoft Foundry |

Credentials are in the Keychain on macOS, `~/.claude/.credentials.json` (0600) on Linux and `%USERPROFILE%\.claude\.credentials.json` on Windows. `CLAUDE_CONFIG_DIR` moves the folder.

## Configuration files

| File | Content |
| --- | --- |
| `~/.claude/settings.json` | user settings |
| `.claude/settings.json` | project settings, shared with the repository |
| `.claude/settings.local.json` | your own settings for the project |
| `managed-settings.json` | organization settings, highest precedence |
| `~/.claude.json` | the program's own state |
| `CLAUDE.md`, `.claude/rules/` | instructions |
| `.claude/skills/`, `agents/`, `commands/` | skills, subagents, commands. The same folders exist in `~/.claude/` |

Command-line arguments, including `--settings`, outrank project and user settings.

## Permission modes

| Mode | Runs without asking |
| --- | --- |
| `default` (alias `manual`) | reads only |
| `acceptEdits` | reads, file edits and common file commands such as `mkdir`, `mv` and `cp` |
| `plan` | reads. Presents a plan first and edits nothing |
| `auto` | nearly everything, checked first by a classifier |
| `dontAsk` | reads and allowed tools. Everything else is denied |
| `bypassPermissions` | everything. For isolated environments only |

- Choose with `--permission-mode`, `permissions.defaultMode` or Shift+Tab.
- Since v2.1.283, terminal sessions start in **`auto`** when nothing is set. `claude -p` and the Agent SDK still start in `default`.
- Project settings cannot choose `auto` or `bypassPermissions`. Put those in the user settings.
- In plan mode, the classifier approves shell commands by default when `auto` is available. `useAutoModeDuringPlan: false` brings the prompts back.
- Rules in `permissions` apply on top of the mode, in the order `deny`, `ask`, `allow`. `deny` holds in every mode, and `ask` also asks in `auto`.

## Features

Instructions, output styles, skills, subagents, workflows, MCP, hooks, plugins, artifacts, LSP, automatic and manual compaction (`/compact`).

## In sub2agent

- **Entry**: `sub pty claude` and `sub --agent cloud:claude`. The latter needs `claude-agent-acp` on the server.
- **Portal sign-in**: setup token, CLI sign-in, import of existing credentials, API key. The server does not renew Claude sign-ins.
- **Tools kept**: subagents, questions, planning, scheduling, skills, web search and fetch.
- **Switched off**: its own file and shell tools, hooks, project MCP, claude.ai connectors, automatic memory.
- **Permissions**: without a choice by the user nothing is added and Claude Code's own default applies. A chosen mode adds `--permission-mode`, and YOLO adds `--dangerously-skip-permissions`, on resume as well. The user's `ask` and `deny` rules are not supported.
- **Not verified**: how the classifier of `auto` judges calls to the `remote` MCP tools, and a real start in YOLO, have not been tested with a real account.
