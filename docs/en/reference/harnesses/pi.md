# Pi

- Checked against: `1.8.0`, ACP adapter pi-acp `0.0.36`, 2026-12-29
- Source: the documentation in the npm package [`@earendil-works/pi-coding-agent`](https://www.npmjs.com/package/@earendil-works/pi-coding-agent)

## Sign-in

| Method | How |
| --- | --- |
| Subscription | Run `/login` in a session and choose the provider |
| API key | Save it with `/login`, or set the provider's environment variable |

Credentials are in `~/.pi/agent/auth.json`.

## Configuration files

| File | Content |
| --- | --- |
| `~/.pi/agent/settings.json` | user settings |
| `.pi/settings.json` | project settings, override the user's |
| `~/.pi/agent/models.json`, `mcp.json`, `keybindings.json` | models, MCP servers, key bindings |
| `~/.pi/agent/AGENTS.md`, `SYSTEM.md` | global instructions, system prompt |
| `extensions/`, `skills/`, `prompts/`, `themes/` in `~/.pi/agent/` | extensions, skills, prompt templates, themes |
| `~/.agents/skills/`, `.agents/skills/` | skills shared with other agents |

Compaction is set under `compaction`: `enabled` (default `true`), `reserveTokens` (16384) and `keepRecentTokens` (20000). It can be overridden per model.

## Permission modes

**None.** Pi does not ask before it runs a tool and has no built-in sandbox. The vendor suggests running it in a container, or adding approvals with an extension.

`defaultProjectTrust` (`ask`, `always`, `never`) only decides whether a project's `.pi/` is loaded. It does not control tools.

## Features

MCP, extensions, packages, skills, prompt templates, themes, session branches, automatic and manual compaction (`/compact`). There are no built-in subagents and no plan mode.

## In sub2agent

- **Entry**: `sub pty pi` and `sub --agent cloud:pi`.
- **Adding an account**: the portal offers no sign-in. Admins register a folder with `sub2agentd account add --config-dir`; see [Self-hosting](../../guide/self-host.md). Only API keys of OpenAI and Anthropic are supported.
- **Switched off**: its own tools and every extension except MCP.
- **Permissions**: over ACP the server asks on its behalf. The terminal entry **does not ask**, and the session does not start if your setting is `ask`.
