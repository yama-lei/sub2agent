# Antigravity CLI (agy)

- Checked against: `1.6.4`, 2026-12-29 (there is no public Linux package for the image; admins mount the binary, so it is not pinned)
- Source: [Antigravity documentation](https://antigravity.google/docs)

## Sign-in

| Method | How |
| --- | --- |
| Google account | Choose "Continue with Google" on the first run of `agy`. Over SSH it prints a URL and takes the code from it |
| Enterprise SSO | Choose Advanced SSO on the first run |
| Gemini API key | Set `modelProvider: "gemini"` and the environment variable `GEMINI_API_KEY` |
| ADC | for enterprises |

Credentials are in the system keyring. `/logout` in a session signs out.

## Configuration files

| File | Content |
| --- | --- |
| `~/.gemini/antigravity-cli/settings.json` | user settings. `--settings` overrides them for one session |
| `~/.gemini/config/mcp_config.json` | MCP servers |
| `~/.gemini/config/hooks.json`, `.agents/hooks.json` | hooks |
| `AGENTS.md`, `GEMINI.md`, `.agents/rules/*.md` | project instructions |
| `~/.gemini/AGENTS.md`, `~/.gemini/GEMINI.md`, `~/.gemini/config/rules/` | global instructions |
| `.agents/skills/`, `~/.gemini/config/skills/`, `~/.agents/skills/` | skills |
| `.agents/plugins/`, `~/.gemini/config/plugins/` | plugins |

## Permission modes

| `agentMode` | Behavior |
| --- | --- |
| `default` | asks before changing files and running commands |
| `accept-edits` | accepts file changes in the workspace, still asks about commands |
| `auto` | runs commands in the sandbox, and judges the risk of those outside it |
| `plan` | researches and presents a plan first |

- The default is **`auto`** for personal accounts where the terminal sandbox is available, and `default` otherwise.
- Choose with `--mode=<mode>` or Shift+Tab.
- `toolPermission` is a second, global switch: `request-review` (default), `proceed-in-sandbox`, `always-proceed`, `strict`.
- Rules have the form `action(target)`, with the actions `command`, `read_file`, `write_file`, `read_url`, `execute_url`, `download_url` and `mcp`. Deny outranks Ask, which outranks Allow.
- MCP tools without a rule ask in both `default` and `auto`.
- `--dangerously-skip-permissions` skips every prompt.

## Features

Instructions and rules, skills, hooks, MCP, plugins, subagents, workflows, terminal sandbox, headless mode. `/compact` compacts the conversation. `agy conversations compact` only shrinks the files on disk and has nothing to do with the context.

## In sub2agent

- **Entry**: `sub pty agy` and `sub --agent cloud:agy`. The latter needs a version with the `agy acp` command.
- **Portal sign-in**: Google, import of existing credentials. The server renews sign-ins. For the environment variable it needs, see [Self-hosting](../../guide/self-host.md).
- **Switched off**: its own commands, file access and workflows. Besides deny rules, a hook refuses these tools before any prompt.
- **Permissions**: only the `remote` MCP tools can be used. In `sub` (ACP), file changes through them are not asked about in the `accept-edits` and `auto` modes, except for files that hold secrets or that other programs run, such as `.env*`, `.git` and `.vscode`. Remote commands run on your machine, outside agy's sandbox, so every mode asks about them. This also holds when the account starts in `auto`: switch to `default` to confirm each change. In `sub pty agy` the server does not know the mode, so file changes always ask. YOLO (`"toolPermission": "always-proceed"`) stops the prompts for MCP tools and the web, and does not wait for a plan to be reviewed (`artifactReviewPolicy` is set to `always-proceed` too); the built-in tools stay disabled. This is the only key read from the user's settings file.
- **Limits**: ACP sessions keep no history. Start a new conversation after a disconnect.
