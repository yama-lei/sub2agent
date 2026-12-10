# 常见问题

## 找不到 `sub` 命令

macOS 和 Linux 请确认 `~/.local/bin` 在 `PATH` 中。Windows 安装后请重新打开 PowerShell，然后运行 `sub --version`。手动下载或构建时，也可直接运行名为 `sub2agent` 的程序。

## 门户可打开，客户端连不上

检查 **Use key** 给出的地址是否是从客户端可达的 HTTPS 地址，并确认代理把 `/v1/session` 转发到主监听器且支持 WebSocket。`GET /healthz` 可以检查主监听器是否可达。认证失败时，检查客户端是否使用 **My keys** 中的有效 API key，以及 `SUB2AGENT_SERVER` 或 `SUB2AGENT_TOKEN` 是否覆盖了配置文件里的值。

## Agent 启动失败

请管理员确认用户拥有该 Agent 的权限、Agent CLI 已安装且可在沙箱里启动、账户池中有可用账户。账户可能因并发上限或上游限额而暂时不可用。查看服务日志可以进一步定位。

## Bubblewrap 探测失败

确保安装了 Bubblewrap，`[sandbox].bwrap_path` 指向可执行文件，并且宿主机允许创建用户命名空间。在 AppArmor 限制用户命名空间的 Ubuntu 主机上，可为 Bubblewrap 加载仓库提供的 [AppArmor 配置](https://github.com/yama-lei/sub2agent/blob/main/deploy/apparmor/bwrap)，然后重启服务检查启动日志。

```sh
sudo install -m 0644 deploy/apparmor/bwrap /etc/apparmor.d/bwrap
sudo apparmor_parser -r /etc/apparmor.d/bwrap
```

## 文件写入或命令被拒绝

确认启动时选中的工作目录，检查写入目标是否位于工作目录或 `add_dirs` 中，并看目标及其符号链接指向是否命中 `deny_paths`。如果 Shell 工具被禁用，请检查 `[policy].shell`。权限范围见[工作原理与权限](./architecture.md)。

## 转到另一台设备后看不到会话

在新设备上用同一个门户用户配置 API key，运行 `sub login`，再用相应 Agent 打开项目。如果最近更改过门户密码，请在旧设备上也重新登录。排查前先保留本地会话副本。
