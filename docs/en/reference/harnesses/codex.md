# Codex

- Checked against: `0.179.0`, 2026-12-29
- Source: [Codex documentation](https://developers.openai.com/codex)

## Sign-in

| Method | How |
| --- | --- |
| ChatGPT subscription | `codex login`, in the browser |
| Device code (beta) | `codex login --device-auth`. Must be enabled first in ChatGPT's security settings or the workspace settings |
| API key | `printenv OPENAI_API_KEY \| codex login --with-api-key` |
| Access token | for Enterprise automation |

`codex login status` shows the state and `codex logout` signs out. Credentials are in `~/.codex/auth.json` or the system's credential store, as `cli_auth_credentials_store` says (`file`, `keyring`, `auto`, `ephemeral`). `CODEX_HOME` moves the folder.

## Configuration files

From highest to lowest precedence:

1. command-line flags and `-c key=value`
2. the project's `.codex/config.toml`, in trusted projects only
3. `~/.codex/<name>.config.toml`, chosen with `--profile <name>`
4. `~/.codex/config.toml`
5. `/etc/codex/config.toml`

Organizations can limit the allowed values with `requirements.toml`. Instructions are in `AGENTS.md`. Skills are in `.agents/skills`, `~/.agents/skills` and `/etc/codex/skills`.

## Permission modes

Codex has two layers: the sandbox decides **what is possible**, and approvals decide **when to ask**.

| `sandbox_mode` | Allows |
| --- | --- |
| `read-only` | reading |
| `workspace-write` | writing in the working folder, without network access by default |
| `danger-full-access` | everything |

| `approval_policy` | Behavior |
| --- | --- |
| `on-request` | asks when something must leave the sandbox |
| `never` | never asks |
| `granular` | set per class: sandbox, rules, MCP, permission requests, skills |

- The common preset Auto is `workspace-write` with `on-request`.
- `--dangerously-bypass-approvals-and-sandbox` (`--yolo`) switches both layers off.
- `approvals_reviewer` is `user` or `auto_review`.
- The `untrusted` approval policy is retired. To distrust a project, use `trust_level = "untrusted"`.
- `.git`, `.agents`, `.codex` and `.aws` are protected, even in a sandbox that allows writing.

## Features

`AGENTS.md`, skills, MCP, hooks, plugins, apps, memories, subagents, web search, browser and computer use, automatic and manual compaction (`/compact`).

## In sub2agent

- **Entry**: `sub pty codex` and `sub --agent cloud:codex`. For the latter the server translates `codex app-server`, so no adapter is needed.
- **Portal sign-in**: device code, browser, import of `auth.json`, API key. The server renews sign-ins.
- **Switched off**: its own shell, image viewing, hooks, plugins, apps, memories, browser and computer use. The sandbox is always `read-only`, which limits the server side only.
- **Permissions**: asks only for `remote` MCP tools that change something. YOLO (`approval_policy = "never"`) stops that, but `--yolo` itself is not passed: it would also switch off Codex's sandbox on the server.
