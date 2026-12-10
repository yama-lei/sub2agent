# sub2agent (`sub` / `sub2agentd`) Agent多人共享的新尝试

以不反代的形式共享Agents订阅： Agents跑在云端，不需要担心本机环境设置；

Instead of spoofing upstream HTTP APIs or replaying OAuth tokens over HTTP, `sub2agent` runs **genuine official coding CLIs** (`claude`, `codex`, `gemini`, `opencode`, `pi`, `agy`) inside isolated server sandboxes, streams their native interactive **PTY** (or structured **ACP**) over a single outbound WebSocket, executes all tools locally on the user's machine via **Reverse-MCP**, and mirrors transcripts locally for seamless native resumption.

- **`sub2agentd` (Server)**: Linux single binary managing WSS sessions, reconnect spool, built-in account pool & scheduling (`config.toml`), per-session OS sandboxes (`bwrap`), multi-agent CLI drivers, passive usage/rate-limit tapping, and hidden `_mcp-shim` / `_xclip-shim` helpers.
- **`sub` / `sub2agent` (Client)**: Cross-platform single binary (macOS / Linux / Windows) providing lossless PTY rendering, zero-trust local policy gate (approvals come from each CLI's own prompt), Harness-native local tools, project-level config syncing, local transcript mirroring, `@file` & clipboard image bridging, and optional ACP output.

## Install the client

```sh
npm i -g sub2agent
```

This installs the `sub` and `sub2agent` commands: the native client for your platform (macOS, Linux, Windows; x64 and arm64), started by a small Node launcher. A `sub2agentd` server also serves its own matching client without Node:

```sh
curl -fsSL https://<your-server>/install.sh | sh
```

Every release on GitHub carries the same binaries with a `SHA256SUMS` file and build provenance (`gh attestation verify <file> -R yama-lei/sub2agent`). The server image is `ghcr.io/yama-lei/sub2agentd:<version>`.

## Deploy the server

On a Linux host with Docker, ports 80 and 443 open to the internet:

```sh
git clone https://github.com/yama-lei/sub2agent && cd sub2agent/deploy/docker
docker compose up -d
docker compose logs sub2agentd | grep -i password   # the admin's one-time password
```

No configuration is needed: Caddy finds the host's public IP and gets a Let's Encrypt certificate for it, and the image is built from the checkout when no release image is available. Open `https://<public IP>/admin/` and sign in as `admin`. For a domain, a proxy, or the admin's own email and password, copy `.env.example` to `.env` (see [自建服务](https://yama-lei.github.io/sub2agent/guide/self-host)).

## Releasing

Tag a commit on `main` with `vX.Y.Z` and push the tag. `.github/workflows/release.yml` builds every binary once (`make dist`), tests them on Linux, macOS and Windows, and publishes the same files to the GitHub Release, npm and ghcr.io. A tag such as `v0.2.0-rc.1` makes a pre-release, published on npm under the `next` dist-tag.

The first npm release is published by hand, because npm trusts a workflow only for packages that already exist:

```sh
npm login                                  # an account that owns the npm org "sub2agent"
make dist VERSION=0.1.0
scripts/npm-publish.sh dist/npm            # skips whatever is already published
```

Then, for each of the eight packages (`sub2agent`, `sub2agent-cli` and `@sub2agent/{darwin,linux,win32}-{arm64,x64}`), open **Settings → Trusted publishing** on npmjs.com and add GitHub Actions with repository `yama-lei/sub2agent`, workflow `release.yml` and environment `npm`. Also create the `npm` environment under the GitHub repository's **Settings → Environments**. After that, push the tag `v0.1.0`: the release workflow skips the npm packages that already exist and publishes everything else; every later tag publishes to npm by itself.

## 文档

[在线文档](https://yama-lei.github.io/sub2agent/)

- [快速开始](docs/guide/quickstart.md)安装客户端
- [自建服务](docs/guide/self-host.md)
- [CLI 命令](docs/reference/cli.md)
- [配置文件](docs/reference/configuration.md)

使用 Node.js 24 在本地预览文档站。

```sh
npm --prefix docs ci
npm --prefix docs run dev
```

GitHub Actions 的 **Docs** 工作流会构建文档 PR。首次启用时，在 GitHub 仓库的 **Settings → Pages → Build and deployment** 中把 **Source** 设为 **GitHub Actions**。此后，`main` 上的文档变更会触发部署，也可以从 **Actions → Docs** 手动发布 `main`。

## Quick Start (Dev)

`make` alone lists every command and the variables it takes.

```sh
make build      # bin/sub2agentd, bin/sub2agent, bin/sub
make check      # gofmt, vet, race tests, cross-compile
make install    # into ~/.local/bin; PREFIX=/usr/local copies with sudo
```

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
- [acpc: an acp client](https://github.com/AkaraChen/acpc)
- [magpie: a](https://github.com/yetone/magpie)

The name and UI draws inspiration from [sub2api](https://github.com/Wei-Shaw/sub2api)