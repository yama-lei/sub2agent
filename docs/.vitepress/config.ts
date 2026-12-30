import { defineConfig } from 'vitepress'

const repository = 'https://github.com/yama-lei/sub2agent'

// Both languages have the same pages, below '' and '/en'.
const nav = (base: string, [guide, integrations, reference]: string[]) => [
  { text: guide, link: `${base}/guide/quickstart`, activeMatch: `^${base}/guide/` },
  { text: integrations, link: `${base}/integrations/herdr-app`, activeMatch: `^${base}/integrations/` },
  { text: reference, link: `${base}/reference/cli`, activeMatch: `^${base}/reference/` },
]

const harnesses = [['claude', 'Claude Code'], ['codex', 'Codex'], ['agy', 'Antigravity CLI'], ['pi', 'Pi'], ['omp', 'omp'], ['opencode', 'opencode']]

const sidebar = (base: string, [guide, integrations, reference]: string[], pages: string[]) => [
  {
    text: guide,
    items: ['introduction', 'quickstart', 'self-host', 'agent-settings', 'cloud-workspaces', 'external-agents', 'architecture', 'troubleshooting']
      .map((page, i) => ({ text: pages[i], link: `${base}/guide/${page}` })),
  },
  { text: integrations, items: [{ text: 'Herdr App', link: `${base}/integrations/herdr-app` }] },
  {
    text: reference,
    items: [
      ...['cli', 'configuration'].map((page, i) => ({ text: pages[8 + i], link: `${base}/reference/${page}` })),
      {
        text: pages[10],
        link: `${base}/reference/harnesses/`,
        collapsed: true,
        items: harnesses.map(([page, text]) => ({ text, link: `${base}/reference/harnesses/${page}` })),
      },
    ],
  },
]

const zh = ['使用指南', '集成', '参考']
const en = ['Guide', 'Integrations', 'Reference']

export default defineConfig({
  title: 'sub2agent',
  base: process.env.DOCS_BASE_PATH || '/',
  appearance: 'dark',
  head: [['link', { rel: 'icon', type: 'image/svg+xml', href: '/shades.svg' }]],
  lastUpdated: true,
  locales: {
    root: {
      label: '简体中文',
      lang: 'zh-CN',
      description: '连接本地和云端 Agent 的 ACP 客户端，以及自托管的 Agent 代理服务端。',
      themeConfig: {
        nav: nav('', zh),
        sidebar: sidebar('', zh, ['sub2agent 是什么', '快速开始', '自建服务', 'Agent 设置', '云端工作区', '连接外部 Agent', '工作原理与权限', '常见问题', 'CLI 命令', '配置文件', 'Coding Harness']),
        outline: { label: '本页内容' },
        docFooter: { prev: '上一篇', next: '下一篇' },
        lastUpdated: { text: '更新于' },
        returnToTopLabel: '返回顶部',
        sidebarMenuLabel: '目录',
        darkModeSwitchLabel: '外观',
        langMenuLabel: '语言',
        editLink: { pattern: `${repository}/edit/main/docs/:path`, text: '在 GitHub 上编辑此页' },
        footer: { message: 'sub2agent 项目文档' },
      },
    },
    en: {
      label: 'English',
      lang: 'en-US',
      description: 'An ACP client for local and cloud agents, and a self-hosted agent proxy server.',
      themeConfig: {
        nav: nav('/en', en),
        sidebar: sidebar('/en', en, ['What is sub2agent?', 'Quick start', 'Self-hosting', 'Agent settings', 'Cloud workspaces', 'External agents (MCP)', 'How it works', 'Troubleshooting', 'CLI commands', 'Configuration', 'Coding harnesses']),
        editLink: { pattern: `${repository}/edit/main/docs/:path`, text: 'Edit this page on GitHub' },
        footer: { message: 'sub2agent documentation' },
      },
    },
  },
  themeConfig: {
    search: {
      provider: 'local',
      options: {
        miniSearch: {
          options: {
            // Keep shell flags searchable and segment Chinese text without spaces.
            tokenize: (text) => Array.from(
              new Intl.Segmenter('zh-CN', { granularity: 'word' }).segment(text),
              ({ segment, isWordLike }) => isWordLike ? segment : '',
            ).filter(Boolean),
          },
        },
        locales: {
          root: {
            translations: {
              button: { buttonText: '搜索文档', buttonAriaLabel: '搜索文档' },
              modal: {
                displayDetails: '显示详细列表',
                resetButtonTitle: '清除查询',
                backButtonTitle: '关闭搜索',
                noResultsText: '没有找到',
                footer: { selectText: '选择', navigateText: '切换', closeText: '关闭' },
              },
            },
          },
        },
      },
    },
    socialLinks: [{ icon: 'github', link: repository }],
  },
})
