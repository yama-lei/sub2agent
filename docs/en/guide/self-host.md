# Self-hosting

## Deploy with Docker Compose (recommended)

Prepare a Linux host with Docker (including Compose v2.20 or newer) and open ports 80 and 443 to the internet. Then run:

```sh
git clone https://github.com/yama-lei/sub2agent
cd sub2agent/deploy/docker
docker compose up -d
docker compose logs sub2agentd | grep -i password
```

The default deployment works as follows.

- If there is no release image, the first `up` builds one from source, which takes a few minutes.
- The bundled Caddy finds the host's public IP and requests a Let's Encrypt IP certificate. Clients connect to `wss://<public IP>`.
- The first start creates the admin user `admin` and prints a one-time password to the log. That is the line `grep` shows. Open `https://<public IP>/`, sign in, change the password, then [add agent accounts and team users](#add-agent-accounts-and-team-users).

To change the defaults, copy `.env.example` to `.env`, uncomment the lines you need and run `docker compose up -d` again:

- `SUB2AGENT_HOST`: use a domain. Point its DNS at this host first; Caddy requests the certificate.
- `SUB2AGENTD_ADMIN_EMAIL` / `SUB2AGENTD_ADMIN_PASSWORD`: the admin's email and password for the first start.
- `COMPOSE_PROFILES=proxy` and `SUB2AGENTD_PROXY=http://mihomo:7890`: go out through a mihomo proxy when the host cannot reach the vendors directly, for example in mainland China. Create the proxy configuration first with `./mihomo-config.sh subscription.yaml > proxy/config.yaml`.
- If Cloudflare Tunnel or another entry point already handles TLS, use `compose.tunnel.yaml` and follow the notes at its top.

Data lives in the Docker volume `sub2agent_data`, which holds the SQLite database and the master encryption key. Back up both.

## Deploy without Docker

This example starts the service on a loopback address of a Linux host, then offers it to the team over HTTPS. You need Go 1.26 or newer, `make`, Bubblewrap (`bwrap`) and at least one agent CLI to offer. The CLI must be able to start inside the sandbox, for example from `/usr/local/bin`.

### Prepare agents for the full-screen client

For users to connect with `sub --agent claude`, both `claude` and `claude-agent-acp` must start inside the sandbox. For `sub --agent codex`, install a Codex CLI that supports `codex app-server`. The repository's Dockerfile already includes both sets of programs. If you need to name paths in a manual deployment, add these fields to the matching tables of the server configuration.

```toml
[binaries]
claude = "/usr/local/bin/claude"
codex = "/usr/local/bin/codex"

[acp_binaries]
claude = "/usr/local/bin/claude-agent-acp"
```

You also need to [set up accounts and user access](#add-agent-accounts-and-team-users). Every cloud session uses its own sandbox and one concurrency slot of an account. Drivers that only support a native terminal are available through `sub pty <name>`.

### Build the client and server

The server is written in Go: run `make build-server` in the repository root. To offer the Rust client for download in the portal, you also need rustup, Zig 0.15.2 and cargo-zigbuild 0.23.0. For macOS targets, point `SDKROOT` at an existing SDK, or let the build script download and verify a pinned SDK archive and extract what linking needs. Put `zig` on your PATH, then build the x64 and arm64 clients for macOS, Linux and Windows.

```sh
make build-server
(cd client && cargo install --locked cargo-zigbuild@0.23.0)
make clients
```

You can also put prebuilt `sub2agent-<os>-<arch>` files of the same version in `bin/clients`. Windows files keep their `.exe` extension. To run the service without client downloads, skip the client build and leave `client_dir` out of the configuration below.

On Debian or Ubuntu, install Bubblewrap with `sudo apt install bubblewrap`. The service checks its sandbox at startup. If the log says that it cannot create user namespaces, see [Troubleshooting](./troubleshooting.md).

### Create the configuration and start

Run `init` with a new configuration path, then add `client_dir` at the top level of the generated TOML. `init` overwrites its target, so edit the generated file for later changes. See the [configuration reference](../reference/configuration.md) for a server example.

```sh
./bin/sub2agentd init --config ./config.toml
```

```toml
client_dir = "./bin/clients"
```

```sh
./bin/sub2agentd serve --config ./config.toml
```

By default the service listens on `127.0.0.1:8443` and the portal on `127.0.0.1:8444`. In another terminal, run `curl -fsS http://127.0.0.1:8443/healthz` to check the service. On the first start, the log says how the admin signs in, with a one-time password unless you set `SUB2AGENTD_ADMIN_PASSWORD`.

## Add agent accounts and team users

1. On the server host, open `http://127.0.0.1:8444/` and sign in as the admin created on the first start. Change a temporary password when asked.
2. Under **Accounts**, add an agent account and follow the sign-in steps. The portal has sign-in flows for Claude, Codex and Antigravity. Which agents can run also depends on the CLIs installed on the host.
3. Under **Users**, create team users and choose the agents they may use. Give each user the server address and their sign-in details, and have them follow the [quick start](./quickstart.md) in their own terminal.

### How accounts are assigned

- New sessions use the accounts with the highest priority first. Within one priority, the account with the lowest share of its concurrency in use is chosen, then the one with the least quota used.
- An account whose `5h` or `weekly` quota is known to be used up, and has not reset yet, comes last. It is only used when no other account is available.
- After a 429, an account cools down for at least 5 minutes, or until the reset time the vendor gives, up to 6 hours. Running sessions keep their slot, and their usage still counts for their user.
- When every account is in use or cooling down, new sessions queue in order of arrival for up to 4 minutes. Older clients that cannot wait get an error at once.

### Daily budgets

Budgets count by UTC day. They are checked when a session starts and after each usage record. When usage reaches the budget, the server stops the session that produced it at once, even in the middle of a turn. The conversation is kept and can be resumed after the budget resets or an admin raises it.

Costs are estimated from a built-in price list. Models without a price are recorded at $0 and do not count against budgets. **All usage** lists these models.

## Portal pages

Everyone signs in to the same portal. Users see the **Console** pages, and admins also see **Administration**.

- **Dashboard**: today's turns, tokens and cost against the daily budget, usage over the last 14 days, available agents and running sessions.
- **Usage**: your usage by time range, agent and model, with details for each turn.
- **Sessions**: your session history. Only the name of the project folder is recorded, never its full path.
- **Agent settings**: default permissions, compaction, global skills and plugins of your own cloud agents. See [Agent settings](./agent-settings.md).
- **API keys**, **Get started**, **Profile**: manage your keys (rename, revoke), see the connection commands and change your password.
- **Overview** (admin): number of users, capacity and state of each agent's account pool, usage and rankings for everyone.
- **Accounts**, **Users** (admin): manage agent accounts and users. You can see and revoke a user's keys, or jump to their usage and sessions.
- **All sessions** (admin): everyone's sessions. You can end a running one.
- **All usage** (admin): usage by user, account, agent and model, with CSV export.
- **System** (admin): read-only service information such as version, listen addresses, sandbox and database location. To change settings, edit the server's `config.toml` and restart `sub2agentd`.

When the service restarts, sessions still marked as running are recorded as ended by the restart.

To use Antigravity's Google sign-in or its automatic renewal on the server, set `SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET` in the environment of `sub2agentd`. The repository's Compose file passes the variable of that name to the container.

Cloud `agy` offers both its native terminal (`sub pty agy`) and the full-screen ACP entry (`sub --agent cloud:agy`). The ACP entry needs an `agy` on the server that has the `agy acp` command, and no entry in `[acp_binaries]`. Cloud `agy` keeps no earlier sessions, so start a new conversation after reconnecting.

## HTTPS for a manual deployment

To open the service to your team, terminate TLS at your HTTPS proxy. Route `/` (the portal) to the portal listener, and only `/v1/*` and `/healthz` to the service listener. Keep the WebSocket upgrade for `/v1/session`, and set `public_url` to the HTTPS address your team uses, so that the portal generates matching install and connection commands. The repository has a [Caddy example](https://github.com/yama-lei/sub2agent/blob/main/deploy/docker/sub2agent.caddy).

For maintenance, back up the SQLite database, the master encryption key and the archive data. If you provide the master key through an environment variable, make sure you can provide the same key when restoring.

## Check the network path

PTY mode sends keys and screen updates constantly. On a slow connection, prefer a full-screen ACP entry such as `sub --agent codex`. Behind a proxy, test both the authenticated `/v1/me` request and the `/v1/session` WebSocket connection.

## Cloud pi, omp and opencode

The container includes pi 1.8.0, pi-acp 0.0.36, omp 19.4.11 and opencode 1.19.6. To enable ACP for them, add these entries to the matching tables of your `config.toml` and restart the service. All of them must pass the bwrap check.

```toml
[binaries]
pi = "pi"
omp = "omp"
opencode = "opencode"

[acp_binaries]
pi = "pi-acp"
omp = "omp"
opencode = "opencode"
```

For development, use a separate restricted folder whose `auth.json` holds one OpenAI or Anthropic API key in pi's format, with file mode 0600. Register it with `sub2agentd account add --agent pi --name pi-test --config-dir <folder>`. For omp, use a separate account and folder and replace pi with omp in the command. The folder must be visible to the server process. This mode does not read personal configuration, plugins or omp's account database, and does not renew OAuth sign-ins. Only give test users access.

For opencode, the `auth.json` that opencode writes for an API key works too. opencode runs over ACP only: its terminal mode is no longer offered, because its own tools would work on the server. Its file and shell tools are switched off for every agent and subagent, it reads no opencode configuration, command or plugin of a project, and it does not share conversations.

Clients use `sub --agent cloud:pi`, `sub --agent cloud:omp` or `sub --agent cloud:opencode`. Cloud ACP offers a filtered set of commands, including `/compact` and, in pi and omp, `/skill:<name>` for project skills, and by default every write or command needs its own approval, which users can change in their [agent settings](./agent-settings.md). Locally installed agents keep their own sign-in and permissions.

## Upgrading

The server and the clients upgrade separately, in any order. Older clients keep working with a newer `sub2agentd`, and newer clients with an older one. A new feature that needs both ends works once both have it. Every change is tested against the last release, both ways round.
