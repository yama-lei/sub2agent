# Configuration

The client and the server each use one TOML file. The examples below show common settings; anything you leave out uses the program's default.

## Client: `sub`

The client reads `~/.config/sub2agent/config.toml`, or `sub2agent/config.toml` below `XDG_CONFIG_HOME` when that is set. Name another file with `SUB2AGENT_CONFIG`, or with `--config` on commands that support it.

`SUB2AGENT_SERVER` and `SUB2AGENT_TOKEN` override the values in the file. When you change the server address, the client clears the old key and turns cloud sync off. `sub login` sets the server address and API key from one login string.

```toml
server = "https://agent.example.com"
default_agent = "codex"

[policy]
shell = "deny"
add_dirs = []

[terminal]
predict = "adaptive"
```

This example stops cloud agents from running commands on your machine through shell tools. The default is `allow`. Also read about [what local agents may do](../guide/architecture.md).

| Setting | Purpose |
| --- | --- |
| `server` | Server address: an HTTPS origin or a WebSocket session address. |
| `token` | API key from the team portal. Enter it with `sub login` to keep it out of command lines. |
| `default_agent` | The agent the picker lists first and the default for new sessions with `-p`. Initially `claude`. |
| `[policy].shell` | `allow` or `deny`: whether the client accepts shell calls. |
| `[policy].deny_paths` | More paths the file tools may not access. |
| `[policy].add_dirs` | Folders outside the working folder that file tools may write to. |
| `[tools].profile` | `auto` picks the tool names and argument formats that suit the cloud agent. |
| `[project]` | `sync_instructions`, `sync_skills` and `sync_safe_settings` control whether project instructions, skills and permitted settings are synced to the server. A skill folder may be a link to another place in the project; links out of the project are skipped. |
| `[transcript].mirror_local` | Whether to mirror transcripts of supported agents. |
| `[transcript].sync` | Whether to use cloud sync. `false` by default. Written by `sub login` and `/settings`; the server must have sync on for the key. |
| `[terminal].predict` | Local echo prediction for PTY: `adaptive`, `always` or `never`. |
| `[tui].theme` | Full-screen theme: `dark`, `light` or `none`. When unset, the previous theme is used. A non-empty `NO_COLOR` turns colors off. |
| `[tui].auto_update` | Whether a client installed globally with npm updates itself. On by default; `false` turns it off. |
| `[tui].notify` | Terminal notification at the end of a turn: `true` always, `false` never. When left out, only while the terminal is not focused. |

`[tools].bridge_local_mcp` and `[project].run_local_hooks` in older files are ignored, and removed the next time settings are saved. The client does not load project MCP servers or run hooks on your machine.

### Use several client configurations {#profiles}

One folder can hold `config.toml`, `work.toml` and `home.toml`. Each configuration path has its own Local Host, session index and input history. To find or rejoin a session, use the configuration and working folder it was started with.

```sh
sub --config ~/.config/sub2agent/work.toml
sub sessions --config ~/.config/sub2agent/work.toml
sub -r --config ~/.config/sub2agent/work.toml
```

- For a file named `config.toml`, the session index and log stay in `host/` beside it, the input history and Vim preference in `tui/`, and the theme keeps using the existing per-user setting.
- For any other name, these data and the theme are kept in `.sub2agent-state/<id>/` beside it. The ID comes from the file name. After renaming the file you see a different set of records; rename it back to see the old ones.
- When you upgrade from an older version that shared one index, custom configurations start with an empty list. The old files stay in place. See [A session is missing](../guide/troubleshooting.md#missing-session).

Keep configurations in your personal configuration folder, outside projects. The file tools refuse the configuration in use, a `config.toml` beside it and the client's state files, but they cannot recognize configurations with other names. Protect other paths with `[policy].deny_paths`. Before you allow shell access or start a local agent, read about [permissions on your machine](../guide/architecture.md).

### Full-screen interface

These settings are optional. The Go fallback client built with the current version keeps them. Older Go versions may refuse a `[tui]` table.

```toml
[tui]
theme = "dark"
notify = true
```

#### Automatic updates {#auto-update}

Turn off `auto_update` in `/settings`, or write the setting below. Clients up to 0.2.2 do not know it: remove it before you go back to one of them.

```toml
[tui]
auto_update = false
```

### Add local agents {#local-agents}

The client looks for `claude-agent-acp`, `codex`, `agy`, `pi-acp`, `pi`, `omp` and `opencode` on your `PATH`. To list another ACP v1 program you trust, add an entry at the end of the configuration. Use the program's real path, and list its arguments one by one in order.

```toml
[[local.agents]]
id = "review"
name = "Code review"
command = ["/opt/review/bin/review-agent", "--stdio"]
```

Reopen `sub` and choose **Code review**, or run `sub --agent local:review`. The program runs with your permissions and needs its own sign-in and environment.

- `id` must be unique in the file: 1 to 64 letters, digits, `-` and `_`. `claude`, `codex`, `agy`, `pi`, `omp` or `opencode` replaces the built-in entry of that name.
- The first item of `command` is the executable and the rest are its arguments. The Host starts it directly and does not interpret shell expressions.
- `prompt` can declare `image`, `audio` and `embedded_context` if the program supports them. Without it, only text is accepted.
- `translate = "opencode"` tells the Host that `command` is `opencode acp`, for example with a path of its own. It adds the [opencode commands](./cli.md#opencode), questions and subagent approvals. `translate = "codex"` is for `codex app-server`.
- `disabled = true` turns the entry off. To connect to a program once, use `sub run -- <program> [args...]`.

## Server: `sub2agentd`

The server reads `config.toml` in its working folder. Name another file with `SUB2AGENTD_CONFIG` or `--config`. Users, API keys and agent accounts live in the database. This example suits a service run from the repository with an HTTPS proxy on the host.

```toml
listen = "127.0.0.1:8443"
client_dir = "./bin/clients"
public_url = "https://agent.example.com"

[admin]
listen = "127.0.0.1:8444"

[sandbox]
engine = "bwrap"
bwrap_path = "/usr/bin/bwrap"
block_private_net = true
home = "/home/dev"
```

| Setting | Purpose |
| --- | --- |
| `listen` | Listen address of the gateway. |
| `data_dir` | Data folder. Defaults to `~/.local/share/sub2agent`. Its `homes/` holds each user's [agent settings](../guide/agent-settings.md). |
| `client_dir` | Folder with the binaries from `make clients`. Empty turns downloads off. |
| `public_url` | The external HTTP(S) origin, used in the portal's install and connection commands and for the MCP endpoint. |
| `[database].dsn` | Path of the SQLite file. Check it when you change the data folder. |
| `[security].master_key_file` | Path of the master encryption key. You can also provide the key with `SUB2AGENTD_MASTER_KEY`. |
| `[admin].listen` | Listen address of the portal. Empty turns the portal off. |
| `[sandbox]` | Bubblewrap and network isolation settings. |
| `[sandbox].home` | The HOME a CLI sees in the sandbox; its working folder is `<home>/<project>`. It is the same for every session, and an account's host name and device ID are fixed too, so it always looks like the same machine. Defaults to `/home/dev`. |
| `[binaries]` | Executable name or path of each agent CLI. |
| `[acp_binaries]` | Executables for agents that need an external ACP adapter. |
| `[workspace]` | [Cloud workspaces](/en/guide/cloud-workspaces) in the browser: `enabled`, `client_bin`, `max_running` (default 4), `idle_timeout` (default `10m`), `trusted_hosts`. |
| `[mcp]` | `enabled = true` turns on the [MCP endpoint for external agents](/en/guide/external-agents). Off by default. Needs an HTTPS `public_url` and the portal. |
| `[github]` | GitHub integration: `client_id` (device flow), `webhook_secret`, `api_url`, `web_url`. |
