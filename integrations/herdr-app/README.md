# Herdr App

Run `sub` or `sub2agent` inside a Herdr App terminal to open the full-screen client. Herdr Core discovers it from the terminal's OSC 7501 status reports. The launch menu uses Herdr's generic agent icon. Once an agent is in use, Herdr shows that agent's own name and logo.

## Install the account page

```sh
mkdir -p ~/.config/herdr-app/mods
cp -r integrations/herdr-app/mods/sub2agent ~/.config/herdr-app/mods/
herdr-app check ~/.config/herdr-app/mods/sub2agent
```

Open **sub2agent account** from the command palette. The page shows the account, today's spending, the agents that are ready, the quota of the server's accounts and usage over 7, 30 or 90 days. **Sign in** and **Switch account** open a terminal that asks for the server and API key. An admin can have the quota read again.

The page runs `sub account`, which reads sub's `config.toml` and asks the server. The API key never reaches the page. It needs a `sub` that has this command: check with `sub help account`.

## Install the launch-menu entry

Merge the program entry into `~/.config/herdr-app/programs.json`.

Use this entry inside the existing `programs` object. Herdr App reloads the file automatically.

```json
{
  "sub2agent": {
    "name": "sub2agent",
    "tile": "#245B61",
    "color": "#FFFFFF",
    "icon": "icons/agent.svg",
    "tint": true,
    "match": ["sub", "sub-next"],
    "run": ["sub"]
  }
}
```

Change `run` to `["sub2agent"]` if that is the command on your PATH. Remove this entry to remove the menu item. Manually started clients continue to report agent status.

## Check status

Use `hc ls` to find the terminal address, then `hc get t1` with that address. The initial picker reports:

```json
{ "status": { "app": "sub2agent", "state": "idle" } }
```

After you choose an agent, `app` is that agent's name in Herdr's program table: `claude`, `codex`, `antigravity`, `omp`, `pi`, `gemini` or `opencode`. Herdr supplies the logo. Other custom agents stay `sub2agent`.

The client reports `working` while a turn runs, `blocked` for login or approval, `done` when a turn finishes, and `error` if the agent fails. Status follows the foreground full-screen session. Background sessions are not separately registered. In `sub pty`, the wrapped native CLI controls its own status.

If the menu item is missing, check that the `run` command is on PATH and that `programs.json` is valid JSON. If the status is missing, start a fresh Herdr terminal and check `echo "$HC_TERMINAL_ID"` and `sub --version`.
