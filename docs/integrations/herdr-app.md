# 在 Herdr App 中使用 sub2agent

在 Herdr App 的终端中进入项目目录，运行 `sub` 或 `sub2agent`。打开 **Agents** 列表就能看到 sub2agent。选择本地或云端 Agent 后，列表会显示任务进度和等待审批的状态。无需安装 JavaScript mod。

首次使用请先[安装全屏客户端](../guide/quickstart)。如果已打开旧版本，请在任务结束后重新启动客户端。

## 从新建菜单启动

要在新建菜单里直接选择 sub2agent，请编辑 `~/.config/herdr-app/programs.json`。如果文件不存在，可以使用以下完整内容。已有配置时，只将 `sub2agent` 条目加入原来的 `programs` 对象，保留其他程序和设置。

<<< ../../integrations/herdr-app/programs.json

Herdr App 会自动重载程序表。`match` 让不同的客户端命令共用名称和颜色，`run` 指定菜单启动的命令。如果只有 `sub2agent` 命令，请改成 `"run": ["sub2agent"]`。测试本地构建时可以填写可执行文件的绝对路径。

删除 `programs.sub2agent` 即可移除菜单入口。手动启动的全屏客户端仍会上报状态。

## 查看任务状态

客户端在 Herdr Core 设置了 `HC_TERMINAL_ID` 的终端中通过 OSC 7501 上报应用名和状态。状态消息不包含提示词、代码或审批内容。

| 状态 | 含义 |
| --- | --- |
| `idle` | 正在选择 Agent 或等待首次输入 |
| `working` | 正在执行或取消任务 |
| `blocked` | 等待登录、审批或回答问题 |
| `done` | 本轮已结束，可以继续输入 |
| `error` | 连接失败或 Agent 进程已退出 |

每个终端上报当前全屏界面的状态。转入后台的会话不会单独出现在列表里。使用 `sub pty` 时，状态由其中运行的原生 CLI 决定。

## 排查识别问题

- **菜单里找不到 sub2agent**。在 Herdr App 的终端执行 `command -v sub`，确认启动命令可用。检查 `programs.json` 的 JSON 语法及 `run` 路径。
- **能启动但看不到状态**。在另一个终端执行 `hc ls` 找到对应地址，再运行 `hc get t1`，将 `t1` 换成实际地址。选择 Agent 时应看到下面的字段。

```json
{ "status": { "app": "sub2agent", "state": "idle" } }
```

如果 `status` 为空，请在启动客户端的终端检查 `echo "$HC_TERMINAL_ID"` 和 `sub --version`。环境变量为空时，请从 Herdr App 新建终端。若安装了多个版本，使用 `type -a sub` 确认实际启动的是支持此集成的版本。

如果 Core 已识别，运行 `herdr-app ls`，在对应终端下查找 `"app": "sub2agent"` 和 `"status": "idle"`。自定义布局可能隐藏 Agents 面板。
