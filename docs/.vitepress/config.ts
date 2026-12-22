import { defineConfig } from 'vitepress'

const repository = 'https://github.com/yama-lei/sub2agent'

export default defineConfig({
  lang: 'zh-CN',
  title: 'sub2agent',
  description: '连接本地和云端 Agent 的 ACP 客户端，以及自托管的 Agent 代理服务端。',
  base: process.env.DOCS_BASE_PATH || '/',
  appearance: 'dark',
  head: [['link', { rel: 'icon', type: 'image/svg+xml', href: '/shades.svg' }]],
  lastUpdated: true,
  themeConfig: {
    nav: [
      { text: '使用指南', link: '/guide/quickstart', activeMatch: '/guide/' },
      { text: '集成', link: '/integrations/herdr-app', activeMatch: '/integrations/' },
      { text: '参考', link: '/reference/cli', activeMatch: '/reference/' },
    ],
    sidebar: [
      {
        text: '使用指南',
        items: [
          { text: 'sub2agent 是什么', link: '/guide/introduction' },
          { text: '快速开始', link: '/guide/quickstart' },
          { text: '自建服务', link: '/guide/self-host' },
          { text: '云端工作区', link: '/guide/cloud-workspaces' },
          { text: '工作原理与权限', link: '/guide/architecture' },
          { text: '常见问题', link: '/guide/troubleshooting' },
        ],
      },
      {
        text: '集成',
        items: [{ text: 'Herdr App', link: '/integrations/herdr-app' }],
      },
      {
        text: '参考',
        items: [
          { text: 'CLI 命令', link: '/reference/cli' },
          { text: '配置文件', link: '/reference/configuration' },
        ],
      },
    ],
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
    socialLinks: [{ icon: 'github', link: repository }],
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
})
