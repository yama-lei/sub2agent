# Connect external agents (MCP)

External agents such as Claude, ChatGPT, Cursor and Claude Code can use two things of yours through one MCP address:

- **Cloud agent sessions**: follow their work, send messages, start sessions, answer permission requests.
- **Your machines**: folders you share with `sub mcp serve`.

You choose what each app may use on a consent page. By default it gets nothing.

## Turn it on

The server's administrator sets this in `config.toml`:

```toml
public_url = "https://agent.example.com"

[mcp]
enabled = true
```

The portal (`[admin] listen`) must be on. `public_url` must be HTTPS; only a loopback address may use HTTP. The start-up log says `MCP endpoint at …/mcp` when it works, and gives the reason otherwise.

A reverse proxy set up as in [Self-hosting](/en/guide/self-host) needs no change: `/v1/*` goes to the service listener, everything else to the portal.

## Connect an app

The portal's **Connections** page shows the address, `https://<your domain>/mcp`. Add it to the app as a remote MCP server. For Claude Code:

```sh
claude mcp add --transport http sub2agent https://agent.example.com/mcp
```

The app opens your browser. You sign in to the portal through OAuth and see the consent page. sub2agentd is the authorization server itself: no third-party login is involved, and the app never gets your API key.

The app may have chosen the name on that page itself. Allow it only if you just started connecting it.

## Rights

| Cloud agent sessions | What the app can do |
| --- | --- |
| Watch | List sessions, read conversations and changes |
| Watch and work | The above, and send messages, start sessions and stop a turn |
| Watch, work and approve | The above, and answer an agent's permission requests, for that one time only |

Sessions an external agent starts always ask before each action. Its messages are marked `via <app name>` in the session. This part needs [Cloud workspaces](/en/guide/cloud-workspaces) on the server.

| Machines | What the app can do |
| --- | --- |
| Read files | Read and search the shared folder |
| Read and write files | The above, and write and edit files |
| Files and commands | The above, and run commands |

On the **Connections** page you can change rights, disconnect an app and see recent calls. A change counts from the next call. Disconnecting also stops calls that are running.

## Share a folder of your machine

Run this in the project you want to share. Ctrl-C ends it:

```sh
sub mcp serve                 # read only
sub mcp serve --allow-write   # may write files
sub mcp serve --allow-shell   # may also run commands
```

A machine appears on the consent page once it has been online. To add it to an app that is already connected, choose **Edit** on the **Connections** page.

Both sides must allow a call. Whatever the portal grants, your machine does no more than the options you started it with. The terminal shows which app made each call and what it did.

- Reading and writing stay inside this folder, and symbolic links that lead out of it are not followed. `[policy] deny_paths` applies as usual; `add_dirs` does not.
- With `--allow-shell`, commands run as you and **can reach beyond the folder**. Allow it only for apps you trust. `[policy] shell = "deny"` overrides it.
- Commands run in `bash`, on Windows too.
- It reconnects by itself. Calls that were running when the connection broke are cancelled and never repeated.
- One `sub mcp serve` serves a folder at a time. A newer one takes over.

## Not there yet

- Sessions of your Local Host cannot be reached over MCP, only cloud sessions.
- You cannot make access tokens by hand. The app must support OAuth.
