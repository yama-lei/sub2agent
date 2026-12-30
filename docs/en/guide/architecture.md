# How it works and permissions

`sub` draws the full-screen interface on your machine. For a local agent, the Local Host starts a local program. For a cloud agent, the Local Host keeps a connection to the team server, which assigns an account and starts the agent in a sandbox. Both use the local folder you choose.

```text
Your machine                                  Linux server
sub full screen or an ACP editor
  └─ Local Host
       ├─ local agent
       └─ cloud session ─── WSS /v1/session ─── sub2agentd
            └─ local tools and policy checks     └─ agent in a sandbox
```

## Terminals and tool calls

`sub --agent codex` carries messages, tool progress and approvals over ACP (Agent Client Protocol). A cloud agent calls local tools through an MCP adapter in its sandbox. When a current client and server agree on it, tool discovery, calls, results and cancellation all travel as **MCP over ACP** on the existing connection. Older endpoints that do not offer this keep using Reverse-MCP. A negotiated call that fails is never repeated over the other path.

`sub pty codex` forwards the cloud CLI's own terminal screen and keys. Its file and command tools run through Reverse-MCP. The PTY client handles reconnecting and resuming for these terminals.

## Approvals and local policy

A cloud agent sees the file contents and command output its tools return. Depending on your configuration, the client also syncs project instructions, skills and permitted settings. Make sure you are allowed to share these with the server.

Agents that support approvals ask according to their own policy, and the full-screen interface shows the operation and the choices. Local policy applies to every cloud tool call the client receives, even if the server skips approval.

- **File tools** check real paths and refuse protected sensitive files and paths in `[policy].deny_paths`. They can write in the working folder and in configured `add_dirs`. Other paths may still be readable.
- **Shell tools** are refused with `[policy].shell = "deny"`. When shell access is allowed, commands run with your user's permissions, and the path limits of the file tools do not restrict them.
- **Local agents** use their own file and command tools. The program and your operating system decide what they may do, so only start local programs you trust.

The client has no `--yolo`. See [Configuration](../reference/configuration.md) for the policy settings.

## Background work

Sessions belong to the Local Host, and a terminal is one way into them. Several terminals can join the same session, and an approval accepts one valid answer. Separate sessions can also change the same folder at once. The client neither locks folders nor creates Git worktrees for you.

After you choose **Continue in background**, the Host manages the turn, keeps its tool connection and waits for any request you need to answer. The permission ends with that turn. When you rejoin, the Host replays the messages it kept. Replaying does not run tools again.

If the cloud ACP connection itself breaks, the client cannot know whether some operations finished. Check local files and running processes before you start the task again. [Troubleshooting](./troubleshooting.md#background) explains how leaving the interface differs from losing the cloud connection.

## Session records

The Local Host records each session's ID, agent, title and state by working folder. Restoring older conversations also depends on what the agent records and can resume. Claude, Codex, pi and omp can mirror their transcripts to your machine.

Cloud sync is off by default. When it is on, the server keeps an encrypted archive. Its key is locked by your login key and by your portal password, and the server stores neither in a form that opens it. The archive protects stored records. While a task runs, the agent on the server still reads the conversation in plain text. After an admin resets your portal password, the archive still opens as long as one key that syncs is left. Confirm sync once with the new password in `/settings` on that device, and other devices can turn it on again. If the password and every syncing key are gone, the old archive cannot be opened, but local copies can be synced again.
