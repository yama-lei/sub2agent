---
layout: home
hero:
  name: sub2agent
  text: 云端的 Agent，本地的项目
  tagline: sub2agent 是连接本地和云端 Agent 的 ACP 客户端，sub2agentd 是自托管的 Agent 代理服务端，让团队共享账号池。两者可以单独使用，也可以配合使用。
  image:
    src: /shades.svg
    alt: Shades，sub2agent 的像素兔子吉祥物
  actions:
    - theme: brand
      text: 快速开始
      link: /guide/quickstart
    - theme: alt
      text: 自建服务
      link: /guide/self-host
features:
  - title: ACP 客户端
    details: 在统一的全屏界面使用 Claude Code、Codex 或本机的 ACP 程序。也可以打开云端 CLI 的原生终端。
    link: /reference/cli
    linkText: 查看命令
  - title: Agent 代理服务端
    details: 共享的是整个 Agent，不只是模型 API。厂商 CLI 用池中的账号在服务器沙箱里运行，管理员统一管理账号、用户、API key 和用量。
    link: /guide/self-host
    linkText: 部署服务
  - title: 在本地执行工具
    details: 云端 Agent 可以请求读写项目文件或运行命令。客户端检查本机设置，限制写入路径和 Shell 调用。
    link: /guide/architecture
    linkText: 了解权限
  - title: 接回后台任务
    details: 退出界面时让当前轮继续。回到同一目录，可以查看进度、回答审批请求或选择其他会话。
    link: /guide/quickstart#background
    linkText: 试试会话切换
---
