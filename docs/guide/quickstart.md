# 快速开始

在项目目录里运行 `sub`，就可以在同一个全屏界面里使用本地或云端 Agent。只用本地 Agent 时，可以跳过云端配置。

## 安装客户端

如果已安装 Node.js 和 npm，可以用 npm 安装客户端。

```sh
npm install -g sub2agent
sub --version
sub --help
```

也可以使用团队门户 **Get started** 提供的安装脚本。macOS 和 Linux 默认安装到 `~/.local/bin`，Windows 默认安装到 `%LOCALAPPDATA%\Programs\sub2agent`。Windows 用户安装后请重新打开 PowerShell。

想先看看界面，运行 `sub demo`。它播放一段脚本化的会话，无需登录，不调用模型，也不读写你的文件。

![sub demo：查看计划、审批修改、运行测试](/demo.gif)

在 macOS 和 Linux 上，用 npm 全局安装的客户端会自动更新：打开界面时每天最多检查一次，在后台装好新版本，下次启动生效，已打开的会话不受影响。也可以随时运行 `sub update`。Windows 和其他安装方式不会自动安装，`sub update` 会显示更新方法。要关闭自动更新，见[全屏界面设置](../reference/configuration.md#auto-update)。

本文介绍当前源码中的 Rust 客户端。如果帮助里没有 `--agent` 和 `sessions`，请使用包含这些命令的客户端版本，或在仓库根目录用 `make build-client` 构建后运行 `./bin/sub`。构建需要 Rust 工具链，版本见 `client/rust-toolchain.toml`。

### 从源码验证客户端 {#verify-client}

在 macOS 或 Linux 上，可以用仓库自带的测试 Agent 检查客户端。下面的对话在本机完成，无需登录或消耗模型额度。首次构建可能需要下载依赖。

```sh
make build-client
(cd client && cargo build --locked -p sub-mock-agent --target-dir target)
./bin/sub --version
./bin/sub run -p "hello" -- ./client/target/debug/sub-mock-agent
```

输出应包含 `You said: hello`。再运行 `./bin/sub run -- ./client/target/debug/sub-mock-agent` 打开全屏界面，输入 `plan` 查看计划，输入 `edit` 查看模拟审批，输入 `/exit` 退出。这个例子通过标准输入输出直连测试程序。要验证后台运行和接回，请按下文选择由 Local Host 管理的 Agent。

## 准备一个 Agent

### 本地

安装 Agent 并用它自己的方式登录，确认终端能找到对应程序。内置的本地 Codex 通过 `codex app-server` 工作，本地 Claude Code 通过 `claude-agent-acp` 工作。本地 Antigravity 使用 `agy acp`，需要[安装 agy](https://antigravity.google/docs/install?tab=cli) 并先运行 `agy` 登录。本地 pi 需要同时安装 pi 和 svkozak 的 pi-acp，可运行 `npm install -g @earendil-works/pi-coding-agent@1.8.0 pi-acp@0.0.36`。本地 omp 使用 `omp acp`。本地 opencode 使用 `opencode acp`，先运行 `npm install -g opencode-ai`，再用 `opencode auth login` 登录。其他支持标准输入输出的 ACP 程序也可以[加入本地列表](../reference/configuration.md#local-agents)。

### 云端

1. 打开管理员提供的服务地址，用用户名或邮箱和门户密码登录。首次使用临时密码时，先设置自己的密码。
2. 打开 **API keys**，选择 **+ New key** 创建一把密钥，复制显示的**登录串**（以 `sublogin_` 开头，包含服务地址和密钥）。请像密码一样保管它。需要在多台设备间同步会话时，创建时勾选同步选项并输入门户密码；默认不勾选。
3. 运行下面的命令，粘贴登录串。验证成功后，客户端会保存到自己的 `config.toml`。

```sh
sub login
```

云端 Agent 由管理员[部署在服务器上](./self-host.md)。使用者只需安装客户端。全屏界面要求服务器驱动支持 ACP，并且你的账户有权限、对应的 Agent 账户可用。

## 在项目里发起任务

```sh
cd path/to/project
sub
```

首次运行时如果没有可用的 Agent，列表会提供 **Connect to a server** 和 **Try the demo**，并列出缺少的本地 Agent 及原因。

在 **Agent** 列表里输入名称搜索，用 ↑↓ 选择，按 Enter 打开。名称旁的 `local` 和 `cloud` 表示 Agent 运行的位置。先试着问一句「请阅读 README，告诉我如何运行测试」。按 Ctrl+O 查看完整对话，输入 `/help` 查看当前可用的命令。

也可以直接指定 Agent。下列命令各自启动一个会话，按需选择其中一条。

```sh
sub --agent local:codex  # 本地 Codex，全屏界面
sub --agent local:agy    # 本地 Antigravity
sub --agent local:pi     # 本地 pi
sub --agent local:omp    # 本地 oh-my-pi
sub --agent local:opencode  # 本地 opencode
sub --agent claude       # 云端 Claude Code，全屏界面
sub codex                # 云端 Codex 自己的终端界面
```

## 退出后继续运行 {#background}

假设你想在测试运行时处理另一件事。下面的操作适用于由本机后台进程 Local Host 管理的全屏会话。

1. 输入 `/rename 登录测试` 为会话命名，再让 Agent 运行测试。
2. 当前轮运行期间，输入 `/bg` 把它放入后台，返回 Agent 列表。要直接退出界面，输入 `/exit`，选择 **Continue in background**，等待确认后再关闭终端。
3. 选择另一个 Agent 开始工作。按 **Alt+S** 回到会话列表，搜索「登录测试」。如果已经退出，回到原目录运行 `sub -r`。看到 `waiting` 时，打开对应会话查看并回答请求。

后台授权只对当前轮有效。若还有排队消息，先用 ↑ 取回或等待处理完成。多个会话可以同时修改同一目录，请协调彼此的改动。保持本机和 Local Host 运行，云端会话还需要联网。直接关闭终端、断网和重启的处理方式见[常见问题](./troubleshooting.md#background)。

## 交给另一个 Agent

当前轮和排队工作都结束后，输入 `/handoff`，选择目标 Agent。核对目标、运行位置和交接文字，按 **Ctrl+Y** 确认，或按 **Esc** 取消。确认后，在新会话输入下一条消息，例如「根据上面的分析补充一个测试」。交接文字会随这条消息发送，原会话保留。

Local Host 还会把完整的可见对话写到本机的一个私有目录，并附上同一项目最近的至多 50 个会话，交接文字里会写明目录位置，新 Agent 需要时用自己的文件工具去查。在预览中按 **Tab** 可以不带其他会话。目录位于 `~/.local/state/sub2agent/handoff`（或 `$XDG_STATE_HOME` 下），超过 14 天的会在之后的交接时清理。`deny_paths` 对它同样有效。取消预览不会删除已写好的目录。

这些文件保留消息（含代码块）和每次工具调用的一行摘要，不含工具输出、思考过程和疑似凭据的行。其他会话来自 Local Host 中打开的会话，以及 Claude Code、Codex、pi 和 omp 的本机记录。已关闭的 Antigravity 和 opencode 会话，以及只存在于云端的会话不包括在内。

交接文字本身只摘取部分对话。工具输出、审批和运行中的进程不会一起转移。客户端会过滤常见的敏感信息，但仍需你检查预览中的私密内容。仅想切回已有会话时，用 **Alt+S** 即可。

## 启用会话同步 {#enabling-transcript-sync}

Claude、Codex、pi 和 omp 支持将会话记录镜像到本机。云同步会另外在服务端保存一份加密归档，让你在其他设备上继续会话。它默认关闭。创建密钥时可以勾选，也可以稍后在全屏界面运行 `/settings`，在 **cloud sync** 一行按 Enter 并输入门户密码。按 `x` 关闭。

已开启同步的密钥只在创建时显示一次登录串。要在另一台设备上登录，请再创建一把密钥。更改门户密码后，已在同步的设备无需重新登录。归档用于恢复历史记录，正在运行的任务仍由原来的 Local Host 管理。详情见[工作原理与权限](./architecture.md)和 [CLI 命令](../reference/cli.md)。
