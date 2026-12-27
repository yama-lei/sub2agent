# What is sub2agent?

sub2agent has two parts. Use either one alone, or both together.

- **`sub2agent` (the `sub` command) is an ACP client** that runs on your computer. Open it in a project folder to choose a local or cloud agent, follow its tool calls and diffs, and approve operations when asked.
- **`sub2agentd` is a self-hosted agent proxy server** that runs on your Linux server. It manages the account pool, users, API keys and usage, and runs vendor CLIs in isolated sandboxes. Editors that support ACP can use it through `sub acp`.

An API proxy shares a model endpoint. `sub2agentd` shares the **whole agent**: it runs on the server with an account from the pool, while files are read and written and commands run on your computer. You need no vendor account of your own and no copy of the repository on the server. What the agent reads, conversation and tool results included, still passes through the server to the model vendor.

**Where the agent runs** and **where the project files are** can differ. The current version uses a local workspace: the project folder is the one you start the session in.

| Choice | Where the agent runs | What you need |
| --- | --- | --- |
| Local agent | Your computer | Install and sign in to a local CLI or ACP program. No team server is needed. |
| Cloud agent | An isolated sandbox the team server creates for the session | An API key from the team portal. The server takes care of installing agents and managing accounts. |

For example, let a cloud Claude Code analyze the project. When it finishes, preview the handoff text for a local Codex and have Codex make the change. Both see the same local project. You can also leave the first task in the background and start another session.

A background process on your machine, the Local Host, keeps sessions and tool connections alive. Each full-screen interface shows one selected session. When you exit, you can let the current turn continue. Cloud agents work on the project through your machine, so keep it running and online.

Choose your first agent in the [quick start](./quickstart.md), or read about [tool calls and permissions](./architecture.md).
