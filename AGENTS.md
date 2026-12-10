# AGENTS.md

## Development Workflow

Follow an **Intent → Spec → Design → Implement** workflow:
- Read `dev-docs/spec.md` before designing or changing protocol frames, drivers, sandbox rules, config schemas, or control-plane interfaces.
- Keep `dev-docs/spec.md` in sync whenever an architectural or wire-protocol decision changes.
- Commit only after the user explicitly gives permission. Use `{feat,fix,docs,chore,harness}/<slug>: <summary>` for commit messages and branch names.
- `dev-docs/` is local design material and never goes into git (it is in `.gitignore`). Only development conventions such as this file are versioned.
- Every real failure (a probe that reproduces a bug, a live-run breakage, a user report, a CI flake with a root cause) is first written down as a failing regression test in the repo, and only then fixed. Name the test after the failure it pins (e.g. `TestTranscriptSubpathCannotEscapeHome`) and keep it after the fix lands.
- Live tests against real vendor accounts live behind the `live` build tag (`go test -tags live ...`) so the default `go test ./...` stays hermetic.
- When asked to developed in a new fork/worktree, create a new worktree in `.worktrees/{slug}` or claude's default positions.
- Delete old worktrees/branch once merged into the main branch.
## Coding Principles

- Go 1.22+, standard library first, minimal external dependencies.
- All configuration lives in `config.toml` (client and server each use a single `config.toml`).
- Zero-trust local execution: `sub` / `sub2agent` (client) MUST enforce local path/command safety gates regardless of what `sub2agentd` (server) sends.
- Zero-trust multi-tenant server: never rely solely on CLI `--disallowedTools` for host security; every remote CLI process runs inside an OS sandbox with only its single leased account credential and bound proxy.
- Tests must exercise real behavior (real loopback WSS, real stdio MCP shim, real subprocesses/PTY) rather than mock-only assertions.
- Fail closed: a missing sandbox, an unparsable policy, an unknown frame field that affects security, or an unverifiable path is an error, never a silent downgrade. Any explicit downgrade (e.g. `engine = "none"`) logs a loud warning on every start.
- Keep `gofmt -l .`, `go vet ./...` and the cross-compile check (`make cross`) clean before committing.
- Whenever adapting code or patterns from MIT-licensed third-party projects (e.g. `yetone/magpie`), preserve attribution in `THIRD_PARTY_NOTICES`.
