# CLI 命令

`sub` 是客户端命令，`sub2agent` 是同一个程序的全名。客户端安装在使用者的机器上，`sub2agentd` 运行在提供 Agent 的 Linux 主机上。

## 客户端

| 命令 | 用途 |
| --- | --- |
| `sub` | 在交互终端打开启动器。 |
| `sub ui` | 打开启动器，可用 `--cwd` 或 `--model` 设置初始值。 |
| `sub init --server https://agent.example.com` | 配置服务地址，从 `SUB2AGENT_TOKEN` 读取 API key，也接受 `--token` 和 `--agent`。 |
| `sub <agent>` | 直接启动指定 Agent，可附加 `--model`、`--cwd` 或 `--resume`。 |
| `sub acp <agent>` | 通过标准输入输出提供 ACP，支持 `claude` 或 `codex`。 |
| `sub acpc <agent>` | 用可选的 `acpc` 终端界面运行 Claude 或 Codex。 |
| `sub login` | 使用门户密码取得会话同步密钥并保存到客户端配置。 |
| `sub --help`、`sub --version` | 查看帮助和版本。 |

驱动名包括 `claude`、`codex`、`gemini`、`opencode`、`pi` 和 `agy`。实际可用的驱动取决于管理员为服务安装的 CLI、可用的账户和用户权限。

```sh
sub codex --cwd ./project
```

## 服务端

| 命令 | 用途 |
| --- | --- |
| `sub2agentd init` | 写入默认服务端配置。用于新配置路径。 |
| `sub2agentd serve` | 启动网关和门户。 |
| `sub2agentd user create --name alice --email alice@example.com` | 创建用户并输出 API key 和指定邮箱对应的一次性门户密码。 |
| `sub2agentd user ls` | 列出团队用户。 |
| `sub2agentd user role alice admin` | 设置用户角色。可选 `admin` 或 `user`。 |
| `sub2agentd user password alice` | 为用户生成一次性门户密码。 |
| `sub2agentd account ls` | 查看 Agent 账户池。 |
| `sub2agentd account enable <id-or-name>` | 启用账户。 |
| `sub2agentd account disable <id-or-name>` | 禁用账户。 |

指定配置路径时，把 `--config` 放在对应动作之后、位置参数之前。

```sh
sub2agentd user ls --config ./config.toml
```
