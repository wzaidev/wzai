import { defineConfig } from 'vitepress'

export default defineConfig({
  base: process.env.VITEPRESS_BASE || '/',
  lang: 'zh-CN',
  title: 'wzai-next',
  description: 'wzai Bot × Maisaka Agent · 开箱即用的智能聊天与自主 Agent 运行时',
  cleanUrls: true,
  lastUpdated: true,
  ignoreDeadLinks: false,
  head: [
    ['link', { rel: 'icon', type: 'image/svg+xml', href: '/logo.svg' }],
    ['meta', { name: 'theme-color', content: '#0ea5e9' }],
  ],
  themeConfig: {
    logo: '/logo.svg',
    nav: [
      { text: '指南', link: '/guide/introduction', activeMatch: '/guide/' },
      { text: 'CLI', link: '/cli', activeMatch: '/cli' },
      { text: 'Agent 能力', link: '/agent', activeMatch: '/agent' },
      { text: '开发', link: '/development', activeMatch: '/development' },
      {
        text: '链接',
        items: [
          { text: 'GitHub 仓库', link: 'https://github.com/wzaidev/wzai' },
          { text: '问题反馈', link: 'https://github.com/wzaidev/wzai/issues' },
          { text: '发布版本', link: 'https://github.com/wzaidev/wzai/releases' },
        ],
      },
    ],
    sidebar: [
      {
        text: '开始使用',
        items: [
          { text: '项目简介', link: '/guide/introduction' },
          { text: '安装与发布包', link: '/guide/installation' },
          { text: '五分钟快速开始', link: '/guide/quick-start' },
          { text: '配置指南', link: '/guide/configuration' },
        ],
      },
      {
        text: 'CLI 与运行',
        items: [
          { text: 'wzai CLI 命令', link: '/cli' },
          { text: 'Agent 能力与扩展', link: '/agent' },
          { text: '常见问题排查', link: '/troubleshooting' },
        ],
      },
      {
        text: '二次开发',
        items: [
          { text: '仓库结构与开发', link: '/development' },
          { text: '配置字段参考', link: '/reference/configuration' },
        ],
      },
    ],
    socialLinks: [{ icon: 'github', link: 'https://github.com/wzaidev/wzai' }],
    footer: {
      message: 'Source-Available License · MIT + No Capture License (MITNC-1.1)',
      copyright: 'Copyright © 2026 The Shop',
    },
    search: {
      provider: 'local',
      options: {
        translations: {
          button: { buttonText: '搜索文档', buttonAriaLabel: '搜索文档' },
          modal: {
            noResultsText: '没有找到相关内容',
            resetButtonTitle: '清除查询',
            footer: { selectText: '选择', navigateText: '切换', closeText: '关闭' },
          },
        },
      },
    },
    editLink: {
      pattern: 'https://github.com/wzaidev/wzai/edit/main/docs/:path',
      text: '在 GitHub 上编辑此页',
    },
    outline: { level: [2, 3], label: '本页目录' },
    docFooter: { prev: '上一页', next: '下一页' },
    lastUpdated: { text: '最后更新' },
  },
})
