# Coding harnesses

How to sign in to each coding agent, its configuration files, permission modes and features, and how sub2agent uses it in the cloud. The facts come from the vendors' official documentation, and each page names the version and date it was checked against. What has neither an official source nor a test is marked "not verified".

## Overview

| | Sign-in | User configuration | Own permission control | Cloud entry |
| --- | --- | --- | --- | --- |
| [Claude Code](./claude.md) | subscription, Console, API key, cloud providers | `~/.claude/settings.json` | 6 modes and rules | terminal, ACP |
| [Codex](./codex.md) | ChatGPT, API key | `~/.codex/config.toml` | sandbox and approvals | terminal, ACP |
| [Antigravity CLI](./agy.md) | Google, Gemini API key | `~/.gemini/antigravity-cli/settings.json` | 4 modes and rules | terminal, ACP |
| [Pi](./pi.md) | subscription, API key | `~/.pi/agent/settings.json` | none | terminal, ACP |
| [omp](./omp.md) | subscription, API key | `~/.omp/agent/config.yml` | 4 modes, per tool | ACP |
| [opencode](./opencode.md) | subscription, API key | `~/.config/opencode/opencode.json` | allow / ask / deny per tool | ACP |

## Common to all in the cloud

- The vendor's CLI runs in a sandbox on the server with its own file and shell tools switched off. Files and commands go through the `remote` MCP server to your machine or cloud workspace.
- Admins add accounts on the portal's **Accounts** page. Users do not sign in to vendor accounts.
- Hooks, project MCP servers and extensions are not loaded.
- For user-level permissions, compaction, skills and plugins, see [Agent settings](../../guide/agent-settings.md).

Agents installed on your machine have none of these limits and use their own sign-in and configuration.

## Maintenance

After upgrading a version pinned in the `Dockerfile`, check the page again and update "Checked against" in both languages. `go test ./internal/drivers` fails while they differ.
