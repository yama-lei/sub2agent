# 常见问题

先运行 `sub doctor`。它会检查配置、服务器、密钥、本机 Agent 和 Local Host，并给出下一步命令。输出不包含 API key。

## 找不到 `sub` 命令

使用门户脚本安装时，macOS 和 Linux 请确认 `~/.local/bin` 在 `PATH` 中。Windows 请重新打开 PowerShell，再运行 `sub --version`。手动下载或构建时，也可直接运行名为 `sub2agent` 的程序。

如果运行 `sub codex` 时看到 Codex 原生界面，请改用 `sub --agent codex` 打开内置全屏界面。如果 `sub --help` 中没有 `--agent` 和 `sessions`，请先[检查客户端版本](./quickstart.md)。

## 门户可打开，客户端连不上

检查服务地址是否是从客户端可达的 HTTPS 地址。代理应把 `/v1/*` 和 `/healthz` 转发到网关，并支持在 `/v1/session` 升级为 WebSocket。客户端使用 `/v1/me` 验证密钥和查询 Agent。仅能访问 `/healthz` 还不足以登录。

认证失败时，先确认 `SUB2AGENT_SERVER` 或 `SUB2AGENT_TOKEN` 有没有覆盖配置。从门户的 **API keys** 复制有效的登录串，运行 `sub login` 粘贴。验证失败时会保留原配置。

## Agent 启动失败

- 本机看不到 Agent 时，检查 `PATH` 中是否有 `claude-agent-acp` 或支持 `app-server` 的 `codex`。自定义 Agent 还需检查[命令、ID 和启用状态](../reference/configuration.md#local-agents)。
- 打开云端 Agent 时长时间停在 `Starting…`，可能是账户都在使用中，会话正在排队，最多等 4 分钟。按 Esc 取消。
- 云端 Agent 无法使用时，打开 `/status` 和 `/account` 查看连接和额度。请管理员检查用户授权、账户并发限制和沙箱里的 CLI。只支持 PTY 的 Agent 可以通过 `sub pty <名称>` 打开。

## 退出终端后，任务还会继续吗？ {#background}

| 情况 | 接下来怎么做 |
| --- | --- |
| 已用 `/bg` 或选择 **Continue in background** | 本轮可以继续。回到原目录运行 `sub sessions`，然后用 `sub attach <ID>` 接回仍在线的会话。 |
| 状态是 `waiting` | 进入该会话检查待答问题。没有终端连接时不会自动批准。 |
| 直接关掉最后一个终端，未授权后台执行 | Host 默认保留 15 秒重连时间。超过后会取消无人接管的当前轮。 |
| 任务完成后，`attach` 提示已经离线 | 空闲且没有终端连接的会话默认约 60 秒后卸载。用 `sub -r` 查找可恢复的历史。 |
| 本机重启或云端 ACP 连接中断 | 先检查工作区和任务结果。客户端不会自动重发未确认的命令。恢复历史后再决定如何继续。 |

## 列表里找不到原会话 {#missing-session}

返回原来的工作目录。父目录、子目录和其他 Git 工作树各有独立的列表。确认使用了同一个配置路径。云端会话还与服务地址和 API key 绑定，切换服务或更换密钥后，原来的云端会话可能不再显示。原生 PTY 的会话 ID 与本机 Host 的 `s_…` ID 分开使用。

如果曾用 `--config` 选择文件，请用同一路径运行 `sub sessions --config <文件>`。移动或重命名配置后，先切回原路径查看。不同配置的存放位置见[使用多份客户端配置](../reference/configuration.md#profiles)。

早期版本把同目录的会话索引和输入历史写到同一份文件里，无法判断每条记录属于哪份配置。升级后，文件名为 `config.toml` 的配置沿用这些记录。其他文件名会启用各自的独立目录，客户端不会自动复制或删除旧记录。如需整理旧记录，请先退出相关会话、停止对应 Host，再备份原配置目录中的 `host/sessions.json` 和 `tui/history.jsonl`。确认归属后再迁移，避免用旧文件覆盖新会话。

## 升级后 Host 仍是旧版本

这是正常的。还有会话在用旧 Host 时，新版本的 `sub` 会与它共用。没有客户端连接、也没有任务在运行时，下一次打开的 `sub` 会自动用新版本替换它。`sub host status` 显示正在运行的版本。

只有两个版本的内部协议不同时才会报错。此时先结束任务并退出所有会话，运行 `sub host stop`，再重新打开 `sub`。

## Bubblewrap 探测失败

确保安装了 Bubblewrap，`[sandbox].bwrap_path` 指向可执行文件，并且宿主机允许创建用户命名空间。在 AppArmor 限制用户命名空间的 Ubuntu 主机上，可为 Bubblewrap 加载仓库提供的 [AppArmor 配置](https://github.com/yama-lei/sub2agent/blob/main/deploy/apparmor/bwrap)，然后重启服务检查启动日志。

```sh
sudo install -m 0644 deploy/apparmor/bwrap /etc/apparmor.d/bwrap
sudo apparmor_parser -r /etc/apparmor.d/bwrap
```

## 文件写入或命令被拒绝

确认启动时选中的工作目录，检查写入目标是否位于工作目录或 `add_dirs` 中，并看目标及其符号链接指向是否命中 `deny_paths`。如果 Shell 工具被禁用，请检查 `[policy].shell`。权限范围见[工作原理与权限](./architecture.md)。

## 转到另一台设备后看不到会话

加密归档用于延续历史记录。新设备无法直接接入另一台电脑的 Local Host。用同一个门户用户的密钥登录，在 `/settings` 中开启 **cloud sync**，再用相应 Agent 打开项目。如果提示要先在已同步的设备上确认，说明管理员重置过门户密码：在旧设备的 `/settings` 中对 **cloud sync** 按 Enter，输入新密码。排查前先保留本地会话副本。
