# Use sub2agent in Herdr App

In a Herdr App terminal, go to your project folder and run `sub` or `sub2agent`. Open the **Agents** list to see sub2agent. Once you choose a local or cloud agent, the list shows its progress and whether it waits for approval. No JavaScript mod is needed.

If this is your first time, [install the full-screen client](../guide/quickstart.md). If an older version is open, restart the client after its task ends.

## Start from the new menu

To choose sub2agent directly in the new menu, edit `~/.config/herdr-app/programs.json`. If the file does not exist, use the complete content below. If it does, add only the `sub2agent` entry to its `programs` object and keep your other programs and settings.

<<< ../../../integrations/herdr-app/programs.json

Herdr App reloads the list of programs automatically. `match` gives the different client commands one name and color, and `run` is the command the menu starts. If you only have the `sub2agent` command, use `"run": ["sub2agent"]`. To test a local build, enter the absolute path of the executable.

Delete `programs.sub2agent` to remove the menu entry. A full-screen client you start by hand still reports its state.

## Follow a task

In terminals where Herdr Core sets `HC_TERMINAL_ID`, the client reports its name and state with OSC 7501. These messages contain no prompts, code or approval content.

| State | Meaning |
| --- | --- |
| `idle` | Choosing an agent or waiting for the first message |
| `working` | Running or cancelling a task |
| `blocked` | Waiting for a login, approval or answer |
| `done` | The turn has ended and you can write the next message |
| `error` | The connection failed or the agent process exited |

Each terminal reports the state of the full-screen interface in it. Background sessions do not appear separately. With `sub pty`, the native CLI running in it decides the state.

## If sub2agent is not recognized

- **sub2agent is not in the menu.** In a Herdr App terminal, run `command -v sub` to check that the command works. Check the JSON syntax of `programs.json` and the `run` path.
- **It starts but shows no state.** In another terminal, find the address with `hc ls`, then run `hc get t1` with the real address instead of `t1`. While you choose an agent, you should see this field.

```json
{ "status": { "app": "sub2agent", "state": "idle" } }
```

If `status` is empty, check `echo "$HC_TERMINAL_ID"` and `sub --version` in the client's terminal. If the variable is empty, open a new terminal from Herdr App. If several versions are installed, run `type -a sub` to check that the one that starts supports this integration.

If Core recognizes it, run `herdr-app ls` and look for `"app": "sub2agent"` and `"status": "idle"` under the terminal. A custom layout may hide the Agents panel.
