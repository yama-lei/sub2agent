# Quick start

Run `sub` in a project folder to use local or cloud agents in the same full-screen interface. If you only use local agents, skip the cloud setup.

## Install the client

With Node.js and npm installed, get the client from npm.

```sh
npm install -g sub2agent
sub --version
sub --help
```

You can also use the install script from **Get started** in your team portal. It installs to `~/.local/bin` on macOS and Linux, and to `%LOCALAPPDATA%\Programs\sub2agent` on Windows. On Windows, reopen PowerShell afterwards.

To look at the interface first, run `sub demo`. It plays a scripted session: no login, no model, and none of your files are read or changed.

![sub demo: a plan, an approved edit and a test run](/demo.gif)

On macOS and Linux, a client installed globally with npm updates itself. When you open the interface it checks at most once a day, installs a new version in the background and uses it from the next start; open conversations are not affected. You can also run `sub update` at any time. On Windows and for other installations nothing is installed by itself, and `sub update` says how to update. To turn this off, see [the full-screen settings](../reference/configuration.md#auto-update).

This guide describes the Rust client in the current source. If the help does not list `--agent` and `sessions`, use a client version that has them, or run `make build-client` in the repository root and start `./bin/sub`. The build needs the Rust toolchain named in `client/rust-toolchain.toml`.

### Check the client from source {#verify-client}

On macOS or Linux, you can check the client with the test agent in the repository. The conversation below stays on your machine and needs no login or model quota. The first build may download dependencies.

```sh
make build-client
(cd client && cargo build --locked -p sub-mock-agent --target-dir target)
./bin/sub --version
./bin/sub run -p "hello" -- ./client/target/debug/sub-mock-agent
```

The output should contain `You said: hello`. Then run `./bin/sub run -- ./client/target/debug/sub-mock-agent` to open the full-screen interface. Enter `plan` to see a plan, `edit` to see a simulated approval and `/exit` to leave. This example connects to the test program directly over stdio. To check background work and reattaching, choose an agent managed by the Local Host as described below.

## Prepare an agent

### Local

Install the agent, sign in the way it asks you to, and make sure your terminal finds its program. The built-in local Codex uses `codex app-server`, and local Claude Code uses `claude-agent-acp`. Local Antigravity uses `agy acp`: [install agy](https://antigravity.google/docs/install?tab=cli) and run `agy` once to sign in. Local pi needs both pi and svkozak's pi-acp: `npm install -g @earendil-works/pi-coding-agent@1.8.0 pi-acp@0.0.36`. Local omp uses `omp acp`, and local opencode uses `opencode acp`: `npm install -g opencode-ai`, then sign in with `opencode auth login`. You can [add other ACP programs](../reference/configuration.md#local-agents) that speak over stdio.

### Cloud

1. Open the server address your admin gave you and sign in with your username or email and portal password. If the password is temporary, set your own first.
2. Open **API keys**, choose **+ New key** and copy the **login string** it shows. It starts with `sublogin_` and holds the server address and the key, so keep it as private as a password. To sync conversations between machines, tick the sync option when you make the key and enter your portal password. It is off by default.
3. Run the command below and paste the login string. Once it is verified, the client saves it to its `config.toml`.

```sh
sub login
```

Your admin [deploys cloud agents on the server](./self-host.md). You only install the client. The full-screen interface needs a server driver that supports ACP, access for your user, and an available account for that agent.

## Start a task in your project

```sh
cd path/to/project
sub
```

If no agent can start on the first run, the list offers **Connect to a server** and **Try the demo**, and shows which local agents are missing and why.

In the **Agent** list, type a name to search, choose with ↑↓ and press Enter to open. `local` or `cloud` beside the name tells where the agent runs. Try asking "Read the README and tell me how to run the tests". Press Ctrl+O for the full conversation and enter `/help` to see the available commands.

You can also name the agent. Each of these commands starts one session; pick the one you need.

```sh
sub --agent local:codex  # local Codex, full screen
sub --agent local:pi     # local pi
sub --agent local:omp    # local oh-my-pi
sub --agent local:agy    # local Antigravity
sub --agent local:opencode  # local opencode
sub --agent claude       # cloud Claude Code, full screen
sub codex                # cloud Codex in its own terminal UI
```

## Keep working after you exit {#background}

Suppose you want to do something else while tests run. These steps apply to full-screen sessions managed by the Local Host, the background process on your machine.

1. Enter `/rename Login tests` to name the session, then ask the agent to run the tests.
2. While the turn runs, enter `/bg` to move it to the background and return to the agent list. To close the interface instead, enter `/exit`, select **Continue in background** and wait for the confirmation before closing the terminal.
3. Choose another agent and start working. Press **Alt+S** to return to the session list and search for "Login tests". If you have exited, run `sub -r` in the original folder. When you see `waiting`, open that session and answer its request.

Permission to run in the background covers the current turn only. If messages are still queued, take them back with ↑ or wait until they are done. Several sessions can change the same folder at once, so coordinate their edits. Keep your machine and the Local Host running; cloud sessions also need a connection. See [Troubleshooting](./troubleshooting.md#background) for closed terminals, lost connections and restarts.

## Hand over to another agent

When the current turn and queued work are finished, enter `/handoff` and choose the target agent. Check the target, where it runs and the handoff text, then press **Ctrl+Y** to confirm or **Esc** to cancel. After confirming, enter the next message in the new session, for example "Add a test based on the analysis above". The handoff text is sent with that message, and the original session is kept.

The Local Host also writes the visible conversation in full to a private folder on your machine, together with up to 50 earlier conversations of the same project, and the handoff text names that folder. The new agent can look things up there with its own file tools. In the preview, **Tab** leaves the earlier conversations out. Folders are under `~/.local/state/sub2agent/handoff` (or `$XDG_STATE_HOME`), and a later handoff removes those older than 14 days. `deny_paths` applies to them. Cancelling a preview does not delete its folder.

These files keep messages, code blocks included, and one line per tool call. Tool output, reasoning and lines that look like secrets are left out. Earlier conversations come from sessions open in the Local Host and from the local records of Claude Code, Codex, pi and omp. Closed Antigravity and opencode sessions, and sessions that exist only in the cloud, are not included.

The handoff text itself contains excerpts of the conversation. Tool output, approvals and running processes do not move. The client filters common secrets, but check the preview for private content yourself. To return to an existing session, use **Alt+S** instead.

## Turn on session sync {#enabling-transcript-sync}

Claude, Codex, pi and omp can mirror their transcripts to your machine. Cloud sync also keeps an encrypted archive on the server, so you can continue a conversation on another machine. It is off by default. Tick it when you make a key, or turn it on later: run `/settings` in the full-screen client, press Enter on **cloud sync** and type your portal password. Press `x` to turn it off.

The login string of a syncing key is shown only once, when the key is made. For another machine, make another key. Changing your portal password does not interrupt devices that already sync. The archive restores history; running tasks still belong to their original Local Host. See [How it works](./architecture.md) and the [CLI reference](../reference/cli.md).
