# Troubleshooting

Start with `sub doctor`. It checks the configuration, server, key, local agents and Local Host, and says what to run next. It never prints your API key.

## `sub` is not found

If you used the portal's script, check that `~/.local/bin` is on your `PATH` on macOS and Linux. On Windows, reopen PowerShell and run `sub --version`. If you downloaded or built the client yourself, you can run the program named `sub2agent` directly.

If `sub codex` opens Codex's own interface, use `sub --agent codex` for the built-in full-screen one. If `sub --help` does not list `--agent` and `sessions`, [check your client version](./quickstart.md).

## The portal opens but the client cannot connect

Check that the server address is an HTTPS address the client can reach. The proxy should forward `/v1/*` and `/healthz` to the gateway and allow WebSocket upgrades on `/v1/session`. The client uses `/v1/me` to verify the key and list agents, so reaching `/healthz` alone is not enough to sign in.

If authentication fails, check whether `SUB2AGENT_SERVER` or `SUB2AGENT_TOKEN` overrides your configuration. Copy a valid login string from **API keys** in the portal, run `sub login` and paste it. If verification fails, your configuration stays as it was.

## An agent does not start

- If a local agent is missing, check that `claude-agent-acp`, or a `codex` that supports `app-server`, is on your `PATH`. For your own agents, also check the [command, ID and enabled state](../reference/configuration.md#local-agents).
- If a cloud agent stays at `Starting…` for a long time, all accounts may be in use and your session may be waiting in the queue, for up to 4 minutes. Press Esc to cancel.
- If a cloud agent is unavailable, open `/status` and `/account` to check the connection and quota. Ask your admin to check your access, the accounts' concurrency limits and the CLI in the sandbox. Agents that only support PTY open with `sub pty <name>`.

## Does a task continue after I close the terminal? {#background}

| Situation | What to do next |
| --- | --- |
| You used `/bg` or chose **Continue in background** | The turn can continue. In the original folder, run `sub sessions`, then `sub attach <ID>` to rejoin a live session. |
| The state is `waiting` | Open the session and answer its question. Nothing is approved automatically while no terminal is connected. |
| You closed the last terminal without choosing background | The Host allows 15 seconds to reconnect by default, then cancels the unattended turn. |
| The task finished and `attach` says the session is no longer live | An idle session without a terminal is unloaded after about 60 seconds by default. Use `sub -r` to find history that can be resumed. |
| Your machine restarted or the cloud ACP connection broke | Check the workspace and the results first. The client never resends an unconfirmed command. Resume the history, then decide how to continue. |

## A session is missing from the list {#missing-session}

Go back to the original working folder. Parent folders, subfolders and other Git worktrees each have their own list. Check that you use the same configuration path. Cloud sessions are also tied to the server address and API key, so they may disappear after you switch servers or keys. Native PTY session IDs are separate from the Local Host's `s_…` IDs.

If you used `--config`, run `sub sessions --config <file>` with the same path. If you moved or renamed the file, go back to the original path first. See [Using several client configurations](../reference/configuration.md#profiles) for where each one keeps its data.

Early versions kept the session index and input history of all configurations in a folder in one file, so the owner of each record is unknown. After upgrading, the configuration named `config.toml` keeps those records. Other file names start with their own empty folder, and the client neither copies nor deletes old records. To sort them out, exit the sessions involved, stop their Hosts and back up `host/sessions.json` and `tui/history.jsonl` in the original configuration folder. Move records only once you know whose they are, so that an old file does not overwrite newer sessions.

## The Host still has the old version after an upgrade

This is normal. While conversations use the old Host, a newer `sub` shares it. Once no client is connected and no task runs, the next `sub` you open replaces it with the new version. `sub host status` shows the version that runs.

You only see an error when the two versions speak different internal protocols. Finish the tasks, exit every session, run `sub host stop` and open `sub` again.

## The Bubblewrap check fails

Install Bubblewrap, point `[sandbox].bwrap_path` at the executable, and make sure the host allows user namespaces. On Ubuntu hosts where AppArmor restricts them, load the [AppArmor profile](https://github.com/yama-lei/sub2agent/blob/main/deploy/apparmor/bwrap) from the repository, then restart the service and check its startup log.

```sh
sudo install -m 0644 deploy/apparmor/bwrap /etc/apparmor.d/bwrap
sudo apparmor_parser -r /etc/apparmor.d/bwrap
```

## A file write or command is refused

Check the working folder you started in and that the target is inside it or `add_dirs`. Also check whether the target, or where its symbolic link points, matches `deny_paths`. If shell tools are disabled, look at `[policy].shell`. [How it works and permissions](./architecture.md) explains the limits.

## Sessions are missing on another device

The encrypted archive carries history over. A new device cannot join another computer's Local Host. Sign in with a key of the same portal user, turn on **cloud sync** in `/settings`, and open the project with the matching agent. If you are told to confirm on a device that already syncs, an admin has reset your portal password: on the old device, press Enter on **cloud sync** in `/settings` and type the new password. Keep your local session copies until everything is back.
