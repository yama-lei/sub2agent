# Cloud workspaces

Open a session in the browser and an agent works on your GitHub repository, on the server. Your computer can be off and needs no client.

Open `/workspace` in the portal (**Workspaces** in the sidebar).

## Turn it on

The server must run Linux. Add to `config.toml`:

```toml
[workspace]
enabled = true
# The client that runs tools in a workspace. Defaults to sub2agent-linux-<arch> in client_dir.
# client_bin = "/usr/local/share/sub2agent/clients/sub2agent-linux-amd64"
# max_running = 4        # agents one user can run at the same time
# idle_timeout = "10m"   # when an idle agent process is stopped; files and conversation stay
# trusted_hosts = []     # replaces the package sources of the "trusted" network level

[github]
# client_id = "..."      # an OAuth App with device flow, for one-click connection
# webhook_secret = "..." # or the environment variable SUB2AGENTD_GITHUB_WEBHOOK_SECRET
# api_url / web_url      # GitHub Enterprise Server
```

The Docker deployment turns it on by default. The start-up log says `cloud workspaces at /workspace` when it works. Otherwise it gives the reason, and so does the page.

The server needs the agents you want to use (Claude needs `claude-agent-acp`), `git` and `bwrap`. A workspace has the toolchains installed in the server's `/usr` and `/opt`.

## Connect GitHub

Choose one:

- **Device flow**: with `client_id` set, the page shows a code to enter on GitHub.
- **Token**: paste a personal access token. We suggest a fine-grained token for only the repositories you need, with Contents, Pull requests and Issues (read and write), and Checks and Commit statuses (read-only).

The server stores the token encrypted. It **never enters the workspace**. `git` and GitHub API requests from a workspace go through a proxy on the server, which reaches only the session's repository and pushes only the session's branch, `sub2agent/…`.

## Sessions

Choose a repository, base branch, agent and environment, and describe the task. The server clones the repository, creates the branch, runs the environment's setup script and gives the task to the agent.

- **Permission mode**: confirm each call, or approve automatically (tools run in a sandbox either way).
- **Diff**: all changes against the base branch. You can commit, push and open a PR.
- **PR**: see checks and comments.
- **Files and terminal**: browse files, and run single commands in the workspace (2 minutes at most).
- Stopping a session, or leaving it idle, only ends the agent process. Your next message resumes the same conversation. agy and opencode cannot resume in the cloud: they start a new conversation on the same files, and the session says so.

### Autofix

With Autofix on, the agent handles failed CI and new comments on the session's PR.

- Only comments by the repository's owners, members and collaborators count.
- After 10 automatic rounds in a row it waits for you.
- It polls every minute. For an immediate response, add a webhook to the repository or App: `https://<your domain>/webhooks/github`, content type `application/json`, the same secret, and the events Pull requests, Reviews, Review comments, Issue comments, Check runs, Check suites and Statuses.

## Environments

An environment decides what a workspace can reach:

| Network level | Reaches |
| --- | --- |
| `none` | Only this repository, through the GitHub proxy |
| `trusted` | The above and common package sources |
| `custom` | The above and the hosts you list (`*.example.com` works) |
| `full` | Any public host |

Every level refuses private network addresses. An environment can also have environment variables and a setup script, which runs in the repository folder when the workspace is created.

The agent can see environment variables. Do not put secrets there that it must not read.

## Scheduled tasks

Open a new session regularly with a five-field cron expression, in the server's time zone. Nobody watches a scheduled session, so its tool calls are approved automatically. Each user can have 20.

## Isolation

- The agent CLI runs in the gateway's usual sandbox with the credentials of one account.
- Tools run in **another** bwrap sandbox without account credentials, the GitHub token or server data. Its network is what the table above allows.
- Only the agent process gets the gateway channel. The setup script and commands from the web terminal cannot reach it.
- The server never runs git in a workspace's folder, and does not follow symbolic links that lead out of it when it reads files.

With `[sandbox] engine = "none"` there is no isolation at all. Use it only for development.

Commands the agent runs share its sandbox. They can open sessions on the gateway as you, on your own budget. Code in a workspace can also comment as you on the repository's issues and PRs. Use it only with repositories you trust.

Limits: 200 workspaces per user, `max_running` of them preparing or running, and 4 web terminal commands at a time. A session queues up to 20 messages, and its timeline holds up to 64 MiB.

## Not there yet

- Workspaces have no CPU, memory or disk quota. Set limits on the service or container if you need them.
- The web terminal runs single commands. It is not interactive.
- The archive folder `data_dir/workspaces` is not encrypted. A workspace's conversation is deleted with it.
