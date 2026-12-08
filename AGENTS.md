# AGENTS.md

## Development Workflow

Follow an **Intent → Spec → Design → Implement** workflow:
- Read `dev-docs/spec.md` before designing or changing protocol frames, drivers, sandbox rules, config schemas, or control-plane interfaces.
- Keep `dev-docs/spec.md` in sync whenever an architectural or wire-protocol decision changes.
- Commit only after the user explicitly gives permission. Use `{feat,fix,docs,chore,harness}/<slug>: <summary>` for commit messages and branch names.

## Coding Principles

- Go 1.22+, standard library first, minimal external dependencies.
- All configuration lives in `config.toml` (client and server each use a single `config.toml`).
- Zero-trust local execution: `sub` / `sub2agent` (client) MUST enforce local path/command safety gates regardless of what `sub2agentd` (server) sends.
- Zero-trust multi-tenant server: never rely solely on CLI `--disallowedTools` for host security; every remote CLI process runs inside an OS sandbox with only its single leased account credential and bound proxy.
- Tests must exercise real behavior (real loopback WSS, real stdio MCP shim, real subprocesses/PTY) rather than mock-only assertions.
- Whenever adapting code or patterns from MIT-licensed third-party projects (e.g. `yetone/magpie`), preserve attribution in `THIRD_PARTY_NOTICES`.
