# Herdr App

Run `sub` or `sub2agent` inside a Herdr App terminal to open the full-screen client. Herdr Core discovers it from the terminal's OSC 7501 status reports. The launch-menu icon uses the Shades pixel rabbit.

## Install the launch-menu icon

Copy the icon into Herdr App's icon directory and merge the program entry into `~/.config/herdr-app/programs.json`.

```sh
mkdir -p ~/.config/herdr-app/icons
cp integrations/herdr-app/shades.svg ~/.config/herdr-app/icons/sub2agent-shades.svg
```

Use this entry inside the existing `programs` object. Herdr App reloads the file automatically.

```json
{
  "sub2agent": {
    "name": "sub2agent",
    "tile": "#245B61",
    "color": "#FFFFFF",
    "icon": "icons/sub2agent-shades.svg",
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

The client reports `working` while a turn runs, `blocked` for login or approval, `done` when a turn finishes, and `error` if the agent fails. Status follows the foreground full-screen session. Background sessions are not separately registered. In `sub pty`, the wrapped native CLI controls its own status.

If the menu item is missing, check that the `run` command is on PATH and that `programs.json` is valid JSON. If the status is missing, start a fresh Herdr terminal and check `echo "$HC_TERMINAL_ID"` and `sub --version`.
