# omp (Oh My Pi)

- Checked against: `19.4.11`, 2026-12-29
- Source: the documentation of [can1357/oh-my-pi](https://github.com/can1357/oh-my-pi/tree/v19.4.11) at this version's tag

## Sign-in

| Method | How |
| --- | --- |
| Subscription | `/login [provider]` in a session, or `omp login [provider]` |
| API key | the provider's environment variable, or `apiKey` in `models.yml` |
| Credential broker | an auth broker shared by several machines |

Credentials are in `~/.omp/agent/agent.db`, optionally encrypted with the system's credential store. `PI_CODING_AGENT_DIR` moves the folder. `--profile` or `OMP_PROFILE` uses `~/.omp/profiles/<name>/agent`.

## Configuration files

| File | Content |
| --- | --- |
| `~/.omp/agent/config.yml` | user settings |
| `.omp/config.yml` | project settings |
| `models.yml` | models and providers |
| `AGENTS.md` | instructions |
| `RULES.md` | rules kept in every turn |
| `skills/<name>/SKILL.md` | skills, one level deep only |

Change settings with `omp config list`, `set`, `reset` and `path`, or `/settings` in a session. omp does not read configuration from other agents' home folders.

Compaction is set under `compaction`: `enabled` (default `true`), `thresholdPercent`, `thresholdTokens`, `reserveTokens` (when unset, the larger of 16384 and 15% of the window) and `keepRecentTokens` (20000).

## Permission modes

| `tools.approvalMode` | Behavior |
| --- | --- |
| `always-ask` | asks about everything except reads |
| `always-ask-cached` | also asks before reading a file not approved yet, and remembers approved files and folders |
| `write` | allows reads and writes, asks before running commands |
| `yolo` (default) | does not ask |

- Tools are in three tiers: read, write and exec. MCP tools count as write.
- `tools.approval.<tool>` sets one tool to `allow`, `deny` or `prompt`.
- `tools.restrictedFolders` limits the folders it can use.
- On the command line use `--approval-mode`. `--auto-approve` and `--yolo` stop the prompts.

## Features

Models by role (default, smol, slow, plan, commit, vision, task and more), subagents, plan mode, LSP, MCP, plugins and a marketplace, skills, automatic and manual compaction (`/compact`).

## In sub2agent

- **Entry**: `sub --agent cloud:omp` only. There is no cloud terminal mode.
- **Adding an account**: the portal offers no sign-in. It works as for [Pi](./pi.md), with a separate account and folder. `agent.db` is not read.
- **Switched off**: its own tools, extensions, LSP, and skills and rules it finds by itself. Synced project skills and your global skills still work.
- **Permissions**: the server asks on its behalf, unless YOLO is chosen in `~/.sub2agent/omp.json`. omp's own `approvalMode` is not used, and a user's `config.yml` is not read.
