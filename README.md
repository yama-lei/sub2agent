# sub2agent (`sub` / `sub2agentd`)

**Next-generation non-reverse-proxy Agent Gateway in Go.**

Instead of spoofing upstream HTTP APIs or replaying OAuth tokens over HTTP, `sub2agent` runs **genuine official coding CLIs** (`claude`, `codex`, `gemini`, `opencode`, `pi`, `agy`) inside isolated server sandboxes, streams their native interactive **PTY** (or structured **ACP**) over a single outbound WebSocket, executes all tools locally on the user's machine via **Reverse-MCP**, and mirrors transcripts locally for seamless native resumption.

- **`sub2agentd` (Server)**: Linux single binary managing WSS sessions, reconnect spool, built-in account pool & scheduling (`config.toml`), per-session OS sandboxes (`bwrap`), multi-agent CLI drivers, passive usage/rate-limit tapping, and hidden `_mcp-shim` / `_xclip-shim` helpers.
- **`sub` / `sub2agent` (Client)**: Cross-platform single binary (macOS / Linux / Windows) providing lossless PTY rendering, zero-trust local policy gate (approvals come from each CLI's own prompt), Harness-native local tools, project-level config syncing, local transcript mirroring, `@file` & clipboard image bridging, and optional ACP output.

## Quick Start (Dev)

```sh
make build
make test
```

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
