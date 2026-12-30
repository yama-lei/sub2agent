# CLI 命令

`sub` 和 `sub2agent` 是同一个 Rust 客户端。交互终端中直接运行 `sub` 会打开内置全屏界面。云端服务 `sub2agentd` 运行在 Linux 上。

## 选择 Agent

| 命令 | 用途 |
| --- | --- |
| `sub`、`sub ui` | 在当前目录打开 Agent 选择器。 |
| `sub --agent codex` | 在全屏界面打开云端 Codex。也可以写 `--agent cloud:codex`。 |
| `sub --agent local:claude` | 在全屏界面使用本机的 Claude Code 适配器。 |
| `sub run -- <程序> [参数...]` | 直接连接通过标准输入输出提供 ACP v1 的程序。该程序自己管理会话，通常没有 Local Host 的后台功能。 |
| `sub codex`、`sub pty codex` | 打开服务端 Codex 的原生终端界面，沿用 PTY 参数和原生会话 ID。 |
| `sub doctor` | 检查配置、服务器和密钥、本机 Agent 与 Local Host，并给出缺少的安装或连接命令。有可用 Agent 且没有故障时退出码为 0，否则为 1。 |
| `sub demo` | 用脚本化的演示 Agent 体验界面，不需要登录，不读写文件。 |
| `sub update` | 升级用 npm 全局安装的客户端。其他安装方式或 Windows 上只显示更新方法，退出码为 1。 |
| `sub --help`、`sub --version` | 查看帮助和版本。 |

全屏入口可以用 `-C` 或 `--cwd` 指定工作目录，用 `--config` 指定客户端配置。以下示例从当前目录的子目录启动本地 Codex。

```sh
sub --agent local:codex -C ./project
```

全屏界面按 Agent 声明的能力显示 `/model`、`/effort` 和 `/mode` 等选项。原生终端可以用 `sub pty codex --model <模型名> --cwd ./project`。云端全屏入口需要支持 ACP 的驱动。Claude、Codex 和 Antigravity（`agy`）支持 ACP，管理员可以另行启用 pi、omp 和 opencode 的 ACP 驱动。pi 保留 PTY，omp 和 opencode 仅提供 ACP。实际可用性还取决于管理员安装的 CLI、账户和权限。

### opencode 的命令 {#opencode}

`sub --agent local:opencode` 运行你自己安装的 opencode，沿用它的登录、`opencode.json`、自定义命令、技能和 MCP 服务器。opencode 通过 ACP 公布的命令都会出现在 `/` 列表里，包括 `/init`、`/review`、`opencode.json` 或 `.opencode/command/` 里的自定义命令、MCP 提示词和技能。Host 另外补上 opencode 自带终端界面里的命令：

| 命令 | 用途 |
| --- | --- |
| `/undo` | 撤回上一条消息和它带来的文件改动，原文回到输入框。可以连续撤回。只有在 git 仓库里才能还原文件。 |
| `/redo` | 恢复 `/undo` 撤回的内容。 |
| `/compact`、`/summarize` | 总结对话，释放上下文。 |
| `/share`、`/unshare` | 把对话发布到 opencode 网站并显示链接，或取消发布。拿到链接的人都能阅读。 |
| `/mcps` | 列出 MCP 服务器。用 `/mcps connect 名称` 和 `/mcps disconnect 名称` 开关其中一个。 |
| `/skills` | 列出技能。 |

`/models`、`/variants` 和 `/agents` 对应模型、思考强度和模式设置。`/new`、`/sessions`、`/export`、`/copy`、`/themes` 和 `/help` 使用 `sub` 自己的功能。`/fork`、`/timeline`、`/editor` 等只适合 opencode 自带界面的命令会提示替代做法。你的自定义命令与上述命令同名时，优先使用你的命令。

以斜杠开头但不是命令的消息（例如路径）会照常发给模型。待办列表显示为计划，提问和子代理的审批以对话框出现。

云端 opencode 只提供 `/init`、`/review` 和 `/compact`。云端会话结束后，对话无法恢复。

## 会话管理 {#sessions}

下列命令使用本机后台进程 Local Host。请从原工作目录运行，并使用同一份客户端配置。可先运行 `sub sessions`，把输出第一列的 `s_…` ID 用在后续命令中。

| 命令 | 用途 |
| --- | --- |
| `sub sessions` | 列出当前目录的会话 ID、Agent、状态和标题。 |
| `sub sessions --json` | 输出 JSON 数组。用 `session_id` 选择会话，`status` 查看进度，`live` 判断能否直接接回，`background` 查看本轮是否已获准后台运行。`native` 表示由 Agent 自己的程序创建、还没在这里打开过；`open_elsewhere` 表示可能正被别的程序打开。 |
| `sub -c`、`sub --continue` | 继续本目录最近的对话。由 Agent 自己的程序创建的对话，在这里打开过一次之后才算在内。 |
| `sub -r`、`sub resume` | 从本目录的会话列表中选择。 |
| `sub -r "登录测试"` | 用标题查找会话。标题重名时从列表选择。 |
| `sub --resume=<ID>`、`sub resume <ID>` | 接入现有会话。如果进程已结束，尝试从 Agent 支持的历史记录恢复。 |
| `sub attach <ID>` | 只加入仍在运行或保持连接的会话。已卸载的会话需要用 `resume`。 |
| `sub stop <ID>` | 请求停止这个会话的当前轮，丢弃它在 Host 上的排队消息。影响所有连接到该会话的终端，其他会话继续运行。 |
| `sub host status` | 查看本机 Host 的版本、会话数和通信地址。 |
| `sub host stop` | 停止空闲的 Host。有终端仍连接着会话或任务仍在执行时会拒绝。 |
| `sub host --foreground` | 在前台运行 Host，便于调试。正常使用时会按需启动。 |

列表里也有你直接在 Claude Code、Codex、pi 或 oh-my-pi 里开始的对话：每种取当前目录最新的 50 个。打开后接着写 Agent 自己的会话文件，之后仍可回到它自己的程序继续。不要两边同时使用：`may be open elsewhere` 只是提醒，不会阻止。

`sessions`、`attach`、`resume` 和 `stop` 都接受 `-C <目录>` 和 `--config <文件>`。停止任务时请完整复制 `s_…` ID，标题和 ID 前缀都不能用于停止。`Stopping` 表示 Host 已接受请求。再次运行 `sub sessions` 可以查看结果。

### 全屏命令和按键

输入 `/` 查看可用命令，↑↓ 选择，Tab 补全，Enter 执行。不同 Agent 提供的命令可能不同。遇到同名的 Agent 命令时，请优先使用表中的完整命令。

| 操作 | 作用 |
| --- | --- |
| `/resume [关键词]`、Alt+S | 选择当前工作区的活动会话或历史记录。 |
| `/attach` | 只列出本目录中可以直接接回的其他会话。 |
| `/rename <标题>` | 在本机为当前会话设置单行标题，最多 128 个字符。 |
| `/background`、`/bg` | 保留正在执行的这一轮，待 Host 确认后返回 Agent 选择器。 |
| `/exit`、`/quit` | 退出界面。当前轮还在执行时，可选择停止、转入后台或取消退出。 |
| `/clear`、`/new` | 使用当前 Agent 新建会话。 |
| `/agent` | 切换 Agent。可选择重新开始，或在当前轮结束后预览交接内容。 |
| `/handoff` | 选择另一个 Agent，预览文字后按 Ctrl+Y 确认，Esc 取消，Tab 切换是否附上本项目的其他会话。 |
| `/diff` | 查看整个 Git 工作区的改动，包括同一目录其他会话的改动。 |
| `/copy`、`/export` | 复制回复或代码，将对话导出为 Markdown。 |
| `/status`、`/context`、`/account` | 查看当前会话和服务连接、上下文占用、账户和用量。 |
| `/settings`、`/theme`、`/vim` | 配置连接和策略，选择主题，开关 Vim 按键。 |
| Ctrl+O | 查看完整对话。用 `/` 搜索，`{` 和 `}` 跳转到上一条和下一条用户消息，`?` 查看按键。 |
| Ctrl+S、Ctrl+R | 暂存或取回草稿，搜索输入历史。 |
| Shift+Enter 或 Ctrl+J | 插入换行。任务执行期间按 Enter 会把消息排队。 |
| Esc | 关闭当前面板。在对话中可中断正在执行的任务。 |

在同一界面用 **Alt+S** 切换会话时，未发送的草稿、Ctrl+S 暂存内容和正在读取的粘贴图片都留在原会话。切回来即可继续编辑。退出界面后不会保留这些草稿。

**接回**会话保留原 Agent 和当前任务。**交接**会创建新会话，将筛选后的首条需求和近期对话摘录随下一条普通消息发送。需先等待当前轮、排队消息和本地命令结束。交接文字还会写明一个本机目录，里面是完整的可见对话，供新 Agent 查阅。摘录会过滤工具内容、代码块及常见凭据，确认前请检查目标和实际文字。具体操作见[后台任务与交接](../guide/quickstart.md#background)。

### Codex 工作流

| 输入 | 操作 |
| --- | --- |
| `/model`、`/effort` | 从当前服务提供的模型和推理强度中选择，下一轮生效。 |
| `/plan [任务]`、`/plan off` | 使用 Codex Plan 模式，或回到默认模式。 |
| `/compact` | 请求 Codex 压缩对话上下文。 |
| `/review` | 审查当前改动。本地支持 `/review branch main` 和 `/review commit <SHA>`。云端通过审查指令要求使用本机工具。 |
| `/skills`、`/skills <名称> [任务]` | 先列出 Skills，再选择调用。 |
| `/mcp` | 查看 MCP 工具名称。云端仅显示 remote。 |
| `/init` | 请 Codex 编写项目说明，并要求它在修改已有 AGENTS.md 前先征得确认。 |

## 脚本模式

`-p` 或 `--print` 发送一轮消息并退出。指定 `--agent` 可以明确执行位置。新会话未指定 Agent 时使用 `default_agent`。也可以把提示和标准输入合在一起，管道内容会附在提示后面。

```sh
sub --agent local:codex -p "列出项目的测试入口"
git diff | sub --agent claude -p "检查这份改动" --output-format json
```

输出格式可选 `text`（默认）、`json` 或 `stream-json`（每行一个事件）。脚本模式会拒绝需要交互的权限请求。不要把它当作只读模式，Agent 仍可使用无需审批的工具。

| 退出码 | 含义 |
| --- | --- |
| `0` | 正常完成。 |
| `1` | 执行失败、提前结束或连接中断。 |
| `2` | 命令行或输入错误。 |
| `3` | Agent 要求登录，或还没有配置云端 Agent 所需的服务器和密钥。 |
| `4` | 拒绝了权限请求，随后该轮正常结束。 |
| `130` | 任务被中断。 |

## 连接和同步

| 命令 | 用途 |
| --- | --- |
| `sub acp --login` | 在终端输入服务地址和 API key，验证通过后保存。 |
| `sub init --server https://agent.example.com` | 写入服务地址。若提供 `SUB2AGENT_TOKEN` 或 `--token`，先验证密钥。可用 `--agent` 设置默认 Agent。 |
| `sub login` | 用门户密码取得会话归档密钥。密码不会写入配置。 |
| `sub sync [ID...]` | 上传当前项目中归档缺少的本地会话记录。默认使用 Claude，其他 Agent 请指定 `--agent codex`、`--agent pi` 或 `--agent omp`。可用 `--cwd` 选择项目。默认先列出计划并询问，`--yes` 跳过确认。 |
| `sub mcp serve` | 把当前文件夹共享给你在门户里允许的[外部 Agent](/guide/external-agents)，按 Ctrl-C 结束。默认只读，`--allow-write` 允许写文件，`--allow-shell` 再允许执行命令。`--cwd` 选择文件夹，`--name` 设置门户里显示的机器名。 |

`sub sync` 使用 Claude 原生记录的 ID。全屏界面中 `/login` 和 `/logout` 由 Agent 自身提供，只有支持时才会出现。

## 编辑器和外部界面

在支持 ACP 的编辑器中，把可执行文件设为 `sub`，参数按下表拆开传入。例如，加入本机 Host 管理的云端项目时使用 `["acp", "cloud:codex"]`。

| 命令 | 连接方式 |
| --- | --- |
| `sub acp cloud:codex` | 通过本机 Host 连接云端。工作目录来自 ACP 会话，服务地址和密钥来自 Host 配置。 |
| `sub acp local:codex` | 通过本机 Host 启动本机的 Codex。 |
| `sub acp codex` | 编辑器直接连接云端适配器。支持原有的 `--cwd` 和 `--model` 等覆盖参数。 |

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
