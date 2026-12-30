# CLI commands

`sub` and `sub2agent` are the same Rust client. Running `sub` in an interactive terminal opens the built-in full-screen interface. The cloud service, `sub2agentd`, runs on Linux.

## Choose an agent

| Command | Purpose |
| --- | --- |
| `sub`, `sub ui` | Open the agent picker in the current folder. |
| `sub --agent codex` | Open cloud Codex in full screen. Also written `--agent cloud:codex`. |
| `sub --agent local:claude` | Use this machine's Claude Code adapter in full screen. |
| `sub run -- <program> [args...]` | Connect directly to a program that speaks ACP v1 over stdio. It manages its own sessions and usually has no Local Host background features. |
| `sub codex`, `sub pty codex` | Open the server's Codex in its own terminal UI, with the PTY options and native session IDs. |
| `sub doctor` | Check the configuration, server and key, local agents and Local Host, and show how to install or connect what is missing. Exits with 0 when an agent can start and nothing is broken, otherwise 1. |
| `sub demo` | Try the interface with a scripted agent. No login, and no files are read or changed. |
| `sub update` | Upgrade a client installed globally with npm. For other installations, and on Windows, only show how to update and exit with 1. |
| `sub --help`, `sub --version` | Show help and version. |

The full-screen commands accept `-C` or `--cwd` for the working folder and `--config` for the client configuration. This example starts local Codex in a subfolder.

```sh
sub --agent local:codex -C ./project
```

The interface shows options such as `/model`, `/effort` and `/mode` according to what the agent offers. For a native terminal, use `sub pty codex --model <model> --cwd ./project`. Cloud agents in full screen need a driver that supports ACP. Claude, Codex and Antigravity (`agy`) do, and admins can enable ACP drivers for pi, omp and opencode. pi keeps its PTY mode, while omp and opencode only offer ACP. What is available also depends on the CLIs, accounts and access your admin has set up.

### opencode commands {#opencode}

`sub --agent local:opencode` runs your own opencode with its sign-in, `opencode.json`, custom commands, skills and MCP servers. Everything opencode lists over ACP appears after `/`: `/init`, `/review`, your commands from `opencode.json` or `.opencode/command/`, MCP prompts and skills. The Host adds commands of opencode's own terminal UI:

| Command | Purpose |
| --- | --- |
| `/undo` | Take back your last message and its file changes. The message returns to the input. Repeat it to go further back. Files are only restored in a git repository. |
| `/redo` | Bring back what `/undo` took back. |
| `/compact`, `/summarize` | Summarize the conversation to free context. |
| `/share`, `/unshare` | Publish the conversation on opencode's website and show the link, or take it down. Anyone with the link can read it. |
| `/mcps` | List MCP servers. `/mcps connect NAME` and `/mcps disconnect NAME` switch one. |
| `/skills` | List skills. |

`/models`, `/variants` and `/agents` open the model, effort and mode settings. `/new`, `/sessions`, `/export`, `/copy`, `/themes` and `/help` are those of `sub`. Commands that only fit opencode's own UI, such as `/fork`, `/timeline` and `/editor`, say what to use instead. A command of your own with the same name goes first.

A message that starts with a slash but is no command, such as a path, is sent to the model. Todo lists appear as the plan, and questions and approvals of subagents appear as dialogs.

In the cloud, opencode offers `/init`, `/review` and `/compact` only. Conversations cannot be resumed after the cloud session has ended.

## Manage sessions {#sessions}

These commands use the Local Host, a background process on your machine. Run them from the original working folder with the same client configuration. Start with `sub sessions` and use the `s_…` ID from its first column.

| Command | Purpose |
| --- | --- |
| `sub sessions` | List the session IDs, agents, states and titles of the current folder. |
| `sub sessions --json` | Print a JSON array. Select a session by `session_id`, follow progress with `status`, check `live` to see whether you can rejoin it directly, and `background` to see whether this turn may run in the background. `native` marks one made by the agent's own program and not opened here yet; `open_elsewhere` one that another program may have open. |
| `sub -c`, `sub --continue` | Continue the newest conversation of this folder. One made by the agent's own program counts only after you opened it here once. |
| `sub -r`, `sub resume` | Choose from this folder's sessions. |
| `sub -r "Login tests"` | Find a session by title. If several match, choose from the list. |
| `sub --resume=<ID>`, `sub resume <ID>` | Join an existing session. If its process has ended, try to resume it from history the agent supports. |
| `sub attach <ID>` | Join only a session that is still running or connected. Use `resume` for an unloaded one. |
| `sub stop <ID>` | Ask the session's current turn to stop and discard its messages queued on the Host. This affects every terminal in that session; other sessions continue. |
| `sub host status` | Show the Local Host's version, number of sessions and address. |
| `sub host stop` | Stop an idle Host. Refused while a terminal is connected or a task runs. |
| `sub host --foreground` | Run the Host in the foreground for debugging. Normally it starts when needed. |

The list also holds what you started in Claude Code, Codex, pi or oh-my-pi itself: the newest 50 of each in this folder. Opening one continues the same session in the agent's own files, so you can go back to its own program later. Do not use both at the same time: `may be open elsewhere` warns of that, but nothing prevents it.

`sessions`, `attach`, `resume` and `stop` all accept `-C <folder>` and `--config <file>`. To stop a task, copy the whole `s_…` ID; titles and ID prefixes do not work. `Stopping` means the Host accepted the request. Run `sub sessions` again to see the result.

### Full-screen commands and keys

Enter `/` to see the available commands. Choose with ↑↓, complete with Tab and run with Enter. Commands differ between agents. If an agent has a command of the same name, prefer the full command from this table.

| Action | Effect |
| --- | --- |
| `/resume [text]`, Alt+S | Choose from this workspace's live sessions and history. |
| `/attach` | List only other sessions of this folder you can rejoin directly. |
| `/rename <title>` | Set a one-line title for this session on your machine, up to 128 characters. |
| `/background`, `/bg` | Keep the running turn and return to the agent picker once the Host confirms. |
| `/exit`, `/quit` | Leave the interface. During a turn, choose to stop it, move it to the background or stay. |
| `/clear`, `/new` | Start a new session with the current agent. |
| `/agent` | Switch agents. Start fresh, or preview a handoff once the turn has ended. |
| `/handoff` | Choose another agent and preview the text. Ctrl+Y confirms, Esc cancels, Tab adds or leaves out the project's earlier conversations. |
| `/diff` | Show changes in the whole Git workspace, including those of other sessions in the folder. |
| `/copy`, `/export` | Copy a reply or code, or export the conversation as Markdown. |
| `/status`, `/context`, `/account` | Show the session and server connection, context use, and account and usage. |
| `/settings`, `/theme`, `/vim` | Configure the connection and policy, choose a theme, or toggle Vim keys. |
| Ctrl+O | Show the full conversation. `/` searches, `{` and `}` jump between your messages, and `?` shows the keys. |
| Ctrl+S, Ctrl+R | Stash or restore a draft, and search the input history. |
| Shift+Enter or Ctrl+J | Insert a line break. During a turn, Enter queues the message. |
| Esc | Close the current panel. In a conversation, interrupt the running task. |

When you switch sessions with **Alt+S** in the same interface, unsent drafts, text stashed with Ctrl+S and images still being read stay with their session. Switch back to continue editing. These drafts are not kept after you exit.

**Rejoining** keeps the original agent and its current task. A **handoff** creates a new session and sends the filtered first request and recent excerpts with your next ordinary message. The current turn, queued messages and local commands must finish first. It also names a local folder with the full visible conversation for the new agent to look things up in. The excerpts leave out tool content, code blocks and common credentials, but check the target and the actual text before you confirm. See [background work and handoffs](../guide/quickstart.md#background) for the steps.

### Codex workflows

| Input | Action |
| --- | --- |
| `/model`, `/effort` | Choose from the models and reasoning efforts the service offers. Takes effect on the next turn. |
| `/plan [task]`, `/plan off` | Use Codex Plan mode, or return to the default mode. |
| `/compact` | Ask Codex to compact the conversation's context. |
| `/review` | Review the current changes. Locally, `/review branch main` and `/review commit <SHA>` also work. In the cloud, a review instruction asks the agent to use this machine's tools. |
| `/skills`, `/skills <name> [task]` | List the skills, then invoke one. |
| `/mcp` | Show MCP tool names. In the cloud, only `remote` is shown. |
| `/init` | Ask Codex to write project instructions, and to ask before changing an existing AGENTS.md. |

## Scripting

`-p` or `--print` sends one message and exits. Name the agent with `--agent` to be explicit about where it runs. Without it, a new session uses `default_agent`. You can combine a prompt with standard input; piped content is added after the prompt.

```sh
sub --agent local:codex -p "List the project's test entry points"
git diff | sub --agent claude -p "Review this change" --output-format json
```

Output formats are `text` (default), `json` and `stream-json` (one event per line). Scripting mode refuses permission requests that need an answer. It is not a read-only mode: the agent can still use tools that need no approval.

| Exit code | Meaning |
| --- | --- |
| `0` | Finished normally. |
| `1` | The turn failed or ended early, or the connection broke. |
| `2` | The command line or input is wrong. |
| `3` | The agent needs a login, or the server and key a cloud agent needs are not set up. |
| `4` | A permission request was refused and the turn then ended normally. |
| `130` | The task was interrupted. |

## Connect and sync

| Command | Purpose |
| --- | --- |
| `sub acp --login` | Enter the server address and API key in the terminal. They are saved once verified. |
| `sub init --server https://agent.example.com` | Write the server address. With `SUB2AGENT_TOKEN` or `--token`, the key is verified first. `--agent` sets the default agent. |
| `sub login` | Get the session archive key with your portal password. The password is not written to the configuration. |
| `sub sync [ID...]` | Upload this project's local transcripts that the archive lacks. Uses Claude by default; pass `--agent codex`, `--agent pi` or `--agent omp` for others. `--cwd` selects the project. It lists the plan and asks first; `--yes` skips the question. |
| `sub mcp serve` | Share the current folder with the [external agents](/en/guide/external-agents) you allow in the portal, until Ctrl-C. Read only by default; `--allow-write` lets them write files, and `--allow-shell` also run commands. `--cwd` selects the folder and `--name` the machine name shown in the portal. |

`sub sync` uses the IDs of Claude's own records. In the full-screen interface, `/login` and `/logout` come from the agent and appear only when it supports them.

## Editors and other interfaces

In an editor that supports ACP, set the executable to `sub` and pass the arguments below as separate items. For example, use `["acp", "cloud:codex"]` for a cloud project managed by your Local Host.

| Command | Connection |
| --- | --- |
| `sub acp cloud:codex` | Connect to the cloud through the Local Host. The working folder comes from the ACP session, the server address and key from the Host's configuration. |
| `sub acp local:codex` | Start this machine's Codex through the Local Host. |
| `sub acp codex` | Connect the editor directly to the cloud adapter. The existing overrides such as `--cwd` and `--model` work. |

## Server

| Command | Purpose |
| --- | --- |
| `sub2agentd init` | Write a default server configuration. Use it with a new path. |
| `sub2agentd serve` | Start the gateway and portal. |
| `sub2agentd user create --name alice --email alice@example.com` | Create a user and print an API key and a one-time portal password for that email. |
| `sub2agentd user ls` | List the team's users. |
| `sub2agentd user role alice admin` | Set a user's role: `admin` or `user`. |
| `sub2agentd user password alice` | Create a one-time portal password for a user. |
| `sub2agentd account ls` | Show the agent account pool. |
| `sub2agentd account enable <id-or-name>` | Enable an account. |
| `sub2agentd account disable <id-or-name>` | Disable an account. |

Put `--config` after the action and before positional arguments.

```sh
sub2agentd user ls --config ./config.toml
```
