# Replay fixtures

Made-up conversations in the shapes real agents send: Claude Code through its ACP adapter, and Codex.

Build the mock with `cargo build --locked -p sub-mock-agent` in `client/`. Then play one in the client, from the repository root:

```sh
./bin/sub run -- ./client/target/debug/sub-mock-agent --scenario client/crates/mock-agent/fixtures/subagent.json
```

Any prompt plays the fixture, as often as you like. `cancelled-call` runs until you cancel the turn. Add `--speed 0.5` to slow a fixture down, or `--speed 0` to leave out the pauses.

The `gallery-*` files show every kind of tool call and every awkward text (wide characters, very long lines, escape sequences, nested fences) on purpose. Use them when you change how something looks:

- `gallery-running` runs until you cancel the turn, like `cancelled-call`.
- `gallery-questions` asks questions, a form and two permissions, and waits for your answers.

`tests/replay.rs` plays every file in this folder. The screen tests play the galleries at several widths. To look at what they saw, name a folder:

```sh
cd client && SUB_SCREENS=/tmp/screens cargo test --locked -p sub --test screen gallery
```

`cat` an `.ansi` file there to see it in colour.

To replay a conversation of your own, convert its transcript:

```sh
./client/target/debug/sub-mock-agent convert ~/.claude/projects/<project>/<session>.jsonl
```

The result goes to `.mock-scenarios/`, which git ignores, because it contains the whole conversation. **Never commit one, or copy from one into a fixture**: this repository is public.
