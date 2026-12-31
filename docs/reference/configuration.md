# 配置文件

客户端和服务端各自使用一份 TOML 配置。下面的片段只列出常用设置，省略的字段采用程序默认值。

## 客户端 `sub`

默认读取 `~/.config/sub2agent/config.toml`，设置 `XDG_CONFIG_HOME` 时读取其下的 `sub2agent/config.toml`。可以使用 `SUB2AGENT_CONFIG` 指定文件，支持 `--config` 的命令也可以单独指定路径。

`SUB2AGENT_SERVER` 和 `SUB2AGENT_TOKEN` 会覆盖文件内对应的值。更换服务地址时，客户端会清除旧身份的密钥并关闭云同步。用 `sub login` 粘贴登录串即可同时配置服务地址和 API key。

```toml
server = "https://agent.example.com"
default_agent = "codex"

[policy]
shell = "deny"
add_dirs = []

[terminal]
predict = "adaptive"
```

上面的示例禁止云端 Agent 通过 Shell 工具在本机执行命令。程序默认值是 `allow`。请同时了解[本地 Agent 的权限边界](../guide/architecture.md)。

| 设置 | 用途 |
| --- | --- |
| `server` | 服务地址。可用 HTTPS 源地址或 WebSocket 会话地址。 |
| `token` | 团队门户签发的 API key。可用 `sub login` 输入，避免出现在命令行参数中。 |
| `default_agent` | 选择器优先列出的 Agent，也是 `-p` 发起新会话时的默认 Agent。初始值为 `claude`。 |
| `[policy].shell` | `allow` 或 `deny`。决定客户端是否接受 Shell 调用。 |
| `[policy].deny_paths` | 额外禁止文件工具访问的路径。 |
| `[policy].add_dirs` | 工作目录之外允许文件工具写入的目录。 |
| `[tools].profile` | 用 `auto` 自动选择适合云端 Agent 的工具名称和参数格式。 |
| `[project]` | `sync_instructions`、`sync_skills` 和 `sync_safe_settings` 控制项目说明、技能和允许的设置是否同步到服务器。技能目录可以是指向项目内其他位置的链接，指向项目外的链接会被跳过。 |
| `[transcript].mirror_local` | 是否镜像支持的 Agent 的会话记录。 |
| `[transcript].sync` | 是否使用云同步，默认 `false`。由 `sub login` 和 `/settings` 写入，需要服务端为该密钥开启同步。 |
| `[terminal].predict` | PTY 本地回显预测。可选 `adaptive`、`always`、`never`。 |
| `[tui].theme` | 全屏界面的主题，可选 `dark`、`light` 或 `none`。未设置时沿用之前的主题。设置非空 `NO_COLOR` 会关闭颜色。 |
| `[tui].auto_update` | 是否自动更新用 npm 全局安装的客户端，默认开启。设为 `false` 时关闭。 |
| `[tui].notify` | 当前轮结束时是否发出终端通知。设置为 `true` 时开启，`false` 时关闭。省略时只在终端失去焦点时通知。 |

旧配置里的 `[tools].bridge_local_mcp` 和 `[project].run_local_hooks` 会被忽略，下次保存设置时删除。客户端不会加载项目 MCP 服务或运行本机钩子。

### 使用多份客户端配置 {#profiles}

同一目录下可以放 `config.toml`、`work.toml` 和 `home.toml`。每个配置路径都有独立的 Local Host、会话索引和输入历史。查找或接回会话时，请使用启动时的配置和工作目录。

```sh
sub --config ~/.config/sub2agent/work.toml
sub sessions --config ~/.config/sub2agent/work.toml
sub -r --config ~/.config/sub2agent/work.toml
```

- 文件名为 `config.toml` 时，会话索引和日志仍在同级的 `host/`，输入历史和 Vim 偏好仍在 `tui/`，主题沿用原来的用户级设置。
- 使用其他文件名时，这些数据和主题都在同级的 `.sub2agent-state/<标识>/` 下。标识由文件名生成。改名后会看到另一份记录，改回原名可查看原有记录。
- 从共用索引的旧版本升级时，自定义配置会从空列表开始。原文件仍在原位置，详见[找回原会话](../guide/troubleshooting.md#missing-session)。

建议把配置保存在项目之外的个人配置目录。文件工具会拒绝访问当前配置、同级的 `config.toml` 和客户端状态文件，但无法识别其他任意命名的配置。可用 `[policy].deny_paths` 保护其他路径。允许 Shell 或启动本地 Agent 时，请了解[本机权限范围](../guide/architecture.md)。

### 全屏界面

下面几项均可省略。与当前版本一同构建的 Go 回退客户端会保留这些设置。更早的 Go 版本可能会拒绝 `[tui]` 配置。

```toml
[tui]
theme = "dark"
notify = true
```

#### 自动更新 {#auto-update}

在 `/settings` 里关闭 `auto_update`，或写入下面的设置。0.2.2 及更早的客户端不认识这一项，降级前请先删除它。

```toml
[tui]
auto_update = false
```

### 添加本地 Agent {#local-agents}

客户端会在 `PATH` 中查找 `claude-agent-acp`、`codex`、`agy`、`pi-acp`、`pi`、`omp` 和 `opencode`。要把其他可信的 ACP v1 程序加入列表，可以在配置末尾添加一项。把示例路径替换成程序的实际路径，参数按顺序单独列出。

```toml
[[local.agents]]
id = "review"
name = "Code review"
command = ["/opt/review/bin/review-agent", "--stdio"]
```

重新打开 `sub`，选择 **Code review**，或运行 `sub --agent local:review`。该程序使用本机权限，需自行完成其登录和环境配置。

- `id` 在配置内必须唯一，可用英文字母、数字、`-` 和 `_`，长度 1 到 64。使用 `claude`、`codex`、`agy`、`pi`、`omp` 或 `opencode` 时会替换相应的内置入口。
- `command` 的第一个元素是可执行文件，其余元素是参数。Host 直接启动它，不解释 Shell 表达式。
- `prompt` 可以按实际能力声明 `image`、`audio` 和 `embedded_context`。省略时默认接收文本。
- `translate = "opencode"` 表示 `command` 是 `opencode acp`，适合使用自定义路径的情况。Host 会补上 [opencode 的命令](./cli.md#opencode)、提问和子代理审批。`translate = "codex"` 用于 `codex app-server`。
- `disabled = true` 会关闭这个入口。要临时连接某个程序，也可以直接使用 `sub run -- <程序> [参数...]`。

## 服务端 `sub2agentd`

默认读取当前工作目录下的 `config.toml`，可用 `SUB2AGENTD_CONFIG` 或 `--config` 指定文件。用户、API key 和 Agent 账户由数据库管理。以下示例适用于从仓库运行、并在主机上用 HTTPS 代理转发请求的部署。

```toml
listen = "127.0.0.1:8443"
client_dir = "./bin/clients"
public_url = "https://agent.example.com"

[admin]
listen = "127.0.0.1:8444"

[sandbox]
engine = "bwrap"
bwrap_path = "/usr/bin/bwrap"
block_private_net = true
home = "/home/dev"
```

| 设置 | 用途 |
| --- | --- |
| `listen` | 网关监听地址。 |
| `data_dir` | 服务数据目录。默认位于 `~/.local/share/sub2agent`。其中的 `homes/` 保存各用户的 [Agent 设置](../guide/agent-settings.md)。 |
| `client_dir` | `make clients` 生成的二进制目录。留空会关闭服务端下载。 |
| `public_url` | 外部 HTTP(S) 源地址，用于门户生成的安装和连接命令，以及 MCP 入口。 |
| `[database].dsn` | SQLite 文件路径。调整数据目录时一起检查该项。 |
| `[security].master_key_file` | 加密主密钥文件路径。也可用 `SUB2AGENTD_MASTER_KEY` 提供密钥。 |
| `[admin].listen` | 门户监听地址。置空可关闭门户。 |
| `[sandbox]` | Bubblewrap 和网络隔离设置。 |
| `[sandbox].home` | 沙箱内 CLI 看到的 HOME，工作目录为 `<home>/<项目名>`。每个会话都相同，同一账号的主机名和设备 ID 也固定不变，看起来始终是同一台机器。默认 `/home/dev`。 |
| `[binaries]` | 各 Agent CLI 的可执行文件名或路径。 |
| `[acp_binaries]` | 为需要外部 ACP 适配器的 Agent 指定可执行文件。 |
| `[workspace]` | 浏览器里的[云端工作区](/guide/cloud-workspaces)：`enabled`、`client_bin`、`max_running`（默认 4）、`idle_timeout`（默认 `10m`）、`trusted_hosts`。 |
| `[mcp]` | `enabled = true` 开启[外部 Agent 的 MCP 入口](/guide/external-agents)，默认关闭。需要 HTTPS 的 `public_url` 和门户。 |
| `[github]` | GitHub 集成：`client_id`（device flow）、`webhook_secret`、`api_url`、`web_url`。 |
