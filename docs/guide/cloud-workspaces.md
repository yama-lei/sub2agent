# 云端工作区

在浏览器里开一个会话，Agent 在服务器上、在你的 GitHub 仓库里干活。本机不需要开着，也不需要安装客户端。

打开门户的 `/workspace`（侧栏 **Workspaces**）。

## 启用

服务端必须是 Linux。`config.toml` 中加入：

```toml
[workspace]
enabled = true
# 工作区里执行工具的客户端。默认取 client_dir 中的 sub2agent-linux-<arch>。
# client_bin = "/usr/local/share/sub2agent/clients/sub2agent-linux-amd64"
# max_running = 4        # 每个用户同时运行的 Agent 数
# idle_timeout = "10m"   # 空闲多久后停掉 Agent 进程，文件和对话保留
# trusted_hosts = []     # 覆盖 "trusted" 网络级别的软件源清单

[github]
# client_id = "..."      # 开启 device flow 的 OAuth App，启用“一键连接”
# webhook_secret = "..." # 或环境变量 SUB2AGENTD_GITHUB_WEBHOOK_SECRET
# api_url / web_url      # GitHub Enterprise Server
```

Docker 部署默认已启用。启动日志出现 `cloud workspaces at /workspace` 即成功；否则会打印原因，页面上也会显示。

服务器上需要装好要用的 Agent（Claude 需要 `claude-agent-acp`）、`git` 和 `bwrap`。工作区里可用的工具链就是服务器 `/usr`、`/opt` 下安装的那些。

## 连接 GitHub

两种方式任选：

- **Device flow**：配置了 `client_id` 时，页面给出一个代码，到 GitHub 上输入即可。
- **Token**：粘贴 personal access token。建议用 fine-grained token，只授权需要的仓库，权限为 Contents、Pull requests、Issues（读写），Checks 和 Commit statuses（只读）。

token 加密保存在服务端，**不会进入工作区**。工作区里的 `git` 和 GitHub API 请求经过服务端代理，只能访问本会话的仓库，只能推送本会话的分支 `sub2agent/…`。

## 会话

选仓库、基准分支、Agent 和环境，写下任务。服务端克隆仓库、建分支、运行环境的 setup 脚本，然后把任务交给 Agent。

- **权限模式**：逐次确认，或自动批准（工具本来就跑在沙箱里）。
- **Diff**：相对基准分支的全部改动，可以提交、推送、开 PR。
- **PR**：查看检查结果和评论。
- **文件和终端**：浏览文件，在工作区里执行单条命令（限时 2 分钟）。
- 停止或空闲回收只结束 Agent 进程。再发消息时会恢复同一段对话。agy 和 opencode 在云端无法恢复对话，会在原有文件上开始新对话，并在会话里提示。

### Autofix

打开会话的 Autofix 后，PR 上出现失败的 CI 或新评论时，Agent 会自动处理。

- 只采纳仓库 Owner、Member、Collaborator 的评论。
- 连续自动处理最多 10 轮，之后等你发话。
- 默认每分钟轮询一次。配置 webhook 可以立即响应：在仓库或 App 里添加 `https://<你的域名>/webhooks/github`，Content type 选 `application/json`，填入同一个 secret，勾选 Pull requests、Reviews、Review comments、Issue comments、Check runs、Check suites、Statuses。

## 环境

环境决定工作区能访问什么：

| 网络级别 | 可访问 |
| --- | --- |
| `none` | 只有本仓库（经 GitHub 代理） |
| `trusted` | 上面的，加常见软件源 |
| `custom` | 上面的，加你列出的主机（支持 `*.example.com`） |
| `full` | 任意公网主机 |

所有级别都拒绝内网地址。环境还可以带环境变量和 setup 脚本（首次创建工作区时在仓库目录执行）。

环境变量对 Agent 可见，不要放你不愿意让它读到的密钥。

## 定时任务

用五段 cron（服务器时区）定期开一个新会话。定时会话没有人值守，工具调用自动批准。每个用户最多 20 个。

## 隔离

- Agent CLI 在网关原有的沙箱里运行，只带一个账号凭据。
- 工具在**另一个** bwrap 沙箱里执行，里面没有账号凭据、GitHub token 和服务端数据，网络只有上表允许的部分。
- 网关通道只给 Agent 进程；setup 脚本和网页终端里的命令连不到它。
- 服务端从不在工作区的目录上运行 git，读文件时不跟随指向目录之外的符号链接。

`[sandbox] engine = "none"` 时没有任何隔离，仅供开发。

Agent 执行的命令和 Agent 在同一个沙箱里，能以你的身份向网关发起会话（花你自己的额度）；工作区里的代码也能在本仓库的 issue 和 PR 下用你的身份评论。只在信任的仓库上使用。

上限：每个用户 200 个工作区、同时 `max_running` 个在准备或运行、4 条网页终端命令；每个会话最多排队 20 条消息，时间线最多 64 MiB。

## 目前没有的

- 工作区没有 CPU、内存、磁盘配额。需要时在服务或容器层面限制。
- 网页终端只执行单条命令，不是交互式终端。
- 归档目录 `data_dir/workspaces` 不加密，对话历史随工作区删除。
