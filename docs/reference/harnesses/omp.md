# omp（Oh My Pi）

- 核对版本：`19.4.11`，2026-12-29
- 来源：[can1357/oh-my-pi](https://github.com/can1357/oh-my-pi/tree/v19.4.11) 该版本标签下的文档

## 登录方式

| 方式 | 做法 |
| --- | --- |
| 订阅账号 | 会话中运行 `/login [厂商]`，或命令行 `omp login [厂商]` |
| API key | 厂商对应的环境变量，或 `models.yml` 的 `apiKey` |
| 凭据代理 | auth broker，供多台机器共用 |

凭据在 `~/.omp/agent/agent.db`，可以选择用系统凭据库加密。`PI_CODING_AGENT_DIR` 可以改变目录。`--profile` 或 `OMP_PROFILE` 使用 `~/.omp/profiles/<名称>/agent`。

## 配置文件

| 文件 | 内容 |
| --- | --- |
| `~/.omp/agent/config.yml` | 用户设置 |
| `.omp/config.yml` | 项目设置 |
| `models.yml` | 模型和厂商 |
| `AGENTS.md` | 说明 |
| `RULES.md` | 每轮都会保留的规则 |
| `skills/<名称>/SKILL.md` | 技能，只查找一层 |

用 `omp config list`、`set`、`reset`、`path` 或会话中的 `/settings` 修改。它不读取其他 Agent 主目录里的配置。

压缩设置在 `compaction` 下：`enabled`（默认 `true`）、`thresholdPercent`、`thresholdTokens`、`reserveTokens`（未设置时取 16384 和窗口 15% 中较大的值）、`keepRecentTokens`（20000）。

## Permission Mode

| `tools.approvalMode` | 行为 |
| --- | --- |
| `always-ask` | 除读取外都询问 |
| `always-ask-cached` | 读取未批准过的文件时也询问，并记住已批准的文件和目录 |
| `write` | 允许读写，执行命令时询问 |
| `yolo`（默认） | 不询问 |

- 工具分为 read、write、exec 三级。MCP 工具属于 write。
- `tools.approval.<工具>` 可以单独设为 `allow`、`deny` 或 `prompt`。
- `tools.restrictedFolders` 限制可以访问的目录。
- 命令行用 `--approval-mode`，`--auto-approve` 和 `--yolo` 等于不询问。

## 功能

按用途分配模型（default、smol、slow、plan、commit、vision、task 等）、子代理、计划模式、LSP、MCP、插件和市场、技能、自动和手动压缩（`/compact`）。

## 在 sub2agent 中

- **入口**：只有 `sub --agent cloud:omp`，没有云端终端模式。
- **添加账号**：门户不支持登录，与 [Pi](./pi.md) 相同，但要使用独立的账号和目录。不读取 `agent.db`。
- **关闭的功能**：自带工具、扩展、LSP、自动发现的技能和规则。同步的项目技能和你的全局技能仍可使用。
- **权限**：由服务端代为询问，不使用 omp 自己的 `approvalMode`。在 `~/.sub2agent/omp.json` 里选 YOLO 后不再询问。不读取用户的 `config.yml`。
