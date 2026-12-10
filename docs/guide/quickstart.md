# 快速开始

你需要一个 sub2agent 服务地址和由管理员创建的账户。服务端负责运行 Agent，你在 macOS、Linux 或 Windows 上安装 `sub` 即可。如果你负责搭建服务，请先看[自建服务](./self-host.md)。

## 登录门户并安装

1. 打开管理员给你的服务地址，在末尾加上 `/admin/`。用邮箱或用户名和门户密码登录。首次使用临时密码时，页面会要求你设置自己的密码。
2. 在 **My keys** 创建一个 API key，然后选择 **Use key**。
3. 按系统选择安装命令。启用了客户端下载的服务可以用一条命令安装客户端并写入配置。如果管理员另行提供了客户端，可以直接用 **Use key** 里的 `sub2agent init` 命令配置连接。

macOS 和 Linux 上，安装目录默认为 `~/.local/bin`。Windows 上安装到 `%LOCALAPPDATA%\Programs\sub2agent`，安装后请重新打开 PowerShell，让新 PATH 生效。运行 `sub --version` 可以检查安装。

## 在项目里启动 Agent

在终端进入你的项目目录，然后打开启动器。启动器里可以选择 Agent、模型和工作目录。

```sh
cd path/to/project
sub
```

也可以直接打开一个已获授权的 Agent。以 Codex 为例：

```sh
sub codex
```

在编辑器里使用 Claude 或 Codex 时，把 `sub acp claude` 或 `sub acp codex` 配置为编辑器的 ACP 启动命令。命令列表见 [CLI 参考](../reference/cli.md)。

## 启用会话同步 {#enabling-transcript-sync}

Claude 和 Codex 的会话记录默认镜像到本地。要在服务端启用加密归档并在其他设备同步，用同一个门户账户配置好 `sub`，再运行以下命令并输入门户密码。

```sh
sub login
```

更改门户密码后，在使用同步的设备上重新运行 `sub login`。归档和本地镜像的区别见[工作原理与权限](./architecture.md)。
