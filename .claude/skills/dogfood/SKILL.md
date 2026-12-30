---
name: dogfood
description: Use the sub terminal client the way a user would and judge its UI/UX, on the mock agent and, when asked, on real local agents. Use after a sizeable change to the interface (client/crates/tui, or what core, render or the drivers make it show), after fixing a bug that users could see or feel, before a release or deployment, and whenever the user asks to dogfood, try out or walk through the client.
---

# Dogfood the client

Find out whether the client is good to use, not whether its tests pass. Look at real screens, press real keys, and report what a user would stumble over.

Covers the terminal client. The web portal is out of scope for now.

## Rules

- **Test what was just built.** A bare `sub` is the globally installed release. `drive.sh` runs `client/target/debug/sub-next`.
- **Mock by default.** Real agents spend the user's quota: run one only when the user asked for it in this conversation. If the change touches how an agent is adapted, say that a real run is worthwhile and let the user decide.
- **Report, then stop.** Do not fix findings until the user picks them.
- **Real recordings stay private.** They live in `.mock-scenarios/` and are never committed, nor copied from into a fixture, a test, a report that leaves this machine, or a commit message. This repository is public.
- **"Fixed" needs a before and an after.** Without having seen the problem on the old build, say "not reproduced", never "fixed".

## 1. Scope

Read the diff (`git diff`, `git show`, or the branch against `main`). Write down:

- which screens and states it changes;
- the two or three things a user does that lead there;
- what the change promises, from its commit message or the user. Judge against that too.

Walk those paths, plus one ordinary turn from start to exit. Skip the rest and say so.

## 2. Build

```sh
(cd client && cargo build --locked -p sub --bin sub-next && cargo build --locked -p sub-mock-agent)
```

## 3. Look at the galleries

```sh
(cd client && SUB_SCREENS=/tmp/sub-dogfood/screens cargo test --locked -p sub --test screen gallery)
```

This writes every gallery at 32, 60 and 100 columns, and the `compact` layout at 100. Read the `.txt` files of the galleries the change touches, all widths. Colour is in the `.ansi` files. Passing tests are not a verdict: read the screens.

`client/crates/mock-agent/fixtures/README.md` says what each fixture shows. If none shows the changed state, write a scenario in `/tmp/sub-dogfood/` and suggest it as a fixture in the report.

## 4. Use it

`drive.sh`, next to this file, runs the client in a private tmux server with its own settings, sessions and sample project, away from the user's.

```sh
D=.claude/skills/dogfood/drive.sh
$D start ask 80x24 mock                    # built-in demo agent
$D wait ask "Type a message"
$D type ask "edit"; $D keys ask Enter      # also: tool read plan ask slow refuse error
$D wait ask "Do you want"
$D shot ask 1-approval                     # prints the screen and keeps it
$D resize ask 40x20
$D stop ask

$D start tools 60x24 mock gallery-tools    # a fixture; any prompt plays it
$D start ask 80x24 mock --continue         # same NAME: goes on where it left off
```

Take a shot after every step that matters and read it before the next key. Beyond the changed paths, try what applies:

- answer an approval with yes, no and Esc;
- cancel a running turn (`gallery-running`), then send another message;
- type while the agent works;
- Ctrl+O to expand, and back;
- resize in the middle of a turn or a dialog, down to 40 columns;
- Chinese input and output;
- quit and `--continue`: does the conversation still tell the same story?

## 5. Judge

For every shot, as somebody who has never read the code:

1. **State.** Is it clear whether it is working, waiting for me, done, failed or stopped by me?
2. **Truth.** Does the screen say what happened? What the user did on purpose is not a failure.
3. **Reason.** Does a failure say why, and what to do now?
4. **Next step.** Can I tell which keys work here, and do the hints match what they do?
5. **Weight.** Does what matters stand out, and is routine quiet? Is anything said twice?
6. **Fit.** Narrow, short, wide characters, long names: is anything cut that I need to decide?
7. **Safety.** Can I see all of what I approve? Can a stray key approve it?
8. **Consistency.** Same symbol, word and key for the same thing everywhere, also after resuming?

Before reporting, find out where a problem comes from: the client, or the mock's script. Look for the code or a comment that makes it deliberate. If it is deliberate, report it as a question about the design.

## 6. Real agents, only when asked

```sh
$D start real 100x30 real local:claude     # or local:codex, local:agy
```

Take a shot before sending anything: it says when an agent is missing (`local:claude` needs `claude-agent-acp`). Ask before installing one.

This uses the user's login and settings of that agent, in the sample project. Give it one small task that covers reading, editing, a command that fails and an approval, for example: "Run calc.py's add on 2 and 3, fix the bug, and check it again." Never point it at another project.

To keep the conversation for replay (Claude Code and Codex only; agy cannot be converted yet), find the transcript by the sample project's path, not by opening others:

```sh
ls ~/.claude/projects/ | grep sub-dogfood
client/target/debug/sub-mock-agent convert <transcript.jsonl>     # into .mock-scenarios/
$D start replay 60x24 mock .mock-scenarios/<name>.json
```

Compare the replay with the live run. When the real agent sent something no fixture has, write a fixture of the same shape **with made-up content**, and list it in the report.

## 7. Compare with the agent's own program

Shows one recorded conversation in Codex itself and in our client. You read both screens and look for what differs or is missing. Use it when the user asks for a comparison, or when a change touches how a real agent's history is shown. Only Codex for now: Claude Code needs `claude-agent-acp`, agy keeps a database.

```sh
C=.claude/skills/dogfood/compare.sh
$C list <folder>            # conversations by turns, calls and stops, without their text
$C open <id> 100x200        # copies, offline, no login: cannot spend quota
$C shot whole
$C menu                     # every / command of both
$C type '?'; $C shot help
$C stop                     # deletes the copies
```

**Reading a conversation shows it to you.** Take only conversations of the project at hand, unless the user names another. Pick a short one, and one with a stopped turn or failures. If either side shows an error instead of the conversation, fix that first: a fork, for example, does not open without its parent.

Compare what the two say, not how they look:

1. **Content.** Every message, whole, in order, and not run together with its neighbour. Nothing that the other hides as internal.
2. **Outcome.** The same calls done, failed and stopped, with the same reasons.
3. **Context.** What one tells and the other does not: durations, times, warnings, model, folder.
4. **Features.** Commands and keys that only one has. The same name is not the same function: try the ones that matter.

Check each difference against the record (`jq` on the file under `~/.codex/sessions`) before calling it our bug, and against `dev-docs/spec.md` for what is planned or left out on purpose. What an old conversation *says* about sub2agent may be out of date; it is not evidence.

Report it in three groups: **wrong** (we show something untrue or lose something), **missing** (theirs has it, ours does not; say how much it matters), and **different on purpose**. Pin what is wrong with a made-up fixture of the same shape, never with the recording.

This shows how history is displayed. Approvals, streaming and keys need the walk of step 4 on both.

## 8. Checking a fix

1. Build the version before the fix and see the problem there:

   ```sh
   git worktree add --detach .worktrees/dogfood-base <commit before the fix>
   (cd .worktrees/dogfood-base/client && cargo build --locked -p sub --bin sub-next)
   SUB_BIN=$PWD/.worktrees/dogfood-base/client/target/debug/sub-next $D start before 80x24 mock ...
   ```

2. AGENTS.md wants a regression test that fails before the fix, named after the failure. Check that it exists; screen tests are in `client/crates/sub/tests/screen/`.
3. Walk the same keys at the same size on the new build as `after`, and compare the shots.
4. Try one neighbouring path that the fix could have broken.
5. Remove the worktree: `git worktree remove .worktrees/dogfood-base`.

## 9. Report

In the user's language, findings first, worst first:

- **Blocker**: misleads the user into a wrong or unsafe action, loses work, or leaves them stuck.
- **Friction**: confusing or slower than it should be.
- **Polish**: looks off.

For each one: what the user sees (the few relevant rows of the shot), why it is a problem, the size and keys to reproduce it, where it comes from as `file:line`, and a suggestion. Mark whether this change caused it or it was there before; if you did not check, say so.

Then one short paragraph: what was walked, what was skipped, mock or real, and whether the change keeps its promise. No findings is a valid result. Do not pad.

End by asking which findings to fix. Stop every session you started. The shots stay in `/tmp/sub-dogfood/<NAME>/shots/`; those of a comparison hold the user's conversation, so offer to delete them.
