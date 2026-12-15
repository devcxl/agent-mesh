import { defineConfig } from 'vitepress'
import { withMermaid } from 'vitepress-plugin-mermaid'

const REPO = 'https://github.com/devcxl/agent-mesh'

export default withMermaid(
  defineConfig({
    lang: 'zh-CN',
    title: 'Agent-Mesh 文档',
    description:
      'Agent-Mesh：多设备协同的 AI 编程工作台。用 Hub 调度中心、执行节点和桌面看板，把多台电脑上的 AI 编码会话管起来。',
    base: '/agent-mesh/',
    cleanUrls: true,
    lastUpdated: true,
    // 仓库内文档大量使用相对路径链接（如 ../../sql/migrations/），
    // 这些链接指向源码而非文档页面，VitePress 无法解析。
    // 站点内导航链接已逐一核对；此开关避免构建因仓库相对链接失败。
    ignoreDeadLinks: true,
    head: [
      ['link', { rel: 'icon', type: 'image/svg+xml', href: '/agent-mesh/logo.svg' }],
      ['link', { rel: 'apple-touch-icon', href: '/agent-mesh/logo.svg' }],
      ['meta', { name: 'theme-color', content: '#0f766e' }],
      ['meta', { property: 'og:type', content: 'website' }],
      ['meta', { property: 'og:title', content: 'Agent-Mesh 文档' }],
      [
        'meta',
        {
          property: 'og:description',
          content: '多设备协同 AI Coding Agent 工作台：Hub 调度、节点执行、桌面看板、安全审批与断点续跑。'
        }
      ],
      ['meta', { property: 'og:url', content: 'https://devcxl.github.io/agent-mesh/' }],
      ['meta', { property: 'og:image', content: 'https://devcxl.github.io/agent-mesh/logo.svg' }],
      ['meta', { name: 'twitter:card', content: 'summary' }]
    ],
    markdown: {
      image: { lazyLoading: true }
    },
    mermaid: {
      theme: 'base',
      themeVariables: {
        primaryColor: '#ccfbf1',
        primaryTextColor: '#0f172a',
        primaryBorderColor: '#0f766e',
        lineColor: '#0d9488',
        secondaryColor: '#e0f2fe',
        tertiaryColor: '#f8fafc'
      }
    },
    themeConfig: {
      logo: '/logo.svg',
      siteTitle: 'Agent-Mesh 文档',
      nav: [
        { text: '首页', link: '/' },
        { text: '新手入门', link: '/guide/what-is-agent-mesh' },
        { text: '架构', link: '/architecture/overview' },
        { text: '数据库', link: '/database/schema' },
        { text: '运维', link: '/ops/dr-runbook' },
        { text: 'ADR', link: '/adr/0001-wireguard-star-relay' },
        { text: 'GitHub', link: REPO }
      ],
      sidebar: {
        '/guide/': [
          {
            text: '新手入门',
            items: [
              { text: 'Agent-Mesh 是什么', link: '/guide/what-is-agent-mesh' },
              { text: '核心概念速查', link: '/guide/core-concepts' },
              { text: '第一次运行', link: '/guide/first-run' },
              { text: '阅读地图', link: '/guide/reading-map' },
              { text: '术语表', link: '/guide/glossary' }
            ]
          },
          {
            text: '深入阅读',
            collapsed: false,
            items: [
              { text: '系统架构总览', link: '/architecture/overview' },
              { text: '实施路线图', link: '/architecture/roadmap' },
              { text: '核心运行时闭环', link: '/architecture/runtime-flows' }
            ]
          }
        ],
        '/architecture/': [
          {
            text: '架构',
            items: [
              { text: '系统架构总览', link: '/architecture/overview' },
              { text: '实施路线图与 MVP 分期', link: '/architecture/roadmap' },
              { text: '中心控制面 agent-hub', link: '/architecture/hub' },
              { text: '设备执行节点 agent-node', link: '/architecture/node' },
              { text: '桌面端 agent-desktop', link: '/architecture/desktop' },
              { text: '内置工具目录', link: '/architecture/builtin-tools' },
              { text: '标签自动分类', link: '/architecture/tag-classification' },
              { text: '长期记忆提炼', link: '/architecture/memory' },
              { text: '核心运行时闭环', link: '/architecture/runtime-flows' },
              { text: 'Go 技术栈与 Monorepo', link: '/architecture/tech-stack' }
            ]
          }
        ],
        '/database/': [
          {
            text: '数据库',
            items: [
              { text: '数据库设计总览', link: '/database/schema' },
              { text: '同域完整性（00005）', link: '/database/scope-integrity' },
              { text: '执行生命周期（00006）', link: '/database/execution-lifecycle' },
              { text: '分类队列（00007）', link: '/database/classification-queue' },
              { text: '数据库升级与恢复', link: '/database/migrations' }
            ]
          }
        ],
        '/ops/': [
          {
            text: '运维',
            collapsed: false,
            items: [
              { text: '自托管部署指南', link: '/ops/self-hosting' },
              { text: '灾难恢复运行手册', link: '/ops/dr-runbook' },
              { text: '离线密钥托管', link: '/ops/backup-secrets' },
              { text: '生产可观测性', link: '/ops/observability' },
              { text: 'A2A 委派端点', link: '/ops/a2a-delegation' }
            ]
          },
          {
            text: '相关架构',
            collapsed: true,
            items: [
              { text: '中心控制面 agent-hub', link: '/architecture/hub' },
              { text: '设备执行节点 agent-node', link: '/architecture/node' }
            ]
          }
        ],
        '/adr/': [
          {
            text: '架构决策记录（ADR）',
            collapsed: false,
            items: [
              { text: 'ADR-0001 WireGuard 星型中继', link: '/adr/0001-wireguard-star-relay' },
              { text: 'ADR-0002 Hub-first 单写中心', link: '/adr/0002-hub-first-single-writer' },
              { text: 'ADR-0003 Worktree 租约锁 + Fencing', link: '/adr/0003-worktree-lease-fencing' },
              { text: 'ADR-0004 Checkpoint 锚定 Git Ref', link: '/adr/0004-checkpoint-git-ref-anchor' },
              { text: 'ADR-0005 沙箱执行 + 参数级审批', link: '/adr/0005-sandboxed-tool-execution' },
              { text: 'ADR-0006 对象存储预签名直传', link: '/adr/0006-object-storage-direct-transfer' },
              { text: 'ADR-0007 流式输出节流落盘', link: '/adr/0007-stream-persistence-throttling' },
              { text: 'ADR-0008 MyGo 原生桌面端', link: '/adr/0008-mygo-desktop-framework' },
              { text: 'ADR-0009 每空间一个任务看板', link: '/adr/0009-task-board-per-workspace' },
              { text: 'ADR-0010 标签与自动分类', link: '/adr/0010-workspace-tags-and-classification' },
              { text: 'ADR-0011 内置控制面工具', link: '/adr/0011-builtin-control-plane-tools' },
              { text: 'ADR-0012 身份 RBAC 与 LLM 代理', link: '/adr/0012-identity-rbac-and-hub-llm-proxy' },
              { text: 'ADR-0013 统一租约与启动对账', link: '/adr/0013-unified-lease-heartbeat-and-reconciliation' },
              { text: 'ADR-0014 复合外键与 RLS 隔离', link: '/adr/0014-composite-fk-and-rls-isolation' },
              { text: 'ADR-0015 分支回滚与双向 Git 同步', link: '/adr/0015-bidirectional-git-sync-and-branching-checkpoints' },
              { text: 'ADR-0016 节点一键接入与职责边界', link: '/adr/0016-node-setup-ownership' }
            ]
          }
        ]
      },
      outline: { level: [2, 3], label: '本页目录' },
      search: {
        provider: 'local',
        options: {
          locales: {
            root: {
              translations: {
                button: { buttonText: '搜索文档', buttonAriaLabel: '搜索文档' },
                modal: {
                  displayDetails: '显示详细列表',
                  resetButtonTitle: '清除查询条件',
                  backButtonTitle: '返回',
                  noResultsText: '没有找到结果',
                  footer: {
                    selectText: '选择',
                    selectKeyAriaLabel: '回车',
                    navigateText: '切换',
                    navigateUpKeyAriaLabel: '上箭头',
                    navigateDownKeyAriaLabel: '下箭头',
                    closeText: '关闭',
                    closeKeyAriaLabel: 'Esc'
                  }
                }
              }
            }
          }
        }
      },
      editLink: {
        pattern: 'https://github.com/devcxl/agent-mesh/edit/main/docs/:path',
        text: '在 GitHub 上编辑此页'
      },
      lastUpdated: {
        text: '最后更新于',
        formatOptions: { dateStyle: 'medium', timeStyle: 'short' }
      },
      docFooter: { prev: '上一篇', next: '下一篇' },
      footer: {
        message: '基于 MIT 许可证发布 · 文档与代码同步演进',
        copyright: 'Copyright © 2026 devcxl'
      },
      socialLinks: [{ icon: 'github', link: REPO }],
      sidebarMenuLabel: '目录',
      returnToTopLabel: '回到顶部',
      darkModeSwitchLabel: '深色模式',
      lightModeSwitchTitle: '切换到浅色模式',
      darkModeSwitchTitle: '切换到深色模式'
    }
  })
)
