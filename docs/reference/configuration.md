# 配置文件

客户端和服务端各自使用一份 TOML 配置。下面的片段只列出常用设置，省略的字段采用程序默认值。

## 客户端 `sub`

默认读取 `~/.config/sub2agent/config.toml`，设置 `XDG_CONFIG_HOME` 时读取其下的 `sub2agent/config.toml`。可以使用 `SUB2AGENT_CONFIG` 或 `--config` 指定文件。`SUB2AGENT_SERVER` 和 `SUB2AGENT_TOKEN` 会覆盖文件内对应的值。

```toml
server = "https://agent.example.com"
default_agent = "codex"

[policy]
shell = "deny"
add_dirs = []

[terminal]
predict = "adaptive"
```

上面的示例禁用了本地 Shell 工具。程序默认值是 `allow`。可以通过 `sub ui` 的 **Settings** 或直接编辑配置调整。

| 设置 | 用途 |
| --- | --- |
| `server` | 服务地址。可用 HTTPS 源地址或 WebSocket 会话地址。 |
| `token` | 客户端 API key。可通过门户的 **Use key** 写入。 |
| `default_agent` | 默认 Agent，初始值为 `claude`。 |
| `[policy].shell` | `allow` 或 `deny`。决定客户端是否接受 Shell 调用。 |
| `[policy].deny_paths` | 额外禁止文件工具访问的路径。 |
| `[policy].add_dirs` | 工作目录之外允许文件工具写入的目录。 |
| `[tools].bridge_local_mcp` | 是否桥接本地项目的 MCP 服务。 |
| `[project]` | 控制说明、技能和安全设置的同步，以及在本地运行 hooks。 |
| `[transcript].mirror_local` | 是否镜像支持的 Agent 的会话记录。 |
| `[terminal].predict` | PTY 本地回显预测。可选 `adaptive`、`always`、`never`。 |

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
```

| 设置 | 用途 |
| --- | --- |
| `listen` | 网关监听地址。 |
| `data_dir` | 服务数据目录。默认位于 `~/.local/share/sub2agent`。 |
| `client_dir` | `make clients` 生成的二进制目录。留空会关闭服务端下载。 |
| `public_url` | 门户生成安装和连接命令使用的外部 HTTP(S) 源地址。 |
| `[database].dsn` | SQLite 文件路径。调整数据目录时一起检查该项。 |
| `[security].master_key_file` | 加密主密钥文件路径。也可用 `SUB2AGENTD_MASTER_KEY` 提供密钥。 |
| `[admin].listen` | 门户监听地址。置空可关闭门户。 |
| `[sandbox]` | Bubblewrap 和网络隔离设置。 |
| `[binaries]` | 各 Agent CLI 的可执行文件名或路径。 |
| `[acp_binaries]` | 为需要外部 ACP 适配器的 Agent 指定可执行文件。 |
