# 自建服务

## 用 Docker Compose 一键部署（推荐）

准备一台装有 Docker（含 Compose v2.20 或更新版本）的 Linux 主机，并让公网可以访问它的 80 和 443 端口。然后执行：

```sh
git clone https://github.com/yama-lei/sub2agent
cd sub2agent/deploy/docker
docker compose up -d
docker compose logs sub2agentd | grep -i password
```

不需要任何配置：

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

下面以一台 Linux 主机为例，先在回环地址启动服务，再通过 HTTPS 提供给团队。准备 Go 1.22 或更新版本、`make`、Bubblewrap（`bwrap`）以及至少一个打算提供的 Agent CLI。CLI 要能在沙箱中启动，例如安装在 `/usr/local/bin`。

### 构建客户端和服务端

进入仓库根目录执行以下命令。`make clients` 会构建用于门户分发的 macOS、Linux 和 Windows 客户端。

```sh
make build
make clients
```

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

## 门户页面

所有人登录的是同一个门户。普通用户看到 **Console** 一组页面，管理员在此之上多出 **Administration** 一组入口。

- **Dashboard**：今日轮次、Token 和花费（对照每日预算），近 14 天用量，可用的 Agent 和正在运行的会话。
- **Usage**：按时间范围、Agent 和模型筛选自己的用量，查看每一轮的明细。
- **Sessions**：自己的会话历史。会话只记录项目文件夹的名称，从不记录完整路径。
- **API keys**、**Get started**、**Profile**：管理自己的密钥（可重命名、吊销），查看连接命令，修改密码。
- **Overview**（管理员）：用户数、各 Agent 账户池的容量与状态、全员用量和排行。
- **Accounts**、**Users**（管理员）：管理 Agent 账户和用户，可以查看某个用户的密钥并吊销，或跳转到该用户的用量和会话。
- **All sessions**（管理员）：所有人的会话，可以终止正在运行的会话。
- **All usage**（管理员）：按用户、账户、Agent 和模型筛选全员用量，并导出 CSV。
- **System**（管理员）：只读的服务信息，包括版本、监听地址、沙箱和数据库位置。修改设置请编辑服务端的 `config.toml` 并重启 `sub2agentd`。

服务重启时，仍标记为运行中的会话会被记为因重启而结束。

使用 Antigravity 的 Google 登录或服务端自动续期时，请在 `sub2agentd` 的进程环境设置 `SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET`。仓库的 Compose 配置会把同名变量传给容器。

## 手动部署时提供 HTTPS 入口

对团队开放时，用现有的 HTTPS 代理终止 TLS，把 `/`（门户）路由到门户监听器，只把 `/v1/*` 和 `/healthz` 路由到服务监听器。保留 `/v1/session` 的 WebSocket 升级，并把 `public_url` 设为团队实际访问的 HTTPS 地址，让门户生成对应的安装和连接命令。代理配置可以参考仓库里的 [Caddy 示例](https://github.com/yama-lei/sub2agent/blob/main/deploy/docker/sub2agent.caddy)。

维护服务时，备份 SQLite 数据库、加密主密钥和归档数据。如果用环境变量提供主密钥，请确保恢复时能提供同一把密钥。

## 网络链路检查

如果使用非ACP模式，对于网络延迟要求较高，建议部署在国内的服务器上。