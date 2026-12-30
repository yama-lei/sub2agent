# 连接外部 Agent（MCP）

让 Claude、ChatGPT、Cursor、Claude Code 等外部 Agent 通过一个 MCP 地址使用你的两样东西：

- **云端 Agent 会话**：查看进展、发消息、开新会话、回答权限请求。
- **你的机器**：你用 `sub mcp serve` 共享的文件夹。

每个应用能用什么，由你在授权页上逐项选择，默认什么都不给。

## 启用

由服务端管理员在 `config.toml` 中设置：

```toml
public_url = "https://agent.example.com"

[mcp]
enabled = true
```

需要开启门户（`[admin] listen`）。`public_url` 必须是 HTTPS，只有本机回环地址可以用 HTTP。启动日志出现 `MCP endpoint at …/mcp` 即成功，否则会打印原因。

反向代理按[自建服务](/guide/self-host)配置时无需改动：`/v1/*` 到服务监听器，其余到门户。

## 连接应用

门户的 **Connections** 页给出地址 `https://<你的域名>/mcp`。在应用里把它添加为远程 MCP 服务器，例如 Claude Code：

```sh
claude mcp add --transport http sub2agent https://agent.example.com/mcp
```

应用会打开浏览器，用 OAuth 登录门户，然后显示授权页。sub2agentd 自己就是授权服务器，不需要第三方登录，也不用把 API key 交给应用。

授权页上的应用名称可能是应用自己填的。只在你刚刚主动发起连接时才点允许。

## 权限

| 云端 Agent 会话 | 可以做什么 |
| --- | --- |
| Watch | 列出会话，读对话和改动 |
| Watch and work | 上面的，加发消息、开新会话、停止当前任务 |
| Watch, work and approve | 上面的，加回答 Agent 的权限请求（只能选“这一次”） |

外部 Agent 开的会话总是逐次确认。它发的消息在会话里标有 `via <应用名>`。这部分需要服务端启用[云端工作区](/guide/cloud-workspaces)。

| 机器 | 可以做什么 |
| --- | --- |
| Read files | 读取和搜索共享文件夹 |
| Read and write files | 上面的，加写入和修改文件 |
| Files and commands | 上面的，加执行命令 |

在 **Connections** 页可以随时修改权限、断开应用，并查看最近的调用。修改对下一次调用生效，断开会立即停止正在进行的调用。

## 共享本机文件夹

在要共享的项目里运行，按 Ctrl-C 结束：

```sh
sub mcp serve                 # 只读
sub mcp serve --allow-write   # 可以写文件
sub mcp serve --allow-shell   # 还可以执行命令
```

先让它上线一次，这台机器才会出现在授权页上。已经连接的应用，在 **Connections** 页点 **Edit** 加上它。

两边都允许才会执行：即使门户给了更高的权限，本机也不会超出启动时的选项。终端会显示每次调用来自哪个应用、做了什么。

- 读写都限制在这个文件夹内，指向外面的符号链接不会跟随。`[policy] deny_paths` 照常生效，`add_dirs` 不生效。
- `--allow-shell` 的命令以你的身份运行，**能访问文件夹以外的内容**。只给你信任的应用。`[policy] shell = "deny"` 会让它失效。
- 命令由 `bash` 执行，Windows 上也一样。
- 断线后自动重连。断线时正在执行的调用会被取消，不会重放。
- 同一个文件夹只能由一个 `sub mcp serve` 提供，后启动的会接替前一个。

## 目前没有的

- 本机 Local Host 上的会话不能通过 MCP 访问，只有云端会话可以。
- 不能手工创建访问令牌，应用必须支持 OAuth。
