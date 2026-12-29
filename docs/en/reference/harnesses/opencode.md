# opencode

- Checked against: `1.19.6`, 2026-12-29
- Source: [opencode documentation](https://opencode.ai/docs)

## Sign-in

Run `opencode auth login`, choose a provider, then sign in with a subscription or enter an API key. The provider's environment variable works too. `opencode auth list` shows the sign-ins and `opencode auth logout` removes one.

Credentials are in `~/.local/share/opencode/auth.json`.

## Configuration files

From lowest to highest precedence:

1. the organization's `.well-known/opencode`
2. `~/.config/opencode/opencode.json`
3. the file named by `OPENCODE_CONFIG`
4. the project's `opencode.json`
5. the `.opencode/` folder
6. the environment variable `OPENCODE_CONFIG_CONTENT`
7. settings managed by the organization

Interface settings are in `tui.json`. Instructions are in `AGENTS.md`, or `~/.claude/CLAUDE.md` when there is none. Skills are in `~/.config/opencode/skills`, `~/.claude/skills` and `~/.agents/skills`.

Compaction is set under `compaction`: `auto` (default `true`), `prune` (default `false`) and `reserved`.

## Permission modes

There is no global mode. Each tool is set to `allow`, `ask` or `deny` under `permission`:

```json
{ "permission": { "edit": "ask", "bash": { "*": "ask", "git status*": "allow" } } }
```

- The keys are `read`, `edit`, `glob`, `grep`, `bash`, `task`, `skill`, `lsp`, `question`, `webfetch`, `websearch`, `external_directory` and `doom_loop`.
- When several patterns match, the **last** one applies.
- Nearly everything is `allow` by default. `external_directory` and `doom_loop` ask, and reading `.env` is denied.
- `--auto` approves every call that is not denied.
- Tab switches between two primary agents: `build` (default) and `plan` (asks about edits and commands).

## Features

Subagents (general, explore, scout), skills, custom commands, plugins, MCP, LSP, formatters, snapshots, shared conversations, automatic and manual compaction (`/compact`).

## In sub2agent

- **Entry**: `sub --agent cloud:opencode` only. There is no cloud terminal mode.
- **Adding an account**: the portal offers no sign-in. Admins register a folder with `sub2agentd account add --config-dir`; the `auth.json` that opencode writes for an API key works too. Only OpenAI and Anthropic are supported.
- **Switched off**: its own tools except web fetch, and sharing, automatic updates, snapshots, LSP, formatters, project configuration, commands and plugins.
- **Permissions**: the server asks on its behalf. In the user settings, `permission.edit` and `permission.bash` can only be set as a whole; patterns for single commands are refused.
- **Limits**: conversations cannot be resumed in cloud workspaces.
