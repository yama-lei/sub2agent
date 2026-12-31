# 自建服务

## 用 Docker Compose 一键部署（推荐）

准备一台装有 Docker（含 Compose v2.20 或更新版本）的 Linux 主机，并让公网可以访问它的 80 和 443 端口。然后执行：

```sh
git clone https://github.com/yama-lei/sub2agent
cd sub2agent/deploy/docker
docker compose up -d
docker compose logs sub2agentd | grep -i password
```

默认部署使用以下设置。

- 如果没有现成的发布镜像，第一次 `up` 会从源码构建镜像，需要几分钟。
- 自带的 Caddy 会自动探测本机公网 IP，并申请 Let's Encrypt 的 IP 证书。客户端连接 `wss://<公网 IP>`。
- 首次启动会创建管理员 `admin`，一次性密码打印在日志里，就是上面 `grep` 出来的那一行。打开 `https://<公网 IP>/` 登录，按提示改密码，然后按下文[添加 Agent 账户和团队用户](#添加-agent-账户和团队用户)。

想改默认值时，把 `.env.example` 复制为 `.env`，取消注释对应的行，再执行一次 `docker compose up -d`：

- `SUB2AGENT_HOST`：使用域名（先把 DNS 指到本机），Caddy 会为它申请证书。
- `SUB2AGENTD_ADMIN_EMAIL` / `SUB2AGENTD_ADMIN_PASSWORD`：首次启动时管理员的邮箱和密码。
- `COMPOSE_PROFILES=proxy` 和 `SUB2AGENTD_PROXY=http://mihomo:7890`：本机访问不到厂商服务时（例如在中国大陆），通过 mihomo 代理出网。先用 `./mihomo-config.sh subscription.yaml > proxy/config.yaml` 生成代理配置。
- 已经有 Cloudflare Tunnel 等负责 TLS 的入口时，改用 `compose.tunnel.yaml`，具体见该文件开头的说明。

数据保存在 Docker 卷 `sub2agent_data` 中，包括 SQLite 数据库和加密主密钥。备份时两者都要保留。

## 不用 Docker 手动部署

下面以一台 Linux 主机为例，先在回环地址启动服务，再通过 HTTPS 提供给团队。准备 Go 1.26 或更新版本、`make`、Bubblewrap（`bwrap`）以及至少一个打算提供的 Agent CLI。CLI 要能在沙箱中启动，例如安装在 `/usr/local/bin`。

### 为全屏客户端准备 Agent

要让用户通过 `sub --agent claude` 连接，请确保沙箱内可以启动 `claude` 和 `claude-agent-acp`。对于 `sub --agent codex`，请安装支持 `codex app-server` 的 Codex CLI。仓库的 Dockerfile 已包含这两套程序。手动部署时，若需要指定路径，可以把下面的字段加入服务端配置的对应表中。

```toml
[binaries]
claude = "/usr/local/bin/claude"
codex = "/usr/local/bin/codex"

[acp_binaries]
claude = "/usr/local/bin/claude-agent-acp"
```

还需要[配置账户和用户权限](#添加-agent-账户和团队用户)。每个云端会话都会单独使用沙箱和账户并发额度。仅支持原生终端的驱动可通过 `sub pty <名称>` 连接。

### 构建客户端和服务端

服务端仍使用 Go。在仓库根目录运行 `make build-server` 即可。要通过门户分发 Rust 客户端，还需要 rustup、Zig 0.15.2 和 cargo-zigbuild 0.23.0。macOS 目标需要设置 `SDKROOT` 指向已有 SDK，或者让构建脚本下载并校验带版本号的 SDK 归档，提取链接所需的文件。将 `zig` 放入 PATH，再执行以下命令构建 macOS、Linux 和 Windows 的 x64 与 arm64 客户端。

```sh
make build-server
(cd client && cargo install --locked cargo-zigbuild@0.23.0)
make clients
```

如果使用预构建客户端，也可以把同一版本的 `sub2agent-系统-架构` 文件放进 `bin/clients`。Windows 文件需保留 `.exe` 扩展名。只提供服务、不分发客户端时，跳过客户端构建，在下文配置中省略 `client_dir`。

在 Debian 或 Ubuntu 上可以通过 `sudo apt install bubblewrap` 安装 Bubblewrap。服务启动时会探测沙箱。如果日志显示无法创建用户命名空间，请查阅[常见问题](./troubleshooting.md)。

### 初始化配置并启动

对一个新的配置路径执行 `init`，然后在生成的 TOML 顶层添加 `client_dir`。`init` 会覆盖目标文件，后续调整请直接编辑生成的文件。服务器示例见[配置参考](../reference/configuration.md)。

```sh
./bin/sub2agentd init --config ./config.toml
```

```toml
client_dir = "./bin/clients"
```

```sh
./bin/sub2agentd serve --config ./config.toml
```

默认服务监听 `127.0.0.1:8443`，门户监听 `127.0.0.1:8444`。从另一个终端运行 `curl -fsS http://127.0.0.1:8443/healthz` 检查服务是否可达。首次启动时，服务日志会显示管理员登录方式。如果你没有设置 `SUB2AGENTD_ADMIN_PASSWORD`，日志里也会给出一次性密码。

## 添加 Agent 账户和团队用户

1. 在服务主机上打开 `http://127.0.0.1:8444/`，用首次启动创建的管理员登录。如果用了临时密码，先按提示更改。
2. 在 **Accounts** 添加一个 Agent 账户，按门户提示完成登录。门户提供 Claude、Codex 和 Antigravity 的登录流程，实际可运行的 Agent 还取决于主机安装的 CLI。
3. 在 **Users** 创建团队用户并选择允许使用的 Agent。把服务地址和用户的登录信息交给用户，再按[快速开始](./quickstart.md)在自己的终端连接。

### 账户如何分配

- 新会话优先使用优先级高的账户。优先级相同时，选择并发占用比例最低的账户，再选额度用得最少的。
- 已知 `5h` 或 `weekly` 额度用尽、且还没到重置时间的账户排在最后，只有没有其他账户可用时才会使用。
- 账户遇到 429 后会冷却至少 5 分钟。厂商给出更晚的重置时间时按该时间冷却，最长 6 小时。正在运行的会话继续占用并发名额，用量仍记在用户名下。

- 所有账户都被占用或正在冷却时，新会话按先后顺序排队，最多等 4 分钟。不支持排队的旧客户端会立即收到错误。

### 每日预算

预算按 UTC 日期计算，在会话启动时和每次记录用量后检查。用量达到预算时，服务器会立即停止该用户正在产生用量的会话，正在执行的一轮也会中断。对话记录会保留，可在预算重置或管理员提高预算后恢复。

费用按内置价格表估算。价格表里没有的模型按 $0 记录，不会占用预算。**All usage** 页面会列出这些模型。

## 门户页面

所有人登录的是同一个门户。普通用户看到 **Console** 一组页面，管理员在此之上多出 **Administration** 一组入口。

- **Dashboard**：今日轮次、Token 和花费（对照每日预算），近 14 天用量，可用的 Agent 和正在运行的会话。
- **Usage**：按时间范围、Agent 和模型筛选自己的用量，查看每一轮的明细。
- **Sessions**：自己的会话历史。会话只记录项目文件夹的名称，从不记录完整路径。
- **Agent settings**：自己的云端 Agent 默认权限、上下文压缩、全局技能和插件，见 [Agent 设置](./agent-settings.md)。
- **API keys**、**Get started**、**Profile**：管理自己的密钥（可重命名、吊销），查看连接命令，修改密码。
- **Overview**（管理员）：用户数、各 Agent 账户池的容量与状态、全员用量和排行。
- **Accounts**、**Users**（管理员）：管理 Agent 账户和用户，可以查看某个用户的密钥并吊销，或跳转到该用户的用量和会话。
- **All sessions**（管理员）：所有人的会话，可以终止正在运行的会话。
- **All usage**（管理员）：按用户、账户、Agent 和模型筛选全员用量，并导出 CSV。
- **System**（管理员）：只读的服务信息，包括版本、监听地址、沙箱和数据库位置。修改设置请编辑服务端的 `config.toml` 并重启 `sub2agentd`。

服务重启时，仍标记为运行中的会话会被记为因重启而结束。

使用 Antigravity 的 Google 登录或服务端自动续期时，请在 `sub2agentd` 的进程环境设置 `SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET`。仓库的 Compose 配置会把同名变量传给容器。

云端 `agy` 同时支持原生终端（`sub pty agy`）和全屏 ACP 入口（`sub --agent cloud:agy`）。ACP 入口要求服务器上的 `agy` 带有 `agy acp` 命令，不需要在 `[acp_binaries]` 里配置。云端 `agy` 的历史会话不会保留，重新连接后需要新建对话。

## 手动部署时提供 HTTPS 入口

对团队开放时，用现有的 HTTPS 代理终止 TLS，把 `/`（门户）路由到门户监听器，只把 `/v1/*` 和 `/healthz` 路由到服务监听器。保留 `/v1/session` 的 WebSocket 升级，并把 `public_url` 设为团队实际访问的 HTTPS 地址，让门户生成对应的安装和连接命令。代理配置可以参考仓库里的 [Caddy 示例](https://github.com/yama-lei/sub2agent/blob/main/deploy/docker/sub2agent.caddy)。

维护服务时，备份 SQLite 数据库、加密主密钥和归档数据。如果用环境变量提供主密钥，请确保恢复时能提供同一把密钥。

## 网络链路检查

PTY 模式需要频繁传输按键和终端画面。延迟较高时，可优先使用 `sub --agent codex` 等全屏 ACP 入口。通过代理部署时，请同时检查 `/v1/me` 的认证请求和 `/v1/session` 的 WebSocket 连接。


## 云端 pi、omp 和 opencode

容器内置 pi 1.8.0、pi-acp 0.0.36、omp 19.4.11 和 opencode 1.19.6。要启用 ACP，在现有 `config.toml` 对应表里加入以下条目并重启服务。它们都需要通过 bwrap 检查。

```toml
[binaries]
pi = "pi"
omp = "omp"
opencode = "opencode"

[acp_binaries]
pi = "pi-acp"
omp = "omp"
opencode = "opencode"
```

开发验证时，使用独立的受限目录，里面的 `auth.json` 只含一个 pi 格式的 OpenAI 或 Anthropic API key，文件权限设为 0600。使用 `sub2agentd account add --agent pi --name pi-test --config-dir <目录>` 注册。omp 使用独立账号和目录，将命令中的 pi 换成 omp。目录须在服务器进程可见的文件系统内。该模式不读取个人配置、插件或 omp 的账号数据库，不支持 OAuth 续期。只给测试用户授权。

opencode 也接受它自己为 API key 写出的 `auth.json`。opencode 只通过 ACP 运行：它的终端模式不再提供，因为自带工具会在服务器上操作。所有 Agent 和子代理的本地文件与 Shell 工具都已关闭，不读取项目里的 opencode 配置、命令或插件，也不能分享对话。

客户端使用 `sub --agent cloud:pi`、`sub --agent cloud:omp` 或 `sub --agent cloud:opencode`。云端 ACP 只公布经过筛选的命令，包括 `/compact`，以及 pi 和 omp 中项目技能的 `/skill:<名称>`，写入和执行命令默认需逐次批准，用户可以在 [Agent 设置](./agent-settings.md)里改。本地安装的 Agent 仍使用自己的登录和权限。

## 升级

服务端和客户端可以各自升级，先后不限。`sub2agentd` 升级后，旧客户端仍能连接；客户端先更新，也能连接旧服务端。需要两端配合的新功能，在两端都升级后才可用。每次改动都会与上一个正式版本双向测试。
