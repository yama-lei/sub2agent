# sub2agent

<p align="center">
  <img src="docs/public/shades.svg" width="160" alt="Shades, sub2agent pixel rabbit mascot">
</p>

<p align="center">
  <strong>Run coding agents anywhere, work on your own machine.</strong><br>
  An ACP client for local and cloud agents, and a self-hosted server that shares pooled agent accounts with your team.
</p>

<p align="center">
  <a href="https://yama-lei.github.io/sub2agent/en/">Documentation</a> ·
  <a href="https://yama-lei.github.io/sub2agent/">中文文档</a> ·
  <a href="https://github.com/yama-lei/sub2agent/releases">Releases</a> ·
  <a href="docs/en/integrations/herdr-app.md">Herdr App integration</a>
</p>

<p align="center">
  <img src="docs/public/demo.gif" width="760" alt="sub demo: the agent shows its plan, asks before an edit and runs the tests">
</p>
<p align="center"><sub>The scripted session of <code>sub demo</code>. Try it yourself: no login, no model, no files touched.</sub></p>

---

sub2agent has two parts. Use either one alone, or both together.

| | `sub2agent` (`sub`) | `sub2agentd` |
| --- | --- | --- |
| **What it is** | An ACP client with a full-screen terminal UI | A self-hosted agent proxy server |
| **Runs on** | Your machine: Linux, macOS or Windows | Your Linux server |
| **What it does** | Connects to local and cloud agents, manages sessions, background work and handoffs, and checks file and shell access on your machine | Manages agent accounts, users, API keys and usage, and runs each vendor CLI in its own sandbox |
| **On its own** | Works with the Claude Code, Codex, Antigravity, opencode, pi, omp or other ACP agent you already have installed | Serves ACP editors such as Zed through `sub acp` |

An API proxy shares model endpoints. `sub2agentd` shares the **whole agent**: the vendor's own CLI runs on the server with an account from the pool, while its file and shell tools run in the project on your machine. You need no vendor login and no copy of the repository on the server. What the agent reads, prompts and tool results included, still passes through the server to the model vendor.

## Try the full-screen client

The full-screen client needs version 0.2.0 or newer (`sub --version`). [Install it](#install-the-client) or [build it locally](#quick-start-dev) and run `./bin/sub`.

```sh
cd path/to/project
sub demo                    # look around with a scripted agent
sub                         # choose an agent
sub doctor                  # what works here, and how to get the rest
sub --agent local:codex     # use the locally installed Codex
sub --agent local:agy       # use the locally installed Antigravity CLI (agy acp)
sub --agent local:pi        # requires pi and pi-acp on PATH
sub --agent local:omp       # requires omp acp
sub --agent local:opencode  # requires opencode
sub --agent claude          # use the server's Claude Code
sub pty claude              # open Claude Code's own terminal UI
```

- **Local agents** use their own login and tools. Local Codex needs `codex app-server`. Local Claude Code uses `claude-agent-acp`. Local Antigravity needs an `agy` that has the `agy acp` command. You can also connect a trusted stdio ACP program directly with `sub run -- <command>`.
- **Cloud agents** require a server and a login string from **API keys** in the portal. Run `sub login` and paste it. For the full-screen client, the server needs an ACP-capable driver and an available account. Claude Code, Codex and Antigravity support ACP. Administrators can enable pi, omp and opencode in the [server configuration](docs/en/guide/self-host.md).
- **Background work** starts with `/bg` while a turn is running. To close the UI, use `/exit` and select **Continue in background**. Keep your machine and Local Host running, and stay connected for cloud work. A pending approval waits for your answer. Use **Alt+S** or `sub -r` in the same directory to return.
- **Handoff** is available after a turn ends. Run `/handoff`, pick the next agent and review the excerpts. **Ctrl+Y** confirms and **Esc** cancels. The approved text goes with your next message in a separate conversation. It names a local folder where the new agent can read this conversation in full and earlier ones of the project; **Tab** leaves the earlier ones out.

See the [quick start](docs/en/guide/quickstart.md) for a walkthrough and the [CLI reference](docs/en/reference/cli.md) for scripting, editor integration and session management.

[Herdr App integration](integrations/herdr-app/README.md) adds sub2agent to the launch menu, reports live agent status and has a page for sign-in, usage and account quota.

## Install the client

```sh
npm i -g sub2agent
```

The npm package installs `sub` and `sub2agent` and uses a small Node launcher to start the native x64 or arm64 binary. On macOS and Linux it then updates itself in the background (`auto_update = false` under `[tui]` turns that off); `sub update` does it at once. If your server offers downloads, use the installer from its portal to get a matching binary without Node.

```sh
curl -fsSL https://agent.example.com/install.sh | sh
```

Every release on GitHub carries the same binaries with a `SHA256SUMS` file and build provenance (`gh attestation verify <file> -R yama-lei/sub2agent`). The server image is `ghcr.io/yama-lei/sub2agentd:<version>`.

## Deploy the server

On a Linux host with Docker, ports 80 and 443 open to the internet:

```sh
git clone https://github.com/yama-lei/sub2agent && cd sub2agent/deploy/docker
docker compose up -d
docker compose logs sub2agentd | grep -i password   # the admin's one-time password
```

Caddy finds the host's public IP and requests a Let's Encrypt certificate. When no release image is available, Compose builds one from the checkout. Open `https://<public IP>/`, sign in as `admin` and add an agent account under **Accounts**. Grant users access to the agent under **Users**. For a domain, a proxy, or a custom admin login, copy `.env.example` to `.env` and follow [Self-hosting](docs/en/guide/self-host.md).

## Releasing

Tag a commit on `main` with `vX.Y.Z` and push the tag. `.github/workflows/release.yml` builds every binary once (`make dist`), tests them on Linux, macOS and Windows, and publishes the same files to the GitHub Release, npm and ghcr.io. A tag such as `v0.2.0-rc.1` makes a pre-release, published on npm under the `next` dist-tag.

npm accepts the workflow through trusted publishing, so no npm token is stored. Each of the eight packages (`sub2agent`, `sub2agent-cli` and `@sub2agent/{darwin,linux,win32}-{arm64,x64}`) needs it set once on npmjs.com: **Settings → Trusted publishing → GitHub Actions**, repository `yama-lei/sub2agent`, workflow `release.yml`, environment `npm`.

If only the npm job fails, fix the settings and re-run the failed jobs. Packages that are already published are skipped. To publish by hand instead, run `npm login`, download `dist.tar` from the workflow run's `dist` artifact so the binaries stay identical, unpack it and run `scripts/npm-publish.sh dist/npm`.

## Documentation

Read it online in [English](https://yama-lei.github.io/sub2agent/en/) or [中文](https://yama-lei.github.io/sub2agent/).

| English | 中文 |
| --- | --- |
| [Quick start](docs/en/guide/quickstart.md) | [快速开始](docs/guide/quickstart.md) |
| [Self-hosting](docs/en/guide/self-host.md) | [自建服务](docs/guide/self-host.md) |
| [Cloud workspaces](docs/en/guide/cloud-workspaces.md) (agents on a GitHub repository, in the browser) | [云端工作区](docs/guide/cloud-workspaces.md) |
| [External agents over MCP](docs/en/guide/external-agents.md) (let Claude, ChatGPT or Cursor use your sessions and machines) | [连接外部 Agent](docs/guide/external-agents.md) |
| [CLI commands](docs/en/reference/cli.md) | [CLI 命令](docs/reference/cli.md) |
| [Configuration](docs/en/reference/configuration.md) | [配置文件](docs/reference/configuration.md) |

Preview the site locally with Node.js 24. Change a page in both languages: English pages are in `docs/en`.

```sh
npm --prefix docs ci
npm --prefix docs run dev
```

The **Docs** workflow builds documentation pull requests. To enable it for the first time, set **Settings → Pages → Build and deployment → Source** to **GitHub Actions** in the GitHub repository. After that, documentation changes on `main` are deployed, and **Actions → Docs** publishes `main` by hand.

## Quick Start (Dev)

Install Go 1.26 or newer for the server and comparison tests, and Rust via `rustup` for the client. The Rust workspace pins its toolchain in `client/rust-toolchain.toml`. Run `make` to list the targets.

```sh
make build           # Rust bin/sub2agent and bin/sub, Go bin/sub2agentd
make check           # Go checks and cross-build, Rust fmt, clippy and tests
make install         # into ~/.local/bin; PREFIX=/usr/local copies with sudo
make build-server    # server only, Go toolchain
make build-client    # native client only, Rust toolchain
```

Release builds use Zig 0.15.2 on PATH and cargo-zigbuild 0.23.0. For macOS targets, set `SDKROOT` to an installed SDK or let `scripts/darwin-sdk.sh` download a checksum-pinned SDK archive and extract only the required linker stubs and metadata. Linux builds need curl, tar, xz and sha256sum for that step. The npm packaging step also needs Node.js 24. Run these commands on Linux to prepare and test the artifacts locally.

```sh
(cd client && cargo install --locked cargo-zigbuild@0.23.0)
make cross-rust      # six client binaries for Linux, macOS and Windows
make dist            # server, clients, manifests and npm packages in dist/
scripts/npm-smoke.sh dist/npm
```

The client is built from the Rust workspace in the client directory. Clients and servers can be upgraded in any order, and conversations that are open keep the version they started with.

## Vendor API-key accounts

In the admin portal, open **Accounts → Add account**, select **Codex** or **Claude Code**, and select **API key**. Use an OpenAI Platform key for Codex or a Claude Console key for Claude Code. These accounts use vendor API billing. They share the agent's pool with subscription accounts, ordered by priority.

Both kinds of API-key account can be pointed at a custom endpoint (a relay, a gateway, a self-hosted proxy) in the **Endpoint** field; leave it empty to use the vendor's own API. The endpoint must be `https://` (plain `http://` is accepted only for this machine), and every session of the account sends its key there. Replacing the key keeps the account's endpoint unless the replacement names a new one.

From the server CLI, pipe a key on stdin to `sub2agentd account add --agent codex --method codex-apikey --name openai-production` or `sub2agentd account add --agent claude --method claude-apikey --name anthropic-production`. Add `--endpoint https://relay.example/v1` to spend the key at that endpoint. Use **Replace API key** in the portal, or pass `--replace ACCOUNT_ID` in place of `--name` to update the credential for new sessions. `sub2agentd account ls` shows account IDs and methods.

## Server Sandbox

`sub2agentd` runs every vendor CLI inside `bwrap` and **refuses to start** when bwrap cannot create its sandbox. There is no silent fallback.

- **Debian / most distros**: `apt install bubblewrap`.
- **Ubuntu 23.10+**: AppArmor blocks unprivileged user namespaces. Load the bundled profile:
  ```sh
  sudo install -m 0644 deploy/apparmor/bwrap /etc/apparmor.d/bwrap
  sudo apparmor_parser -r /etc/apparmor.d/bwrap
  ```
- **Docker**: the host kernel must allow user namespaces, and the container needs `--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined`.
- **Development only**: `[sandbox] engine = "none"` runs CLIs unisolated and logs a warning on every start and session.


## Credits & Acknowledgements
We draw inspiration from the following works and part of them are a component of our project:
- [cc-remote: use remote claude code in acp mode at local](https://github.com/AkaraChen/cc-remote)
- [magpie: a](https://github.com/yetone/magpie)

The name and UI draws inspiration from [sub2api](https://github.com/Wei-Shaw/sub2api)
