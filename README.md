# sub2agent (`sub` / `sub2agentd`)

**Next-generation non-reverse-proxy Agent Gateway in Go.**

Instead of spoofing upstream HTTP APIs or replaying OAuth tokens over HTTP, `sub2agent` runs **genuine official coding CLIs** (`claude`, `codex`, `gemini`, `opencode`, `pi`, `agy`) inside isolated server sandboxes, streams their native interactive **PTY** (or structured **ACP**) over a single outbound WebSocket, executes all tools locally on the user's machine via **Reverse-MCP**, and mirrors transcripts locally for seamless native resumption.

- **`sub2agentd` (Server)**: Linux single binary managing WSS sessions, reconnect spool, built-in account pool & scheduling (`config.toml`), per-session OS sandboxes (`bwrap`), multi-agent CLI drivers, passive usage/rate-limit tapping, and hidden `_mcp-shim` / `_xclip-shim` helpers.
- **`sub` / `sub2agent` (Client)**: Cross-platform single binary (macOS / Linux / Windows) providing lossless PTY rendering, zero-trust local permission gate & overlay, Harness-native local tools, project-level config syncing, local transcript mirroring, `@file` & clipboard image bridging, and optional ACP output.

## Quick Start (Dev)

```sh
make build
make test
```
